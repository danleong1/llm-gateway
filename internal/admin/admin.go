// Package admin serves the control-plane API under /admin: teams, their keys
// and their usage, backed by the Postgres store. Every route needs the admin
// bearer token.
package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/danleong1/llm-gateway/internal/auth"
	"github.com/danleong1/llm-gateway/internal/openai"
	"github.com/danleong1/llm-gateway/internal/store"
)

const maxBodyBytes = 1 << 20

// teamIDPattern keeps team IDs safe inside Redis hash tags, metric labels and URLs.
var teamIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

type api struct {
	store     *store.Store
	auth      *auth.Authenticator
	tokenHash [sha256.Size]byte
	log       *slog.Logger
	now       func() time.Time
}

// New returns the admin API. authn is the gateway's authenticator, so changes
// made here reach this replica's key cache at once.
func New(st *store.Store, authn *auth.Authenticator, token string, log *slog.Logger) http.Handler {
	a := &api{store: st, auth: authn, tokenHash: sha256.Sum256([]byte(token)), log: log, now: time.Now}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/teams", a.createTeam)
	mux.HandleFunc("GET /admin/teams", a.listTeams)
	mux.HandleFunc("PATCH /admin/teams/{id}", a.updateTeam)
	mux.HandleFunc("POST /admin/teams/{id}/keys", a.createKey)
	mux.HandleFunc("GET /admin/teams/{id}/usage", a.usage)
	mux.HandleFunc("DELETE /admin/keys/{id}", a.revokeKey)
	mux.HandleFunc("/admin/", func(w http.ResponseWriter, r *http.Request) {
		openai.WriteError(w, http.StatusNotFound, "not_found", "no admin route "+r.Method+" "+r.URL.Path)
	})
	return a.requireToken(mux)
}

