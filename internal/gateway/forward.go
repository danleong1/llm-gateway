package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/danleong1/llm-gateway/internal/config"
	"github.com/danleong1/llm-gateway/internal/openai"
	"github.com/danleong1/llm-gateway/internal/providers"
	"github.com/danleong1/llm-gateway/internal/router"
	"github.com/danleong1/llm-gateway/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var (
	errFirstTokenTimeout = errors.New("no first token before timeout")
	errAttemptTimeout    = errors.New("attempt exceeded total timeout")
	errClientGone        = errors.New("client disconnected")
	errLostRace          = errors.New("cancelled: another attempt answered first")
)

// result is what a forwarded request produced, for settlement.
type result struct {
	target   *target       // the target that served the response; nil if none did
	usage    *openai.Usage // reported by the provider, when available
	outChars int           // streamed characters, to estimate usage without a report
	attempts int
	ttft     time.Duration // from request arrival to the first streamed chunk; 0 for non-streams
}

// tokens returns the request's token usage: the provider's report if there is
// one, otherwise an estimate. A request that never reached a provider used nothing.
func (r result) tokens(estPrompt int) (in, out int) {
	if r.usage != nil {
		return r.usage.PromptTokens, r.usage.CompletionTokens
	}
	if r.target == nil {
		return 0, 0
	}
	return estPrompt, (r.outChars + 3) / 4
}

// attemptPlan lists which target each attempt goes to. The route's strategy
// picks the first target: the first in the chain (priority), one at random by
// weight (weighted), or the fastest recently (least_latency). The rest of the
// chain follows in configured order, and the plan wraps around if there are
// more attempts than targets, so a single-target route still gets retries.
func (g *Gateway) attemptPlan(rt route, stream bool) []int {
	first := 0
	switch rt.strategy {
	case config.Weighted:
		first = weightedPick(rt.weights, g.intN)
	case config.LeastLatency:
		first = fastestTarget(rt.targets, stream)
	}
	order := []int{first}
	for i := range rt.targets {
		if i != first {
			order = append(order, i)
		}
	}
	plan := make([]int, g.cfg.Retry.MaxAttempts)
	for i := range plan {
		plan[i] = order[i%len(order)]
	}
	return plan
}

// weightedPick returns index i with probability weights[i] / sum(weights).
func weightedPick(weights []int, intN func(int) int) int {
	total := 0
	for _, w := range weights {
		total += w
	}
	r := intN(total)
	for i, w := range weights {
		if r < w {
			return i
		}
		r -= w
	}
	return len(weights) - 1
}

// fastestTarget returns the first target that is due a latency measurement
// (claiming it), or else the one with the lowest moving average.
func fastestTarget(targets []target, stream bool) int {
	for i, t := range targets {
		if t.latency.Explore(stream) {
			return i
		}
	}
	fastest, lowest := 0, time.Duration(math.MaxInt64)
	for i, t := range targets {
		if avg, ok := t.latency.Average(stream); ok && avg < lowest {
			fastest, lowest = i, avg
		}
	}
	return fastest
}

// chargesRetryBudget reports whether the next attempt, to target idx, spends a
// retry: the first move from a failed target to a different one is free, so a
// healthy fallback serves whatever the primary fails, and upstream load before a
// breaker opens is at most 2x. Retries of the same target and every attempt
// after the second are charged.
func chargesRetryBudget(attempts, idx, prev int) bool {
	return attempts > 1 || attempts == 1 && idx == prev
}

