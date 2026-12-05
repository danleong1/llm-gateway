package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danleong1/llm-gateway/internal/openai"
)

// counting wraps a handler and counts calls.
func counting(n *atomic.Int64, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		h.ServeHTTP(w, r)
	})
}

func failing(status int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"error":{"message":"boom"}}`)
	})
}

const twoTargets = `
providers:
  a: {type: openai, base_url: "{{upstream:a}}"}
  b: {type: openai, base_url: "{{upstream:b}}"}
routes: {m: {targets: [a/x, b/y]}}
timeouts: {first_token: 100ms}
retry: {backoff_base: 1ms, backoff_max: 2ms}
circuit_breaker: {min_requests: 2, failure_rate: 0.5, open_duration: 1m}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`

func TestFailsOverOnRetryableError(t *testing.T) {
	var aCalls, bCalls atomic.Int64
	h := newHarness(t, twoTargets, map[string]http.Handler{
		"a": counting(&aCalls, failing(503)),
		"b": counting(&bCalls, okUpstream("from-b")),
	})
	resp, body := h.post(chatBody)
	if resp.StatusCode != 200 || !strings.Contains(body, "from-b") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Gateway-Model") != "b/y" || resp.Header.Get("X-Gateway-Attempts") != "2" {
		t.Errorf("headers: model=%q attempts=%q", resp.Header.Get("X-Gateway-Model"), resp.Header.Get("X-Gateway-Attempts"))
	}
}

func TestDoesNotFailOverOnClientError(t *testing.T) {
	var bCalls atomic.Int64
	h := newHarness(t, twoTargets, map[string]http.Handler{
		"a": failing(400),
		"b": counting(&bCalls, okUpstream("from-b")),
	})
	resp, body := h.post(chatBody)
	if resp.StatusCode != 400 || bCalls.Load() != 0 {
		t.Fatalf("status %d, b called %d times; a 400 must not be retried", resp.StatusCode, bCalls.Load())
	}
	if !strings.Contains(body, `"type":"upstream_error"`) || !strings.Contains(body, "a: upstream status 400: boom") {
		t.Errorf("an upstream 400 should pass through as upstream_error: %s", body)
	}
}

// A request the adapter refuses to translate never reaches the upstream and is
// the client's mistake, not the provider's: 400 invalid_request_error with the
// adapter's message alone.
func TestAdapterRejectionIsInvalidRequest(t *testing.T) {
	var calls atomic.Int64
	h := newHarness(t, `
providers: {c: {type: anthropic, base_url: "{{upstream:c}}"}}
routes: {m: {targets: [c/claude]}}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`, map[string]http.Handler{"c": counting(&calls, failing(500))})

	for _, stream := range []string{"false", "true"} {
		resp, body := h.post(`{"model":"m","stream":` + stream + `,"tool_choice":"required","messages":[{"role":"user","content":"hi"}]}`)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("stream=%s: status %d %s", stream, resp.StatusCode, body)
		}
		var e openai.ErrorBody
		if err := json.Unmarshal([]byte(body), &e); err != nil {
			t.Fatal(err)
		}
		if want := (openai.ErrorDetail{Type: "invalid_request_error", Message: "tool_choice is only allowed when tools are specified"}); e.Error != want {
			t.Errorf("stream=%s: error = %+v, want %+v", stream, e.Error, want)
		}
	}
	if calls.Load() != 0 {
		t.Errorf("upstream called %d times for a request the adapter rejected", calls.Load())
	}
}

func TestStreamFailsOverBeforeFirstToken(t *testing.T) {
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush() // headers arrive, tokens never do
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	h := newHarness(t, twoTargets, map[string]http.Handler{"a": slow, "b": okUpstream("from-b")})

	start := time.Now()
	resp, body := h.post(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 || !strings.Contains(body, "from-b") || !strings.HasSuffix(body, "data: [DONE]\n\n") {
		t.Fatalf("%d %q", resp.StatusCode, body)
	}
	if strings.Contains(body, `"usage"`) {
		t.Error("usage chunk sent to a client that did not ask for it")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("failover took %v; the first-token timeout is 100ms", took)
	}
}

func TestMidStreamFailureIsReportedInBand(t *testing.T) {
	var bCalls atomic.Int64
	dropping := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"partial"}}]}`+"\n\n")
		// connection ends without [DONE]
	})
	h := newHarness(t, twoTargets, map[string]http.Handler{"a": dropping, "b": counting(&bCalls, okUpstream("from-b"))})

	resp, body := h.post(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 || !strings.Contains(body, "partial") {
		t.Fatalf("%d %q", resp.StatusCode, body)
	}
	if bCalls.Load() != 0 {
		t.Error("must not fail over after output has been sent")
	}
	if !strings.Contains(body, "stream_interrupted") || strings.Contains(body, "data: [DONE]") {
		t.Errorf("want an in-band error event and no [DONE], got %q", body)
	}
}

