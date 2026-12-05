package gateway

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danleong1/llm-gateway/internal/config"
	"github.com/danleong1/llm-gateway/internal/providers"
	"github.com/danleong1/llm-gateway/internal/router"
)

const hedged = `
providers:
  a: {type: openai, base_url: "{{upstream:a}}"}
  b: {type: openai, base_url: "{{upstream:b}}"}
routes: {m: {targets: [a/x, b/y], hedge_after: 20ms}}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`

// stalling sends nothing (a stream sends only its headers) until the request is
// cancelled, then counts the cancellation.
func stalling(cancelled *atomic.Int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
		}
		select {
		case <-r.Context().Done():
			cancelled.Add(1)
		case <-time.After(5 * time.Second):
		}
	})
}

// waitFor polls the gateway's metrics until they contain want.
func (h *harness) waitFor(want string) {
	h.t.Helper()
	for range 200 {
		if strings.Contains(h.metrics(), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("metrics never showed %s", want)
}

func TestHedgeWinsWhenPrimaryIsSlow(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"non-streaming", chatBody},
		{"streaming", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cancelled atomic.Int64
			h := newHarness(t, hedged, map[string]http.Handler{"a": stalling(&cancelled), "b": okUpstream("from-b")})
			start := time.Now()
			resp, body := h.post(tc.body)
			if resp.StatusCode != 200 || !strings.Contains(body, "from-b") {
				t.Fatalf("%d %q", resp.StatusCode, body)
			}
			if took := time.Since(start); took > time.Second {
				t.Errorf("took %v; the hedge starts after 20ms and b answers at once", took)
			}
			if got := resp.Header.Get("X-Gateway-Attempts"); got != "2" {
				t.Errorf("attempts = %s, want 2 (a, and the hedge to b)", got)
			}
			// The loser is cancelled upstream and is not a failure of a.
			h.waitFor(`gateway_upstream_attempts_total{outcome="lost_race",target="a/x"} 1`)
			if cancelled.Load() != 1 {
				t.Errorf("a saw %d cancellations, want 1", cancelled.Load())
			}
			m := h.metrics()
			for _, want := range []string{
				`gateway_hedges_total{target="b/y"} 1`,
				`gateway_circuit_state{target="a/x"} 0`,
				`gateway_tokens_total{direction="output",target="b/y",team="t"} 2`,
			} {
				if !strings.Contains(m, want) {
					t.Errorf("metrics missing %s", want)
				}
			}
			if strings.Contains(m, `gateway_tokens_total{direction="input",target="a/x"`) {
				t.Error("the loser must not be billed")
			}
		})
	}
}

func TestNoHedgeWhenPrimaryIsFast(t *testing.T) {
	var bCalls atomic.Int64
	h := newHarness(t, strings.Replace(hedged, "20ms", "500ms", 1), map[string]http.Handler{
		"a": okUpstream("from-a"),
		"b": counting(&bCalls, okUpstream("from-b")),
	})
	for range 5 {
		if got := servedBy(t, h, chatBody); got != "a/x" {
			t.Fatalf("served by %s, want a/x", got)
		}
	}
	if bCalls.Load() != 0 || !strings.Contains(h.metrics(), `gateway_hedges_total{target="b/y"} 0`) {
		t.Errorf("b called %d times; no hedge should start when a answers before hedge_after", bCalls.Load())
	}
}

// A half-open target that loses hedges is recorded exactly once per attempt,
// as a success: two lost races use and then close both probe slots.
func TestHedgeLoserIsRecordedOnceAsSuccess(t *testing.T) {
	var aSlow atomic.Bool
	var cancelled atomic.Int64
	a := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if aSlow.Load() {
			stalling(&cancelled).ServeHTTP(w, r)
			return
		}
		failing(503).ServeHTTP(w, r)
	})
	h := newHarness(t, hedged+`circuit_breaker: {min_requests: 1, open_duration: 50ms, half_open_probes: 2}`,
		map[string]http.Handler{"a": a, "b": okUpstream("from-b")})

	if got := servedBy(t, h, chatBody); got != "b/y" {
		t.Fatalf("served by %s, want b/y", got)
	}
	h.waitFor(`gateway_circuit_state{target="a/x"} 1`)
	aSlow.Store(true)
	time.Sleep(60 * time.Millisecond)

	for probe, wantState := range []string{"2", "0"} {
		if got := servedBy(t, h, chatBody); got != "b/y" {
			t.Fatalf("probe %d served by %s, want the hedge b/y", probe+1, got)
		}
		h.waitFor(`gateway_upstream_attempts_total{outcome="lost_race",target="a/x"} ` + []string{"1", "2"}[probe])
		if want := `gateway_circuit_state{target="a/x"} ` + wantState; !strings.Contains(h.metrics(), want) {
			t.Errorf("after lost race %d: want %s", probe+1, want)
		}
	}
}

type fakeStream struct{ closed atomic.Bool }

func (s *fakeStream) Next() (*providers.Chunk, error) { return nil, io.EOF }
func (s *fakeStream) Close() error                    { s.closed.Store(true); return nil }

// A losing stream can open just as the winner is chosen: abandon still closes
// it and records its target, so a half-open probe slot is not leaked.
func TestAbandonClosesAndRecordsAStreamThatOpenedLate(t *testing.T) {
	b := router.NewBreaker(config.CircuitBreaker{MinRequests: 1, FailureRate: 0.5, ConsecutiveFailures: 1, HalfOpenProbes: 1}, nil, nil)
	b.Allow()
	b.Record(false)
	if !b.Allow() || b.State() != router.HalfOpen {
		t.Fatal("setup: want a half-open breaker with its one probe let through")
	}
	st := &fakeStream{}
	var released atomic.Bool
	results := make(chan attemptResult, 1)
	_, cancel := context.WithCancelCause(context.Background())
	abandon(map[int]context.CancelCauseFunc{2: cancel}, results)
	results <- attemptResult{target: &target{name: "a/x", breaker: b}, attempt: 2, reply: &reply{
		stream: st, release: func() { _ = st.Close(); released.Store(true) },
	}}
	for i := 0; b.State() != router.Closed; i++ {
		if i == 200 {
			t.Fatal("the late stream's probe was never recorded")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !released.Load() || !st.closed.Load() {
		t.Error("the late stream was not closed")
	}
}
