package gateway

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// redisConfig limits requests and budget, so admission needs Redis for both.
const redisConfig = `
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
pricing: {a/x: {input: 1000, output: 1000}}
redis: {failure_mode: %s}
teams: [{id: t, rpm: 100, monthly_budget_usd: 10, keys: [{id: k, hash: "{{hash}}"}]}]
`

func redisHarness(t *testing.T, mode string, upstream http.Handler) *harness {
	return newHarness(t, strings.Replace(redisConfig, "%s", mode, 1), map[string]http.Handler{"a": upstream})
}

func assertMetric(t *testing.T, h *harness, want string) {
	t.Helper()
	if !strings.Contains(h.metrics(), want) {
		t.Errorf("metrics missing %s", want)
	}
}

func TestRedisDownAtAdmissionFailOpenServesUnmetered(t *testing.T) {
	var calls atomic.Int64
	h := redisHarness(t, "fail_open", counting(&calls, okUpstream("served")))
	h.mr.Close()

	resp, body := h.post(chatBody)
	if resp.StatusCode != 200 || !strings.Contains(body, "served") || calls.Load() != 1 {
		t.Fatalf("%d %s (upstream calls %d), want the request served", resp.StatusCode, body, calls.Load())
	}
	if got := resp.Header.Get("X-Ratelimit-Remaining-Requests"); got != "" {
		t.Errorf("unmetered request reports remaining requests %q", got)
	}
	assertMetric(t, h, `gateway_redis_errors_total{op="ratelimit"} 1`)
	assertMetric(t, h, `gateway_redis_errors_total{op="budget"} 1`)
}

func TestRedisDownAtAdmissionFailClosedRejects(t *testing.T) {
	var calls atomic.Int64
	h := redisHarness(t, "fail_closed", counting(&calls, okUpstream("served")))
	h.mr.Close()

	resp, body := h.post(chatBody)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, `"service_unavailable"`) {
		t.Fatalf("%d %s, want 503 service_unavailable", resp.StatusCode, body)
	}
	if calls.Load() != 0 {
		t.Error("a request rejected at admission reached the upstream")
	}
	assertMetric(t, h, `gateway_redis_errors_total{op="ratelimit"} 1`)

	ready, err := http.Get(h.srv.URL + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	ready.Body.Close()
	if ready.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d with Redis down under fail_closed, want 503", ready.StatusCode)
	}
}

// Redis goes away while the request is upstream. Under either failure mode the
// response still succeeds: settlement errors are counted, never returned. The
// unsettled hold stays recorded and the sweeper releases it once Redis is
// back and the hold has expired.
func TestRedisDownAtSettlementStillServes(t *testing.T) {
	for _, mode := range []string{"fail_open", "fail_closed"} {
		t.Run(mode, func(t *testing.T) {
			var h *harness
			h = redisHarness(t, mode, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h.mr.Close()
				okUpstream("served").ServeHTTP(w, r)
			}))

			resp, body := h.post(chatBody)
			if resp.StatusCode != 200 || !strings.Contains(body, "served") {
				t.Fatalf("%d %s, want the response served", resp.StatusCode, body)
			}
			assertMetric(t, h, `gateway_redis_errors_total{op="budget"} 1`)

			if err := h.mr.Restart(); err != nil {
				t.Fatal(err)
			}
			month := "budget:{t}:" + time.Now().UTC().Format("2006-01")
			if got := h.mr.HGet(month, "reserved"); got == "0" || got == "" {
				t.Fatalf("reserved = %q; the failed settle should have left the hold", got)
			}
			h.mr.SetTime(time.Now().Add(h.gw.cfg.Budget.HoldTTL + time.Second))
			h.gw.sweepHolds(context.Background())
			if got := h.mr.HGet(month, "reserved"); got != "0" {
				t.Errorf("reserved = %s after the sweep, want 0", got)
			}
		})
	}
}
