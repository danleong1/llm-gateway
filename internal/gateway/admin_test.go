package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// admin sends an admin API request with the harness's admin token.
func (h *harness) admin(method, path, body string) (int, map[string]any) {
	h.t.Helper()
	req, _ := http.NewRequest(method, h.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testAdminToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out
}

func TestAdminAPIOnlyWithStoreAndToken(t *testing.T) {
	h := newHarness(t, `
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`, map[string]http.Handler{"a": okUpstream("hi")})
	if status, _ := h.admin("GET", "/admin/teams", ""); status != http.StatusNotFound {
		t.Errorf("config store: /admin/teams = %d, want 404", status)
	}

	h = newStoreHarness(t, storeConfig, map[string]http.Handler{"a": okUpstream("hi")})
	status, body := h.admin("GET", "/admin/teams", "")
	if data, _ := body["data"].([]any); status != http.StatusOK || len(data) != 1 {
		t.Errorf("postgres store with a token: %d %v, want the seeded team", status, body)
	}
}

// Through the gateway: a team and key made with the admin API serve traffic,
// a limit raised by PATCH applies to the next request, and a revoked key is
// rejected on its next request.
func TestAdminChangesApplyWithoutRestart(t *testing.T) {
	h := newStoreHarness(t, storeConfig, map[string]http.Handler{"a": okUpstream("hi")})
	if status, body := h.admin("POST", "/admin/teams", `{"id":"ops","rpm":1}`); status != http.StatusCreated {
		t.Fatalf("create team: %d %v", status, body)
	}
	_, body := h.admin("POST", "/admin/teams/ops/keys", `{"name":"ci"}`)
	key, _ := body["key"].(string)
	keyID, _ := body["id"].(string)

	if resp, b := h.postAs(key, chatBody); resp.StatusCode != 200 {
		t.Fatalf("new key: %d %s", resp.StatusCode, b)
	}
	if resp, _ := h.postAs(key, chatBody); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second request at rpm 1: %d, want 429", resp.StatusCode)
	}

	h.admin("PATCH", "/admin/teams/ops", `{"rpm":0,"monthly_budget_micros":1}`)
	if resp, b := h.postAs(key, chatBody); resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("after PATCH to unlimited rpm and a 1-micro budget: %d %s, want 402", resp.StatusCode, b)
	}
	h.admin("PATCH", "/admin/teams/ops", `{"monthly_budget_micros":0}`)
	if resp, b := h.postAs(key, chatBody); resp.StatusCode != 200 {
		t.Fatalf("after PATCH to an unlimited budget: %d %s", resp.StatusCode, b)
	}

	if status, _ := h.admin("DELETE", "/admin/keys/"+keyID, ""); status != http.StatusOK {
		t.Fatalf("revoke: %d", status)
	}
	if resp, _ := h.postAs(key, chatBody); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("revoked key: %d, want 401", resp.StatusCode)
	}
}
