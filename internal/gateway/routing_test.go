package gateway

import (
	"net/http"
	"testing"
	"time"
)

func servedBy(t *testing.T, h *harness, body string) string {
	t.Helper()
	resp, out := h.post(body)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, out)
	}
	return resp.Header.Get("X-Gateway-Model")
}

func TestWeightedRoutePicksFirstTargetByWeight(t *testing.T) {
	h := newHarness(t, `
providers:
  a: {type: openai, base_url: "{{upstream:a}}"}
  b: {type: openai, base_url: "{{upstream:b}}"}
routes: {m: {targets: [a/x, b/y], strategy: weighted, weights: [3, 1]}}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`, map[string]http.Handler{"a": okUpstream("from-a"), "b": okUpstream("from-b")})
	draws := []int{0, 2, 3, 1}
	h.gw.intN = func(n int) int {
		if n != 4 {
			t.Errorf("drew from [0, %d), want [0, 4): the sum of the weights", n)
		}
		d := draws[0]
		draws = draws[1:]
		return d
	}
	for i, want := range []string{"a/x", "a/x", "b/y", "a/x"} {
		if got := servedBy(t, h, chatBody); got != want {
			t.Errorf("request %d (draw %d) served by %s, want %s", i, []int{0, 2, 3, 1}[i], got, want)
		}
	}
}

// The weighted pick goes first; the others follow in configured order, not
// rotated from the pick.
func TestWeightedRouteFallsBackToTheRestOfTheChain(t *testing.T) {
	h := newHarness(t, `
providers:
  a: {type: openai, base_url: "{{upstream:a}}"}
  b: {type: openai, base_url: "{{upstream:b}}"}
  c: {type: openai, base_url: "{{upstream:c}}"}
routes: {m: {targets: [a/x, b/y, c/z], strategy: weighted, weights: [1, 1, 1]}}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`, map[string]http.Handler{"a": okUpstream("from-a"), "b": failing(503), "c": okUpstream("from-c")})
	h.gw.intN = func(int) int { return 1 }
	if got := servedBy(t, h, chatBody); got != "a/x" {
		t.Errorf("served by %s, want a/x (b picked and failed; a is next in the chain)", got)
	}
}

func TestLeastLatencyRoutePrefersFastestTarget(t *testing.T) {
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		okUpstream("from-a").ServeHTTP(w, r)
	})
	h := newHarness(t, `
providers:
  a: {type: openai, base_url: "{{upstream:a}}"}
  b: {type: openai, base_url: "{{upstream:b}}"}
routes: {m: {targets: [a/x, b/y], strategy: least_latency}}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`, map[string]http.Handler{"a": slow, "b": okUpstream("from-b")})

	// Each unmeasured target is explored once, in chain order; then the faster wins.
	for i, want := range []string{"a/x", "b/y", "b/y", "b/y"} {
		if got := servedBy(t, h, chatBody); got != want {
			t.Errorf("request %d served by %s, want %s", i, got, want)
		}
	}
	// Streams are measured separately (to the first token), so they explore again.
	stream := `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	for i, want := range []string{"a/x", "b/y", "b/y"} {
		if got := servedBy(t, h, stream); got != want {
			t.Errorf("stream %d served by %s, want %s", i, got, want)
		}
	}
}