// forward sends the request down the target chain until one attempt succeeds.
//
// A failed attempt moves on to the next target when the error is retryable
// (5xx, 429, timeouts, connection errors), the retry budget allows it
// (chargesRetryBudget), and nothing has been written to the client yet.
// Targets whose circuit breaker is open are skipped without an attempt.
// Retrying the same target waits a jittered backoff; moving to a different
// target does not.
//
// On a route with hedge_after, an attempt with no output after that long gets
// a hedge: the next target in the plan, started alongside it and charged to the
// retry budget. Whichever answers first is committed and the other cancelled.
func (g *Gateway) forward(ctx context.Context, w http.ResponseWriter, req *openai.Request, rt route, start time.Time) result {
	g.retries.OnRequest()
	plan := g.attemptPlan(rt, req.Stream)
	results := make(chan attemptResult, len(plan))
	inflight := map[int]context.CancelCauseFunc{} // by attempt number
	defer abandon(inflight, results)
	launch := func(idx, attempt int) {
		actx, cancel := context.WithCancelCause(ctx)
		inflight[attempt] = cancel
		go func() { results <- g.open(actx, req, &rt.targets[idx], attempt) }()
	}

	var lastErr, finalErr error
	var hedge <-chan time.Time
	next, prev, attempts := 0, -1, 0
	for len(inflight) > 0 || next < len(plan) {
		if len(inflight) == 0 {
			idx := plan[next]
			next++
			t := &rt.targets[idx]
			charged := chargesRetryBudget(attempts, idx, prev)
			if charged && !g.retries.TryRetry() {
				break
			}
			if !t.breaker.Allow() {
				if charged {
					g.retries.Refund()
				}
				if lastErr == nil {
					lastErr = fmt.Errorf("%s: circuit open", t.name)
				}
				continue
			}
			if attempts > 0 && idx == prev {
				if !sleepCtx(ctx, router.Backoff(attempts, g.cfg.Retry.BackoffBase, g.cfg.Retry.BackoffMax)) {
					t.breaker.Record(true) // not the target's fault
					break
				}
			}
			attempts++
			prev = idx
			launch(idx, attempts)
			if rt.hedgeAfter > 0 {
				hedge = time.After(rt.hedgeAfter)
			}
		}

		select {
		case r := <-results:
			delete(inflight, r.attempt)
			if r.err == nil {
				abandon(inflight, results)
				res := g.commit(w, req, r, attempts, start)
				res.attempts = attempts
				return res
			}
			lastErr = r.err
			switch {
			case errors.Is(r.err, errClientGone):
				return result{attempts: attempts}
			case !providers.IsRetryable(r.err):
				finalErr = cmp.Or(finalErr, r.err)
			default:
				g.m.Failovers.WithLabelValues(r.target.name).Inc()
				g.log.Warn("upstream attempt failed", "target", r.target.name, "attempt", r.attempt, "err", r.err)
			}
			if finalErr != nil && len(inflight) == 0 {
				writeUpstreamError(w, finalErr)
				return result{attempts: attempts}
			}
		case <-hedge:
			hedge = nil
			if next == len(plan) || plan[next] == prev || !g.retries.TryRetry() {
				continue
			}
			t := &rt.targets[plan[next]]
			if !t.breaker.Allow() {
				g.retries.Refund()
				continue
			}
			g.m.Hedges.WithLabelValues(t.name).Inc()
			attempts++
			prev = plan[next]
			next++
			launch(prev, attempts)
		}
	}

	if attempts == 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(g.cfg.CircuitBreaker.OpenDuration.Seconds())))
		openai.WriteError(w, http.StatusServiceUnavailable, "no_healthy_providers",
			"every target for this model has an open circuit breaker; last error: "+errString(lastErr))
		return result{}
	}
	w.Header().Set("X-Gateway-Attempts", strconv.Itoa(attempts))
	openai.WriteError(w, http.StatusBadGateway, "all_providers_failed",
		fmt.Sprintf("%d attempt(s) failed; last error: %s", attempts, errString(lastErr)))
	return result{attempts: attempts}
}

// attemptResult is what one attempt reports to forward: output ready to commit,
// or why there is none.
type attemptResult struct {
	target  *target
	attempt int
	reply   *reply // nil when err is set
	err     error
}

// reply is an attempt's output that has not been written to the client yet: a
// complete response, or an open stream and its first chunk.
type reply struct {
	resp *providers.Response

	stream    providers.Stream
	first     *providers.Chunk
	ctx       context.Context // the attempt's, for classify while streaming
	streamCtx context.Context
	release   func() // closes the stream and ends its contexts
}

