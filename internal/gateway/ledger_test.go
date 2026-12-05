package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/danleong1/llm-gateway/internal/store"
	"github.com/danleong1/llm-gateway/internal/store/storetest"
)

const ledgerConfig = `
store: postgres
providers:
  a: {type: openai, base_url: "{{upstream:a}}"}
  b: {type: openai, base_url: "{{upstream:b}}"}
  c: {type: openai, base_url: "{{upstream:c}}"}
routes:
  ok: {targets: [a/x]}
  failover: {targets: [b/y, c/z]}
  down: {targets: [b/y]}
pricing:
  a/x: {input: 1000, output: 2000}
  c/z: {input: 500, output: 500}
retry: {max_attempts: 2, backoff_base: 1ms, backoff_max: 2ms}
circuit_breaker: {min_requests: 100}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`

func body(model string, stream bool) string {
	s := ""
	if stream {
		s = `"stream":true,`
	}
	return `{"model":"` + model + `",` + s + `"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`
}

// ledgerRows stops the ledger writer, which flushes everything queued, and
// returns the rows by request ID.
func (h *harness) ledgerRows() map[string]store.Usage {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.gw.WriteLedger(ctx)
	rows := map[string]store.Usage{}
	for _, u := range storetest.UsageRows(h.t, h.st) {
		rows[u.RequestID] = u
	}
	return rows
}

func TestLedgerRecordsEveryOutcome(t *testing.T) {
	h := newStoreHarness(t, ledgerConfig, map[string]http.Handler{
		"a": okUpstream("hi"), "b": failing(503), "c": okUpstream("from-c"),
	})
	limitedKey := h.addTeamKey(store.Team{ID: "limited", RPM: 1})
	brokeKey := h.addTeamKey(store.Team{ID: "broke", MonthlyBudgetMicros: 1})

	type want struct {
		team, model, provider, upstreamModel string
		status, attempts, in, out            int
		cost                                 int64
		ttft                                 bool
	}
	pricing := h.gw.cfg.Pricing
	cases := []struct {
		name, key, body string
		want            want
	}{
		{"success", testKey, body("ok", false), want{"t", "ok", "a", "x", 200, 1, 5, 2, pricing.Micros("a/x", 5, 2), false}},
		{"stream", testKey, body("ok", true), want{"t", "ok", "a", "x", 200, 1, 5, 2, pricing.Micros("a/x", 5, 2), true}},
		{"failover", testKey, body("failover", false), want{"t", "failover", "c", "z", 200, 2, 5, 2, pricing.Micros("c/z", 5, 2), false}},
		{"all failed", testKey, body("down", false), want{"t", "down", "", "", 502, 2, 0, 0, 0, false}},
		{"rate limit admitted", limitedKey, body("ok", false), want{"limited", "ok", "a", "x", 200, 1, 5, 2, pricing.Micros("a/x", 5, 2), false}},
		{"rate limited", limitedKey, body("ok", false), want{"limited", "ok", "", "", 429, 0, 0, 0, 0, false}},
		{"over budget", brokeKey, body("ok", false), want{"broke", "ok", "", "", 402, 0, 0, 0, 0, false}},
		{"unknown model", testKey, body("nope", false), want{"t", "unknown", "", "", 404, 0, 0, 0, 0, false}},
	}
	ids := make([]string, len(cases))
	for i, tc := range cases {
		resp, b := h.postAs(tc.key, tc.body)
		if resp.StatusCode != tc.want.status {
			t.Fatalf("%s: status %d %s, want %d", tc.name, resp.StatusCode, b, tc.want.status)
		}
		ids[i] = resp.Header.Get("X-Gateway-Request-Id")
	}
	if resp, _ := h.postAs("gw-not-a-key", body("ok", false)); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad key: %d", resp.StatusCode)
	}

	rows := h.ledgerRows()
	if len(rows) != len(cases) {
		t.Errorf("%d ledger rows, want %d (one per authenticated request, none for the 401)", len(rows), len(cases))
	}
	for i, tc := range cases {
		u, ok := rows[ids[i]]
		if !ok {
			t.Errorf("%s: no ledger row for request %s", tc.name, ids[i])
			continue
		}
		got := want{u.TeamID, u.LogicalModel, u.Provider, u.Model, u.Status, u.Attempts, u.PromptTokens, u.CompletionTokens, u.CostMicros, u.TTFTMillis != nil}
		if got != tc.want {
			t.Errorf("%s: row %+v, want %+v", tc.name, got, tc.want)
		}
		if u.LatencyMillis < 0 || time.Since(u.CreatedAt) > time.Minute {
			t.Errorf("%s: latency %dms, created_at %s", tc.name, u.LatencyMillis, u.CreatedAt)
		}
	}
	if u := rows[ids[0]]; u.KeyID != "k" {
		t.Errorf("key_id = %q, want k", u.KeyID)
	}
	if want := `gateway_ledger_rows_written_total 8`; !strings.Contains(h.metrics(), want) {
		t.Errorf("metrics missing %s", want)
	}
}

// With the writer stalled (not running) and its queue full, requests are still
// served at once and the rows that do not fit are counted as dropped.
func TestFullLedgerQueueNeverDelaysResponses(t *testing.T) {
	h := newStoreHarness(t, storeConfig+"postgres: {ledger_queue: 1, ledger_batch: 1}\n", map[string]http.Handler{"a": okUpstream("hi")})
	start := time.Now()
	for i := range 3 {
		if resp, b := h.post(chatBody); resp.StatusCode != 200 {
			t.Fatalf("request %d: %d %s", i, resp.StatusCode, b)
		}
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("3 requests took %s with the ledger queue full", elapsed)
	}
	if want := `gateway_ledger_rows_dropped_total{reason="queue_full"} 2`; !strings.Contains(h.metrics(), want) {
		t.Errorf("metrics missing %s", want)
	}
	if rows := h.ledgerRows(); len(rows) != 1 {
		t.Errorf("%d rows written, want the 1 that fit the queue", len(rows))
	}
}
