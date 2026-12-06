package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/danleong1/llm-gateway/internal/auth"
	"github.com/danleong1/llm-gateway/internal/store"
	"github.com/danleong1/llm-gateway/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m) }

const token = "test-admin-token"

type adminHarness struct {
	t     *testing.T
	st    *store.Store
	authn *auth.Authenticator
	srv   *httptest.Server
}

func newAdminHarness(t *testing.T) *adminHarness {
	st := storetest.New(t)
	authn := auth.NewCached(st, time.Minute)
	srv := httptest.NewServer(New(st, authn, token, slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(srv.Close)
	return &adminHarness{t: t, st: st, authn: authn, srv: srv}
}

// do sends an admin request with the token and decodes the JSON response.
func (h *adminHarness) do(method, path, body string) (int, map[string]any) {
	h.t.Helper()
	return h.doWithAuth("Bearer "+token, method, path, body)
}

func (h *adminHarness) doWithAuth(authorization, method, path, body string) (int, map[string]any) {
	h.t.Helper()
	req, err := http.NewRequest(method, h.srv.URL+path, strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		h.t.Fatalf("%s %s: decode: %v", method, path, err)
	}
	return resp.StatusCode, out
}

func errorType(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	s, _ := e["type"].(string)
	return s
}

func TestRequiresAdminToken(t *testing.T) {
	h := newAdminHarness(t)
	for _, authorization := range []string{"", "Bearer ", "Bearer wrong", "Bearer " + token + "x", token} {
		status, body := h.doWithAuth(authorization, "GET", "/admin/teams", "")
		if status != http.StatusUnauthorized || errorType(body) != "authentication_error" {
			t.Errorf("Authorization %q: %d %v, want 401 authentication_error", authorization, status, body)
		}
	}
	if status, _ := h.do("GET", "/admin/teams", ""); status != http.StatusOK {
		t.Errorf("valid token: %d", status)
	}
	if status, body := h.doWithAuth("", "GET", "/admin/nope", ""); status != http.StatusUnauthorized {
		t.Errorf("unknown route without a token: %d %v, want 401 before any routing", status, body)
	}
}

func TestTeamCreateListUpdate(t *testing.T) {
	h := newAdminHarness(t)

	status, body := h.do("POST", "/admin/teams", `{"id":"search","name":"Search","rpm":60,"monthly_budget_micros":5000000,"soft_limit_pct":80}`)
	if status != http.StatusCreated || body["id"] != "search" || body["monthly_budget_micros"] != 5e6 || body["created_at"] == nil {
		t.Fatalf("create: %d %v", status, body)
	}
	for _, tc := range []struct {
		name, body string
		status     int
		errType    string
	}{
		{"duplicate", `{"id":"search"}`, http.StatusConflict, "conflict"},
		{"missing id", `{"name":"x"}`, http.StatusBadRequest, "invalid_request_error"},
		{"id with a brace", `{"id":"a{b}"}`, http.StatusBadRequest, "invalid_request_error"},
		{"uppercase id", `{"id":"Search"}`, http.StatusBadRequest, "invalid_request_error"},
		{"negative rpm", `{"id":"x","rpm":-1}`, http.StatusBadRequest, "invalid_request_error"},
		{"negative budget", `{"id":"x","monthly_budget_micros":-1}`, http.StatusBadRequest, "invalid_request_error"},
		{"soft limit above 100", `{"id":"x","soft_limit_pct":101}`, http.StatusBadRequest, "invalid_request_error"},
		{"budget in dollars", `{"id":"x","monthly_budget_usd":5}`, http.StatusBadRequest, "invalid_request_error"},
		{"not JSON", `{`, http.StatusBadRequest, "invalid_request_error"},
	} {
		if status, body := h.do("POST", "/admin/teams", tc.body); status != tc.status || errorType(body) != tc.errType {
			t.Errorf("%s: %d %v, want %d %s", tc.name, status, body, tc.status, tc.errType)
		}
	}
	if status, _ := h.do("POST", "/admin/teams", `{"id":"alpha"}`); status != http.StatusCreated {
		t.Fatalf("create alpha: %d", status)
	}

	status, body = h.do("GET", "/admin/teams", "")
	data, _ := body["data"].([]any)
	if status != http.StatusOK || len(data) != 2 || data[0].(map[string]any)["id"] != "alpha" {
		t.Fatalf("list: %d %v", status, body)
	}

	status, body = h.do("PATCH", "/admin/teams/search", `{"tpm":1000,"monthly_budget_micros":0}`)
	if status != http.StatusOK || body["tpm"] != 1000.0 || body["monthly_budget_micros"] != 0.0 || body["rpm"] != 60.0 || body["name"] != "Search" {
		t.Fatalf("patch: %d %v", status, body)
	}
	for _, tc := range []struct {
		name, path, body string
		status           int
	}{
		{"empty patch", "/admin/teams/search", `{}`, http.StatusBadRequest},
		{"invalid patch", "/admin/teams/search", `{"soft_limit_pct":-5}`, http.StatusBadRequest},
		{"unknown field", "/admin/teams/search", `{"id":"renamed"}`, http.StatusBadRequest},
		{"unknown team", "/admin/teams/nope", `{"rpm":1}`, http.StatusNotFound},
	} {
		if status, body := h.do("PATCH", tc.path, tc.body); status != tc.status {
			t.Errorf("%s: %d %v, want %d", tc.name, status, body, tc.status)
		}
	}
	if status, body := h.do("GET", "/admin/nope", ""); status != http.StatusNotFound || errorType(body) != "not_found" {
		t.Errorf("unknown route: %d %v", status, body)
	}
}

// A PATCH reaches this replica's key cache at once: the next lookup carries
// the new limits.
func TestTeamUpdateInvalidatesCachedKeys(t *testing.T) {
	h := newAdminHarness(t)
	h.do("POST", "/admin/teams", `{"id":"search","rpm":1}`)
	_, body := h.do("POST", "/admin/teams/search/keys", `{}`)
	key := body["key"].(string)
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	if p, err := h.authn.Authenticate(r); err != nil || p.Team.RPM != 1 {
		t.Fatalf("before: %+v, %v", p, err)
	}
	h.do("PATCH", "/admin/teams/search", `{"rpm":50,"monthly_budget_micros":7}`)
	p, err := h.authn.Authenticate(r)
	if err != nil || p.Team.RPM != 50 || p.Team.MonthlyBudgetMicros != 7 {
		t.Errorf("after PATCH: %+v, %v; want rpm 50 and budget 7 without waiting for the cache", p.Team, err)
	}
}

func TestKeyCreateAuthenticateRevoke(t *testing.T) {
	h := newAdminHarness(t)
	h.do("POST", "/admin/teams", `{"id":"search"}`)

	status, body := h.do("POST", "/admin/teams/search/keys", `{"name":"prod","rpm":5,"models":["fast"]}`)
	if status != http.StatusCreated {
		t.Fatalf("create key: %d %v", status, body)
	}
	key, _ := body["key"].(string)
	id, _ := body["id"].(string)
	if !strings.HasPrefix(key, "gw-") || len(key) != 35 || body["prefix"] != key[:11] || !strings.HasPrefix(id, "key_") {
		t.Fatalf("create key: %v", body)
	}
	if _, ok := body["hash"]; ok {
		t.Error("the response exposes the key hash")
	}
	if body["team_id"] != "search" || body["rpm"] != 5.0 || body["revoked_at"] != nil {
		t.Errorf("create key: %v", body)
	}

	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	p, err := h.authn.Authenticate(r)
	if err != nil || p.Key.ID != id || !p.Allows("fast") || p.Allows("smart") {
		t.Fatalf("new key: %+v, %v", p, err)
	}

	for _, tc := range []struct {
		name, path, body string
		status           int
	}{
		{"unknown team", "/admin/teams/nope/keys", `{}`, http.StatusNotFound},
		{"negative tpm", "/admin/teams/search/keys", `{"tpm":-1}`, http.StatusBadRequest},
		{"empty model", "/admin/teams/search/keys", `{"models":[""]}`, http.StatusBadRequest},
	} {
		if status, body := h.do("POST", tc.path, tc.body); status != tc.status {
			t.Errorf("%s: %d %v, want %d", tc.name, status, body, tc.status)
		}
	}

	status, body = h.do("DELETE", "/admin/keys/"+id, "")
	if status != http.StatusOK || body["revoked_at"] == nil {
		t.Fatalf("revoke: %d %v", status, body)
	}
	if _, err := h.authn.Authenticate(r); !errors.Is(err, auth.ErrUnauthorized) {
		t.Errorf("revoked key on the revoking replica: err = %v, want ErrUnauthorized at once", err)
	}
	if status, _ := h.do("DELETE", "/admin/keys/"+id, ""); status != http.StatusOK {
		t.Errorf("revoking twice: %d, want 200", status)
	}
	if status, body := h.do("DELETE", "/admin/keys/nope", ""); status != http.StatusNotFound || errorType(body) != "not_found" {
		t.Errorf("revoke unknown key: %d %v", status, body)
	}
}

func TestUsageByModelAndDay(t *testing.T) {
	h := newAdminHarness(t)
	h.do("POST", "/admin/teams", `{"id":"search"}`)
	month := store.MonthStart(time.Now())
	day1, day2 := month.Add(time.Hour), month.Add(25*time.Hour)
	if err := h.st.InsertUsage(context.Background(), []store.Usage{
		{RequestID: "r1", TeamID: "search", KeyID: "k", LogicalModel: "smart", Provider: "mock", Model: "large", PromptTokens: 10, CompletionTokens: 5, CostMicros: 300, Status: 200, Attempts: 1, CreatedAt: day1},
		{RequestID: "r2", TeamID: "search", KeyID: "k", LogicalModel: "smart", Provider: "mock", Model: "large", PromptTokens: 4, CompletionTokens: 1, CostMicros: 100, Status: 200, Attempts: 1, CreatedAt: day2},
		{RequestID: "r3", TeamID: "other", KeyID: "o", LogicalModel: "smart", Provider: "mock", Model: "large", CostMicros: 999, Status: 200, Attempts: 1, CreatedAt: day1},
	}); err != nil {
		t.Fatal(err)
	}
	to := month.AddDate(0, 1, 0).Format(time.RFC3339)

	status, body := h.do("GET", "/admin/teams/search/usage?to="+to, "")
	if status != http.StatusOK || body["group_by"] != "model" {
		t.Fatalf("default group_by: %d %v", status, body)
	}
	data := body["data"].([]any)
	total := body["total"].(map[string]any)
	if len(data) != 1 || data[0].(map[string]any)["group"] != "mock/large" || total["cost_micros"] != 400.0 || total["requests"] != 2.0 {
		t.Errorf("by model: %v", body)
	}
	if body["from"] != month.Format(time.RFC3339) {
		t.Errorf("from = %v, want the start of this month %s", body["from"], month.Format(time.RFC3339))
	}

	status, body = h.do("GET", "/admin/teams/search/usage?group_by=day&from="+day1.Format(time.DateOnly)+"&to="+to, "")
	data, _ = body["data"].([]any)
	if status != http.StatusOK || len(data) != 2 || data[1].(map[string]any)["group"] != day2.Format(time.DateOnly) || data[1].(map[string]any)["prompt_tokens"] != 4.0 {
		t.Errorf("by day: %d %v", status, body)
	}

	for _, tc := range []struct {
		name, query string
		status      int
	}{
		{"unknown group_by", "?group_by=key", http.StatusBadRequest},
		{"bad from", "?from=yesterday", http.StatusBadRequest},
		{"from after to", "?from=2026-02-01&to=2026-01-01", http.StatusBadRequest},
	} {
		if status, body := h.do("GET", "/admin/teams/search/usage"+tc.query, ""); status != tc.status {
			t.Errorf("%s: %d %v, want %d", tc.name, status, body, tc.status)
		}
	}
	if status, body := h.do("GET", "/admin/teams/nope/usage", ""); status != http.StatusNotFound {
		t.Errorf("unknown team: %d %v, want 404", status, body)
	}
}

func TestStoreDownIsServiceUnavailable(t *testing.T) {
	h := newAdminHarness(t)
	h.st.Close()
	if status, body := h.do("GET", "/admin/teams", ""); status != http.StatusServiceUnavailable || errorType(body) != "service_unavailable" {
		t.Errorf("store down: %d %v, want 503 service_unavailable", status, body)
	}
}