// open makes one upstream attempt and waits for its output without writing
// anything to the client: a non-stream response in full, or a stream's first
// chunk within timeouts.first_token. ctx is cancelled with errLostRace if
// another attempt answers first. The breaker records every outcome here,
// except a stream that opened: commitStream records it when the stream ends,
// or abandon when it is discarded.
func (g *Gateway) open(ctx context.Context, req *openai.Request, t *target, attempt int) attemptResult {
	ctx, done := g.startAttempt(ctx, t, attempt, req.Stream)
	failed := func(attemptCtx context.Context, err error) attemptResult {
		err = classify(ctx, attemptCtx, t, err)
		t.breaker.Record(!providers.IsRetryable(err))
		done(err)
		return attemptResult{target: t, attempt: attempt, err: err}
	}
	actx, cancel := context.WithTimeoutCause(ctx, g.cfg.Timeouts.Total, errAttemptTimeout)

	if !req.Stream {
		defer cancel()
		resp, err := t.provider.Chat(actx, &providers.Request{Model: t.model, Body: req})
		if err != nil {
			return failed(actx, err)
		}
		t.breaker.Record(true)
		done(nil)
		return attemptResult{target: t, attempt: attempt, reply: &reply{resp: resp}}
	}

	sctx, scancel := context.WithCancelCause(actx)
	ttft := time.AfterFunc(g.cfg.Timeouts.FirstToken, func() { scancel(errFirstTokenTimeout) })
	st, err := t.provider.Stream(sctx, &providers.Request{Model: t.model, Body: req})
	var first *providers.Chunk
	if err == nil {
		first, err = st.Next()
		if errors.Is(err, io.EOF) {
			err = &providers.Error{Provider: t.provider.Name(), Message: "stream ended before any output", Retryable: true}
		}
	}
	if !ttft.Stop() && err == nil {
		err = errFirstTokenTimeout // fired just as the first chunk arrived
	}
	if err != nil {
		if st != nil {
			st.Close()
		}
		res := failed(sctx, err)
		scancel(nil)
		cancel()
		return res
	}
	// The attempt's latency and outcome are measured to the first token: from
	// here on only in-band errors remain.
	done(nil)
	return attemptResult{target: t, attempt: attempt, reply: &reply{
		stream: st, first: first, ctx: ctx, streamCtx: sctx,
		release: func() { st.Close(); scancel(nil); cancel() },
	}}
}

// abandon cancels the attempts still in flight and, in the background, waits
// for each to report, so that a stream which opened anyway is closed and
// recorded in its breaker: its target answered, so as a success.
func abandon(inflight map[int]context.CancelCauseFunc, results <-chan attemptResult) {
	for n, cancel := range inflight {
		cancel(errLostRace)
		delete(inflight, n)
		go func() {
			if r := <-results; r.reply != nil && r.reply.stream != nil {
				r.reply.release()
				r.target.breaker.Record(true)
			}
		}()
	}
}