// requireToken checks the bearer token. Both sides are hashed first so the
// constant-time compare also hides the token's length.
func (a *api) requireToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		got := sha256.Sum256([]byte(token))
		if !ok || subtle.ConstantTimeCompare(got[:], a.tokenHash[:]) != 1 {
			openai.WriteError(w, http.StatusUnauthorized, "authentication_error", "invalid or missing admin token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

type teamRequest struct {
	ID                  string `json:"id"`
	Name                string `json:"name"`
	RPM                 int    `json:"rpm"`
	TPM                 int    `json:"tpm"`
	MonthlyBudgetMicros int64  `json:"monthly_budget_micros"`
	SoftLimitPct        int    `json:"soft_limit_pct"`
}

func (a *api) createTeam(w http.ResponseWriter, r *http.Request) {
	var req teamRequest
	if !decode(w, r, &req) {
		return
	}
	if !teamIDPattern.MatchString(req.ID) {
		badRequest(w, "id must be 1-63 characters of a-z, 0-9, '-' or '_', starting with a letter or digit")
		return
	}
	if msg := validateLimits(&req.RPM, &req.TPM, &req.MonthlyBudgetMicros, &req.SoftLimitPct); msg != "" {
		badRequest(w, msg)
		return
	}
	team, err := a.store.CreateTeam(r.Context(), store.Team{
		ID: req.ID, Name: req.Name, RPM: req.RPM, TPM: req.TPM,
		MonthlyBudgetMicros: req.MonthlyBudgetMicros, SoftLimitPct: req.SoftLimitPct,
	})
	if err != nil {
		a.storeError(w, err, "team "+quote(req.ID))
		return
	}
	writeJSON(w, http.StatusCreated, team)
}

func (a *api) listTeams(w http.ResponseWriter, r *http.Request) {
	teams, err := a.store.ListTeams(r.Context())
	if err != nil {
		a.storeError(w, err, "teams")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": teams})
}

// updateTeam changes limits or budget. This replica applies them from the
// team's next request; other replicas within postgres.key_cache_ttl.
func (a *api) updateTeam(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var patch store.TeamPatch
	if !decode(w, r, &patch) {
		return
	}
	if patch == (store.TeamPatch{}) {
		badRequest(w, "nothing to change: set name, rpm, tpm, monthly_budget_micros or soft_limit_pct")
		return
	}
	if msg := validateLimits(patch.RPM, patch.TPM, patch.MonthlyBudgetMicros, patch.SoftLimitPct); msg != "" {
		badRequest(w, msg)
		return
	}
	team, err := a.store.UpdateTeam(r.Context(), id, patch)
	if err != nil {
		a.storeError(w, err, "team "+quote(id))
		return
	}
	a.auth.InvalidateTeam(id)
	writeJSON(w, http.StatusOK, team)
}

type keyRequest struct {
	Name   string   `json:"name"`
	RPM    int      `json:"rpm"`
	TPM    int      `json:"tpm"`
	Models []string `json:"models"`
}

// keyResponse carries the plaintext key: the only time it is ever shown.
type keyResponse struct {
	store.Key
	Plaintext string `json:"key"`
}

func (a *api) createKey(w http.ResponseWriter, r *http.Request) {
	teamID := r.PathValue("id")
	var req keyRequest
	if !decode(w, r, &req) {
		return
	}
	if msg := validateLimits(&req.RPM, &req.TPM, nil, nil); msg != "" {
		badRequest(w, msg)
		return
	}
	for _, m := range req.Models {
		if m == "" {
			badRequest(w, "models must not contain an empty name")
			return
		}
	}
	plaintext, hash, err := auth.GenerateKey()
	if err != nil {
		a.storeError(w, err, "key")
		return
	}
	id, err := newKeyID()
	if err != nil {
		a.storeError(w, err, "key")
		return
	}
	key, err := a.store.CreateKey(r.Context(), store.Key{
		ID: id, TeamID: teamID, Hash: hash, Prefix: plaintext[:11], Name: req.Name,
		RPM: req.RPM, TPM: req.TPM, Models: req.Models,
	})
	if err != nil {
		a.storeError(w, err, "team "+quote(teamID))
		return
	}
	writeJSON(w, http.StatusCreated, keyResponse{Key: key, Plaintext: plaintext})
}

// revokeKey revokes a key in Postgres and drops it from this replica's cache;
// other replicas reject it within postgres.key_cache_ttl.
func (a *api) revokeKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	key, err := a.store.RevokeKey(r.Context(), id)
	if err != nil {
		a.storeError(w, err, "key "+quote(id))
		return
	}
	a.auth.Invalidate(key.Hash)
	writeJSON(w, http.StatusOK, key)
}

type usageResponse struct {
	TeamID  string             `json:"team_id"`
	From    time.Time          `json:"from"`
	To      time.Time          `json:"to"`
	GroupBy store.GroupBy      `json:"group_by"`
	Data    []store.UsageGroup `json:"data"`
	Total   store.UsageGroup   `json:"total"`
}

// usage totals the team's ledger rows in [from, to), by model or by UTC day.
// from defaults to the start of this month and to to now.
func (a *api) usage(w http.ResponseWriter, r *http.Request) {
	teamID := r.PathValue("id")
	q := r.URL.Query()
	now := a.now().UTC()
	from, err := parseTime(q.Get("from"), store.MonthStart(now))
	if err != nil {
		badRequest(w, "from: "+err.Error())
		return
	}
	to, err := parseTime(q.Get("to"), now)
	if err != nil {
		badRequest(w, "to: "+err.Error())
		return
	}
	if !from.Before(to) {
		badRequest(w, "from must be before to")
		return
	}
	groupBy := store.GroupBy(q.Get("group_by"))
	if groupBy == "" {
		groupBy = store.GroupByModel
	}
	if !store.ValidGroupBy(groupBy) {
		badRequest(w, "group_by must be model or day")
		return
	}

	exists, err := a.store.TeamExists(r.Context(), teamID)
	if err != nil {
		a.storeError(w, err, "usage")
		return
	}
	if !exists {
		a.storeError(w, store.ErrNotFound, "team "+quote(teamID))
		return
	}
	groups, err := a.store.UsageSummary(r.Context(), teamID, from, to, groupBy)
	if err != nil {
		a.storeError(w, err, "usage")
		return
	}
	resp := usageResponse{TeamID: teamID, From: from, To: to, GroupBy: groupBy, Data: groups}
	for _, g := range groups {
		resp.Total.Requests += g.Requests
		resp.Total.PromptTokens += g.PromptTokens
		resp.Total.CompletionTokens += g.CompletionTokens
		resp.Total.CostMicros += g.CostMicros
	}
	writeJSON(w, http.StatusOK, resp)
}

// parseTime accepts RFC 3339 or a UTC date (YYYY-MM-DD); empty gives def.
func parseTime(s string, def time.Time) (time.Time, error) {
	if s == "" {
		return def, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is neither RFC 3339 nor YYYY-MM-DD", s)
	}
	return t, nil
}

// validateLimits checks the fields that are set (non-nil) and returns what is
// wrong, or "".
func validateLimits(rpm, tpm *int, budgetMicros *int64, softLimitPct *int) string {
	switch {
	case rpm != nil && *rpm < 0:
		return "rpm must not be negative"
	case tpm != nil && *tpm < 0:
		return "tpm must not be negative"
	case budgetMicros != nil && *budgetMicros < 0:
		return "monthly_budget_micros must not be negative"
	case softLimitPct != nil && (*softLimitPct < 0 || *softLimitPct > 100):
		return "soft_limit_pct must be 0-100"
	}
	return ""
}

// newKeyID returns "key_" and 12 random hex characters.
func newKeyID() (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "key_" + hex.EncodeToString(b), nil
}

// storeError maps a store error to its status: 404, 409, or 503 when the
// store itself failed.
func (a *api) storeError(w http.ResponseWriter, err error, what string) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		openai.WriteError(w, http.StatusNotFound, "not_found", what+" not found")
	case errors.Is(err, store.ErrConflict):
		openai.WriteError(w, http.StatusConflict, "conflict", what+" already exists")
	default:
		a.log.Error("admin request failed", "what", what, "err", err)
		openai.WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "store unavailable")
	}
}

// decode reads a JSON body into v, rejecting unknown fields, and writes a 400
// when it cannot.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		badRequest(w, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func badRequest(w http.ResponseWriter, msg string) {
	openai.WriteError(w, http.StatusBadRequest, "invalid_request_error", msg)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func quote(s string) string { return fmt.Sprintf("%q", s) }
