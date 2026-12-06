package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strconv"
	"time"

	"github.com/danleong1/llm-gateway/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// requestLog accumulates what a request did, for metrics and the access log.
type requestLog struct {
	start      time.Time
	id         string
	team, key  string
	model      string
	stream     bool
	res        result
	in, out    int
	costMicros int64
}

// observe records the request's metrics, span attributes and one access-log
// line. Prompts and completions are never logged.
func (g *Gateway) observe(ctx context.Context, span trace.Span, rl *requestLog, status int) {
	elapsed := time.Since(rl.start)
	g.m.Requests.WithLabelValues(rl.team, rl.model, strconv.Itoa(status)).Inc()
	telemetry.ObserveWithTrace(ctx, g.m.Duration.WithLabelValues(rl.model, strconv.FormatBool(rl.stream)), elapsed.Seconds())

	targetName := ""
	if t := rl.res.target; t != nil {
		targetName = t.name
		g.m.Tokens.WithLabelValues(rl.team, t.name, "input").Add(float64(rl.in))
		g.m.Tokens.WithLabelValues(rl.team, t.name, "output").Add(float64(rl.out))
		g.m.CostUSD.WithLabelValues(rl.team, t.name).Add(float64(rl.costMicros) / 1e6)
		span.SetAttributes(
			attribute.String("gen_ai.system", t.provider.Name()),
			attribute.String("gen_ai.response.model", t.model),
			attribute.Int("gen_ai.usage.input_tokens", rl.in),
			attribute.Int("gen_ai.usage.output_tokens", rl.out),
		)
	}
	span.SetAttributes(
		attribute.Int("http.response.status_code", status),
		attribute.Int("gateway.attempts", rl.res.attempts),
		attribute.Int64("gateway.cost_micros", rl.costMicros),
	)
	if status >= 500 {
		span.SetStatus(codes.Error, http.StatusText(status))
	}

	g.recordUsage(rl, status, elapsed)

	g.log.Info("request",
		"request_id", rl.id,
		"trace_id", span.SpanContext().TraceID().String(),
		"team", rl.team, "key", rl.key, "model", rl.model, "target", targetName,
		"stream", rl.stream, "status", status, "attempts", rl.res.attempts,
		"latency_ms", elapsed.Milliseconds(),
		"input_tokens", rl.in, "output_tokens", rl.out, "cost_micros", rl.costMicros,
	)
}

// statusRecorder captures the response status while still letting handlers
// stream (Flush) through it.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wroteHeader {
		s.status, s.wroteHeader = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	s.wroteHeader = true
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func newRequestID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
