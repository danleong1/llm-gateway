package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/danleong1/llm-gateway/internal/openai"
	"github.com/danleong1/llm-gateway/internal/providers"
)

// result is what a forwarded request produced, for settlement.
type result struct {
	target   *target       // the target that served the response; nil if none did
	usage    *openai.Usage // reported by the provider, when available
	outChars int           // streamed characters, to estimate usage without a report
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

func (g *Gateway) forward(ctx context.Context, w http.ResponseWriter, req *openai.Request, targets []target) result {
	ctx, cancel := context.WithTimeout(ctx, g.cfg.Timeouts.Total)
	defer cancel()
	t := &targets[0]
	preq := &providers.Request{Model: t.model, Body: req}
	if req.Stream {
		return g.stream(ctx, w, t, preq)
	}
	return g.complete(ctx, w, t, preq)
}

func (g *Gateway) complete(ctx context.Context, w http.ResponseWriter, t *target, req *providers.Request) result {
	resp, err := t.provider.Chat(ctx, req)
	if err != nil {
		writeUpstreamError(w, err)
		return result{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Gateway-Provider", t.provider.Name())
	_, _ = w.Write(resp.Body)
	return result{target: t, usage: resp.Usage}
}

func (g *Gateway) stream(ctx context.Context, w http.ResponseWriter, t *target, req *providers.Request) result {
	st, err := t.provider.Stream(ctx, req)
	if err != nil {
		writeUpstreamError(w, err)
		return result{}
	}
	defer st.Close()

	flusher, _ := w.(http.Flusher)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Gateway-Provider", t.provider.Name())
	w.WriteHeader(http.StatusOK)

	res := result{target: t}
	for {
		chunk, err := st.Next()
		if errors.Is(err, io.EOF) {
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			flush(flusher)
			return res
		}
		if err != nil {
			writeStreamError(w, err)
			flush(flusher)
			return res
		}
		res.outChars += len(chunk.Text)
		if chunk.Usage != nil {
			res.usage = chunk.Usage
		}
		if chunk.UsageOnly && !req.Body.WantsUsage() {
			continue
		}
		writeEvent(w, chunk.Data)
		flush(flusher)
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

// writeUpstreamError passes a non-retryable upstream client error (4xx) through
// with its status; anything else becomes a 502.
func writeUpstreamError(w http.ResponseWriter, err error) {
	var pe *providers.Error
	if errors.As(err, &pe) && pe.Status >= 400 && pe.Status < 500 && !pe.Retryable {
		openai.WriteError(w, pe.Status, "upstream_error", pe.Error())
		return
	}
	openai.WriteError(w, http.StatusBadGateway, "upstream_error", err.Error())
}