// commit writes the winning attempt's output to the client. A non-stream
// response is written whole; a stream commits on its first chunk.
func (g *Gateway) commit(w http.ResponseWriter, req *openai.Request, r attemptResult, attempts int, start time.Time) result {
	setRouteHeaders(w, r.target, attempts)
	if r.reply.stream != nil {
		return g.commitStream(w, req, r.target, r.reply, start)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(r.reply.resp.Body)
	return result{target: r.target, usage: r.reply.resp.Usage}
}

// commitStream relays a stream from its first chunk. Once that first byte is
// sent to the client the response belongs to this target, and a failure can
// only be reported in-band as an SSE error event.
func (g *Gateway) commitStream(w http.ResponseWriter, req *openai.Request, t *target, r *reply, start time.Time) result {
	defer r.release()
	res := result{target: t, ttft: time.Since(start)}
	telemetry.ObserveWithTrace(r.ctx, g.m.TTFT.WithLabelValues(t.name), res.ttft.Seconds())

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	wantUsage := req.WantsUsage()
	for chunk := r.first; ; {
		res.outChars += len(chunk.Text)
		if chunk.Usage != nil {
			res.usage = chunk.Usage
		}
		if !chunk.UsageOnly || wantUsage {
			writeEvent(w, chunk.Data)
			flush(flusher)
		}

		var err error
		chunk, err = r.stream.Next()
		if errors.Is(err, io.EOF) {
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			flush(flusher)
			t.breaker.Record(true)
			return res
		}
		if err != nil {
			err = classify(r.ctx, r.streamCtx, t, err)
			t.breaker.Record(!providers.IsRetryable(err))
			if !errors.Is(err, errClientGone) {
				writeStreamError(w, err)
				flush(flusher)
			}
			return res
		}
	}
}

// classify turns a failed attempt's error into what the retry loop acts on:
// losing a hedge race and the client leaving are final, our own timeouts are
// retryable, and anything else keeps the provider's classification.
func classify(ctx, attemptCtx context.Context, t *target, err error) error {
	if errors.Is(context.Cause(attemptCtx), errLostRace) {
		return errLostRace
	}
	if ctx.Err() != nil {
		return errClientGone
	}
	if cause := context.Cause(attemptCtx); errors.Is(cause, errFirstTokenTimeout) || errors.Is(cause, errAttemptTimeout) {
		return &providers.Error{Provider: t.provider.Name(), Message: cause.Error(), Retryable: true}
	}
	if errors.Is(err, errFirstTokenTimeout) {
		return &providers.Error{Provider: t.provider.Name(), Message: err.Error(), Retryable: true}
	}
	return err
}

// startAttempt opens a span for one upstream attempt and returns a function
// that records its outcome in the span and in attempt metrics, and the latency
// of a successful attempt for least_latency routing.
func (g *Gateway) startAttempt(ctx context.Context, t *target, attempt int, stream bool) (context.Context, func(error)) {
	ctx, span := g.tracer.Start(ctx, "upstream.attempt", trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(
		attribute.String("gen_ai.system", t.provider.Name()),
		attribute.String("gen_ai.request.model", t.model),
		attribute.String("gateway.target", t.name),
		attribute.Int("gateway.attempt", attempt),
	))
	begin := time.Now()
	return ctx, func(err error) {
		took := time.Since(begin)
		outcome := attemptOutcome(err)
		g.m.Attempts.WithLabelValues(t.name, outcome).Inc()
		g.m.AttemptDuration.WithLabelValues(t.name, outcome).Observe(took.Seconds())
		span.SetAttributes(attribute.String("gateway.outcome", outcome))
		if err == nil {
			t.latency.Observe(stream, took)
		} else {
			span.RecordError(err)
			span.SetStatus(codes.Error, outcome)
		}
		span.End()
	}
}

const (
	outcomeSuccess        = "success"
	outcomeClientGone     = "client_gone"
	outcomeLostRace       = "lost_race"
	outcomeRetryableError = "retryable_error"
	outcomeClientError    = "client_error"
)

var attemptOutcomes = []string{outcomeSuccess, outcomeClientGone, outcomeLostRace, outcomeRetryableError, outcomeClientError}

func attemptOutcome(err error) string {
	switch {
	case err == nil:
		return outcomeSuccess
	case errors.Is(err, errClientGone):
		return outcomeClientGone
	case errors.Is(err, errLostRace):
		return outcomeLostRace
	case providers.IsRetryable(err):
		return outcomeRetryableError
	default:
		return outcomeClientError
	}
}

func setRouteHeaders(w http.ResponseWriter, t *target, attempts int) {
	h := w.Header()
	h.Set("X-Gateway-Provider", t.provider.Name())
	h.Set("X-Gateway-Model", t.name)
	h.Set("X-Gateway-Attempts", strconv.Itoa(attempts))
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func writeEvent(w io.Writer, data []byte) {
	_, _ = io.WriteString(w, "data: ")
	_, _ = w.Write(data)
	_, _ = io.WriteString(w, "\n\n")
}

func writeStreamError(w io.Writer, err error) {
	writeEvent(w, []byte(`{"error":{"type":"stream_interrupted","message":`+quote(err.Error())+`}}`))
}

func flush(f http.Flusher) {
	if f != nil {
		f.Flush()
	}
}

// deadlineWriter gives each write and flush to the client timeouts.client_write
// to finish. A client that stops reading then fails a write, which cancels the
// request context, so the handler returns and settles instead of blocking past
// budget.hold_ttl. Streams of any length still work while the client reads.
type deadlineWriter struct {
	http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
}

func newDeadlineWriter(w http.ResponseWriter, timeout time.Duration) *deadlineWriter {
	return &deadlineWriter{ResponseWriter: w, rc: http.NewResponseController(w), timeout: timeout}
}

func (d *deadlineWriter) Write(b []byte) (int, error) {
	_ = d.rc.SetWriteDeadline(time.Now().Add(d.timeout))
	return d.ResponseWriter.Write(b)
}

func (d *deadlineWriter) Flush() {
	_ = d.rc.SetWriteDeadline(time.Now().Add(d.timeout))
	_ = d.rc.Flush()
}

func (d *deadlineWriter) Unwrap() http.ResponseWriter { return d.ResponseWriter }

// writeUpstreamError passes a non-retryable upstream client error (4xx) through
// with its status, and a request the adapter rejected with its own error type;
// anything else becomes a 502.
func writeUpstreamError(w http.ResponseWriter, err error) {
	var pe *providers.Error
	if errors.As(err, &pe) {
		if pe.Type != "" {
			openai.WriteError(w, pe.Status, pe.Type, pe.Message)
			return
		}
		if pe.Status >= 400 && pe.Status < 500 {
			openai.WriteError(w, pe.Status, "upstream_error", pe.Error())
			return
		}
	}
	openai.WriteError(w, http.StatusBadGateway, "upstream_error", errString(err))
}

func errString(err error) string {
	if err == nil {
		return "unknown"
	}
	return err.Error()
}