func TestCircuitOpensAndSkipsTarget(t *testing.T) {
	var aCalls atomic.Int64
	h := newHarness(t, twoTargets, map[string]http.Handler{
		"a": counting(&aCalls, failing(503)),
		"b": okUpstream("from-b"),
	})
	for i := 0; i < 5; i++ {
		if resp, body := h.post(chatBody); resp.StatusCode != 200 {
			t.Fatalf("request %d: %d %s", i, resp.StatusCode, body)
		}
	}
	// min_requests 2 at 100% failure: the breaker opens after 2 calls and a is skipped after that.
	if aCalls.Load() != 2 {
		t.Errorf("a called %d times, want 2", aCalls.Load())
	}
}

func TestAllTargetsFail(t *testing.T) {
	h := newHarness(t, twoTargets, map[string]http.Handler{"a": failing(503), "b": failing(502)})
	resp, body := h.post(chatBody)
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, "all_providers_failed") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Gateway-Attempts") != "3" {
		t.Errorf("attempts = %q, want 3 (a, b, a)", resp.Header.Get("X-Gateway-Attempts"))
	}
}

// A retry budget that is nearly empty and a breaker that never trips, so only
// the budget decides whether a failed attempt may go on.
const scarceRetries = `
retry: {backoff_base: 1ms, backoff_max: 2ms, budget_ratio: 0.001, budget_burst: 1}
circuit_breaker: {min_requests: 1000000, consecutive_failures: 1000000}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`

// failingEvery fails the requests whose sequence number n has n%10 below
// tenths (3 fails 30% of requests) and passes the rest to h.
func failingEvery(tenths int64, h http.Handler) http.Handler {
	var n atomic.Int64
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (n.Add(1)-1)%10 < tenths {
			failing(503).ServeHTTP(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func TestFailoverToHealthyTargetIsNotChargedToRetryBudget(t *testing.T) {
	h := newHarness(t, `
providers:
  a: {type: openai, base_url: "{{upstream:a}}"}
  b: {type: openai, base_url: "{{upstream:b}}"}
routes: {m: {targets: [a/x, b/y]}}
`+scarceRetries, map[string]http.Handler{
		"a": failingEvery(3, okUpstream("from-a")),
		"b": okUpstream("from-b"),
	})
	servedByB := 0
	for i := range 100 {
		resp, body := h.post(chatBody)
		if resp.StatusCode != 200 {
			t.Fatalf("request %d: %d %s", i, resp.StatusCode, body)
		}
		if resp.Header.Get("X-Gateway-Model") == "b/y" {
			servedByB++
		}
	}
	if servedByB != 30 {
		t.Errorf("b served %d requests, want the 30 that a failed", servedByB)
	}
}

func TestRetryBudgetCapsSameTargetRetries(t *testing.T) {
	var calls atomic.Int64
	h := newHarness(t, `
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
`+scarceRetries, map[string]http.Handler{"a": counting(&calls, failing(503))})
	for range 10 {
		if resp, body := h.post(chatBody); resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("%d %s", resp.StatusCode, body)
		}
	}
	// 10 first attempts plus the one retry the burst allows.
	if calls.Load() != 11 {
		t.Errorf("upstream called %d times, want 11", calls.Load())
	}
}

// Only the first move to a different target is free: the third attempt is
// charged, so once the burst is spent requests stop after two attempts.
func TestRetryBudgetChargesAttemptsBeyondTheSecond(t *testing.T) {
	h := newHarness(t, `
providers:
  a: {type: openai, base_url: "{{upstream:a}}"}
  b: {type: openai, base_url: "{{upstream:b}}"}
routes: {m: {targets: [a/x, b/y]}}
`+scarceRetries, map[string]http.Handler{"a": failing(503), "b": failing(502)})
	for i, want := range []string{"3", "2", "2"} {
		resp, body := h.post(chatBody)
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("request %d: %d %s", i, resp.StatusCode, body)
		}
		if got := resp.Header.Get("X-Gateway-Attempts"); got != want {
			t.Errorf("request %d: attempts = %s, want %s", i, got, want)
		}
	}
}
