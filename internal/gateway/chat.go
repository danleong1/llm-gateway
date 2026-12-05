package gateway

import (
	"io"
	"net/http"
	"time"

	"github.com/danleong1/llm-gateway/internal/openai"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

// serveChat runs one request through the pipeline:
// authenticate → parse → authorize model → resolve targets → admit (rate limits,
// budget hold) → forward to a provider → settle (reconcile estimates with real
// usage and cost) → record metrics, trace and access log.
func (g *Gateway) serveChat(w http.ResponseWriter, r *http.Request) {
	rl := &requestLog{start: time.Now(), id: newRequestID(), team: "unknown", model: "unknown"}

	ctx := otel.GetTextMapPropagator().Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	ctx, span := g.tracer.Start(ctx, "chat.completions", trace.WithSpanKind(trace.SpanKindServer))
	defer span.End()

	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	w = newDeadlineWriter(rec, g.cfg.Timeouts.ClientWrite)
	w.Header().Set("X-Gateway-Request-Id", rl.id)
	if sc := span.SpanContext(); sc.IsValid() {
		w.Header().Set("X-Gateway-Trace-Id", sc.TraceID().String())
	}
	g.m.Inflight.Inc()
	defer g.m.Inflight.Dec()
	defer func() { g.observe(ctx, span, rl, rec.status) }()

	principal, err := g.auth.Authenticate(r)
	if err != nil {
		openai.WriteError(w, http.StatusUnauthorized, "authentication_error", err.Error())
		return
	}
	rl.team, rl.key = principal.Team.ID, principal.Key.ID

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil || len(body) > maxBodyBytes {
		openai.WriteError(w, http.StatusBadRequest, "invalid_request_error", "could not read request body")
		return
	}
	req, err := openai.ParseRequest(body)
	if err != nil {
		openai.WriteError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	rl.stream = req.Stream
	if !principal.Allows(req.Model) {
		openai.WriteError(w, http.StatusForbidden, "permission_denied", "this key may not use model "+quote(req.Model))
		return
	}
	targets, err := g.resolve(req.Model)
	if err != nil {
		openai.WriteError(w, http.StatusNotFound, "model_not_found", err.Error())
		return
	}
	rl.model = req.Model // only set once it is known to be valid: it is a metric label
	span.SetAttributes(
		attribute.String("gateway.team", rl.team),
		attribute.String("gen_ai.request.model", req.Model),
		attribute.Bool("gateway.stream", req.Stream),
	)

	maxOut := req.MaxOutputTokens()
	if maxOut <= 0 {
		maxOut = g.cfg.Defaults.MaxTokens
	}
	adm := &admission{requestID: rl.id, principal: principal, targets: targets, estPrompt: req.EstimatePromptTokens(), estOutput: maxOut}
	if !g.admit(ctx, w, adm) {
		return
	}

	rl.res = g.forward(ctx, w, req, targets, rl.start)
	rl.in, rl.out, rl.costMicros = g.settle(ctx, adm, rl.res)
}
