package gateway

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

const allowlistConfig = `
providers:
  a: {type: openai, base_url: "{{upstream:a}}", models: [direct]}
  b: {type: openai, base_url: "{{upstream:b}}"}
routes: {m: {targets: [a/x, b/y]}}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`

// A concrete model is callable only if a route targets it or its provider
// lists it. Anything else would mint new target and model label values and
// breakers per request.
func TestUnlistedConcreteModelIsNotFound(t *testing.T) {
	var aCalls atomic.Int64
	h := newHarness(t, allowlistConfig, map[string]http.Handler{
		"a": counting(&aCalls, okUpstream("from-a")),
		"b": okUpstream("from-b"),
	})

	for _, model := range []string{"a/x", "b/y", "a/direct"} {
		resp, body := h.post(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`)
		if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Model") != model {
			t.Errorf("%s: %d model=%q %s", model, resp.StatusCode, resp.Header.Get("X-Gateway-Model"), body)
		}
	}
	callsBefore := aCalls.Load()
	for _, model := range []string{"a/unlisted", "b/direct", "nope/x", "a/"} {
		resp, body := h.post(`{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`)
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(body, "model_not_found") {
			t.Errorf("%s: %d %s, want 404 model_not_found", model, resp.StatusCode, body)
		}
	}
	if aCalls.Load() != callsBefore {
		t.Error("an unlisted model reached the upstream")
	}
	metrics := h.metrics()
	for _, label := range []string{`"a/unlisted"`, `"b/direct"`, `"nope/x"`} {
		if strings.Contains(metrics, label) {
			t.Errorf("metrics carry the unlisted model %s as a label", label)
		}
	}
	if !strings.Contains(metrics, `gateway_requests_total{model="unknown",status="404",team="t"} 4`) {
		t.Error("rejected models should be counted under model=\"unknown\"")
	}
}

// models lists /v1/models as seen with the given bearer key ("" for none).
func (h *harness) models(key string) (status int, ids, owners []string) {
	h.t.Helper()
	req, _ := http.NewRequest("GET", h.srv.URL+"/v1/models", nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil, nil
	}
	var list struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		h.t.Fatal(err)
	}
	for _, m := range list.Data {
		ids = append(ids, m.ID)
		owners = append(owners, m.OwnedBy)
	}
	return resp.StatusCode, ids, owners
}

func TestModelsListsRoutesAndAllowedTargets(t *testing.T) {
	h := newHarness(t, allowlistConfig, map[string]http.Handler{"a": okUpstream("a"), "b": okUpstream("b")})
	status, ids, owners := h.models(testKey)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if want := []string{"a/direct", "a/x", "b/y", "m"}; !slices.Equal(ids, want) {
		t.Errorf("ids = %v, want %v", ids, want)
	}
	if want := []string{"a", "a", "b", "llm-gateway"}; !slices.Equal(owners, want) {
		t.Errorf("owned_by = %v, want %v", owners, want)
	}
}

// /v1/models lists the models this key may use: it needs a valid key, and a
// key with an allowlist sees only the models on it.
func TestModelsRequiresKeyAndFollowsItsAllowlist(t *testing.T) {
	h := newHarness(t, `
providers:
  a: {type: openai, base_url: "{{upstream:a}}", models: [direct]}
  b: {type: openai, base_url: "{{upstream:b}}"}
routes: {m: {targets: [a/x, b/y]}}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}", models: [m, a/direct, a/unlisted]}]}]
`, map[string]http.Handler{"a": okUpstream("a"), "b": okUpstream("b")})

	for _, key := range []string{"", "gw-wrong"} {
		if status, ids, _ := h.models(key); status != http.StatusUnauthorized {
			t.Errorf("key %q: status = %d, ids = %v, want 401", key, status, ids)
		}
	}
	status, ids, _ := h.models(testKey)
	if want := []string{"a/direct", "m"}; status != http.StatusOK || !slices.Equal(ids, want) {
		t.Errorf("status = %d, ids = %v, want 200 %v", status, ids, want)
	}
}
