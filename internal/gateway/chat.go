package gateway

import (
	"context"
	"errors"
	"io"
	"net/http"

	"github.com/danleong1/llm-gateway/internal/openai"
	"github.com/danleong1/llm-gateway/internal/providers"
)

func (g *Gateway) serveChat(w http.ResponseWriter, r *http.Request) {
	principal, err := g.auth.Authenticate(r)
	if err != nil {
		openai.WriteError(w, http.StatusUnauthorized, "authentication_error", err.Error())
		return
	}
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
	if !principal.Allows(req.Model) {
		openai.WriteError(w, http.StatusForbidden, "permission_denied", "this key may not use model "+quote(req.Model))
		return
	}
	targets, err := g.resolve(req.Model)
	if err != nil {
		openai.WriteError(w, http.StatusNotFound, "model_not_found", err.Error())
		return
	}
	t := targets[0]
	preq := &providers.Request{Model: t.model, Body: req}

	ctx, cancel := context.WithTimeout(r.Context(), g.cfg.Timeouts.Total)
	defer cancel()
	if req.Stream {
		g.stream(ctx, w, t, preq)
		return
	}
	g.complete(ctx, w, t, preq)
}

func (g *Gateway) complete(ctx context.Context, w http.ResponseWriter, t target, req *providers.Request) {
	resp, err := t.provider.Chat(ctx, req)
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Gateway-Provider", t.provider.Name())
	_, _ = w.Write(resp.Body)
}

func (g *Gateway) stream(ctx context.Context, w http.ResponseWriter, t target, req *providers.Request) {
	st, err := t.provider.Stream(ctx, req)
	if err != nil {
		writeUpstreamError(w, err)
		return
	}
	defer st.Close()

	flusher, _ := w.(http.Flusher)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Gateway-Provider", t.provider.Name())
	w.WriteHeader(http.StatusOK)

	for {
		chunk, err := st.Next()
		if errors.Is(err, io.EOF) {
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			flush(flusher)
			return
		}
		if err != nil {
			writeStreamError(w, err)
			flush(flusher)
			return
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
