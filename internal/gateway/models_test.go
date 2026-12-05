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

func TestModelsListsRoutesAndAllowedTargets(t *testing.T) {
	h := newHarness(t, allowlistConfig, map[string]http.Handler{"a": okUpstream("a"), "b": okUpstream("b")})
	resp, err := http.Get(h.srv.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var list struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	var ids, owners []string
	for _, m := range list.Data {
		ids = append(ids, m.ID)
		owners = append(owners, m.OwnedBy)
	}
	if want := []string{"a/direct", "a/x", "b/y", "m"}; !slices.Equal(ids, want) {
		t.Errorf("ids = %v, want %v", ids, want)
	}
	if want := []string{"a", "a", "b", "llm-gateway"}; !slices.Equal(owners, want) {
		t.Errorf("owned_by = %v, want %v", owners, want)
	}
}
