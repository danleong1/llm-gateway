package gateway

import (
	"io"
	"net/http"

	"github.com/danleong1/llm-gateway/internal/openai"
)

// serveChat runs one request through the pipeline:
// authenticate → parse → authorize model → resolve targets → admit (rate limits,
// budget hold) → forward to a provider → settle (reconcile estimates with real
// usage and cost).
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

	maxOut := req.MaxOutputTokens()
	if maxOut <= 0 {
		maxOut = g.cfg.Defaults.MaxTokens
	}
	adm := &admission{principal: principal, targets: targets, estPrompt: req.EstimatePromptTokens(), estOutput: maxOut}
	if !g.admit(r.Context(), w, adm) {
		return
	}

	res := g.forward(r.Context(), w, req, targets)
	g.settle(r.Context(), adm, res)
}
