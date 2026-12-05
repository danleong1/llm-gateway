package gateway

import (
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
func (g *Gateway) forward(ctx context.Context, w http.ResponseWriter, req *openai.Request, rt route, start time.Time) result {
	g.retries.OnRequest()
	var lastErr error
	prev := -1
	attempts := 0
	for _, idx := range g.attemptPlan(rt, req.Stream) {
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

		var res result
		var err error
		var committed bool
		if req.Stream {
			res, err, committed = g.tryStream(ctx, w, req, t, attempts, start)
		} else {
			res, err, committed = g.tryComplete(ctx, w, req, t, attempts)
		}
		res.attempts = attempts
		if committed {
			return res
		}
		lastErr = err
		if errors.Is(err, errClientGone) {
			return res
		}
		if !providers.IsRetryable(err) {
			writeUpstreamError(w, err)
			return res
		}
		g.m.Failovers.WithLabelValues(t.name).Inc()
		g.log.Warn("upstream attempt failed", "target", t.name, "attempt", attempts, "err", err)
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

func (g *Gateway) tryComplete(ctx context.Context, w http.ResponseWriter, req *openai.Request, t *target, attempt int) (result, error, bool) {
	ctx, done := g.startAttempt(ctx, t, attempt, req.Stream)
	actx, cancel := context.WithTimeoutCause(ctx, g.cfg.Timeouts.Total, errAttemptTimeout)
	defer cancel()

	resp, err := t.provider.Chat(actx, &providers.Request{Model: t.model, Body: req})
	if err != nil {
		err = classify(ctx, actx, t, err)
		t.breaker.Record(!providers.IsRetryable(err))
		done(err)
		return result{}, err, false
	}
	t.breaker.Record(true)
	done(nil)
	setRouteHeaders(w, t, attempt)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(resp.Body)
	return result{target: t, usage: resp.Usage}, nil, true
}

// tryStream opens a stream and waits for its first chunk before committing to
// this target. Until that first byte is sent to the client the attempt can
// still fail over; after it, the response belongs to this target and a failure
// can only be reported in-band as an SSE error event.
func (g *Gateway) tryStream(ctx context.Context, w http.ResponseWriter, req *openai.Request, t *target, attempt int, start time.Time) (result, error, bool) {
	ctx, done := g.startAttempt(ctx, t, attempt, req.Stream)
	actx, cancel := context.WithTimeoutCause(ctx, g.cfg.Timeouts.Total, errAttemptTimeout)
	defer cancel()
	sctx, scancel := context.WithCancelCause(actx)
	defer scancel(nil)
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
		err = classify(ctx, sctx, t, err)
		t.breaker.Record(!providers.IsRetryable(err))
		done(err)
		return result{}, err, false
	}
	defer st.Close()
	// The attempt's latency and outcome are measured to the first token: from
	// here on the target is committed and only in-band errors remain.
	done(nil)
	res := result{target: t, ttft: time.Since(start)}
	telemetry.ObserveWithTrace(ctx, g.m.TTFT.WithLabelValues(t.name), res.ttft.Seconds())

	setRouteHeaders(w, t, attempt)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	wantUsage := req.WantsUsage()
	for chunk := first; ; {
		res.outChars += len(chunk.Text)
		if chunk.Usage != nil {
			res.usage = chunk.Usage
		}
		if !chunk.UsageOnly || wantUsage {
			writeEvent(w, chunk.Data)
			flush(flusher)
		}

		chunk, err = st.Next()
		if errors.Is(err, io.EOF) {
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			flush(flusher)
			t.breaker.Record(true)
			return res, nil, true
		}
		if err != nil {
			err = classify(ctx, sctx, t, err)
			t.breaker.Record(!providers.IsRetryable(err))
			if !errors.Is(err, errClientGone) {
				writeStreamError(w, err)
				flush(flusher)
			}
			return res, err, true
		}
	}
}

// classify turns a failed attempt's error into what the retry loop acts on:
// the client leaving is final, our own timeouts are retryable, and anything
// else keeps the provider's classification.
func classify(clientCtx, attemptCtx context.Context, t *target, err error) error {
	if clientCtx.Err() != nil {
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

func attemptOutcome(err error) string {
	switch {
	case err == nil:
		return "success"
	case errors.Is(err, errClientGone):
		return "client_gone"
	case providers.IsRetryable(err):
		return "retryable_error"
	default:
		return "client_error"
	}
}

func setRouteHeaders(w http.ResponseWriter, t *target, attempt int) {
	h := w.Header()
	h.Set("X-Gateway-Provider", t.provider.Name())
	h.Set("X-Gateway-Model", t.name)
	h.Set("X-Gateway-Attempts", strconv.Itoa(attempt))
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
