package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A replica that died after Reserve never settles; the sweeper on another
// replica releases its hold once the hold TTL has passed.
func TestSweeperReleasesOrphanedHold(t *testing.T) {
	h := newHarness(t, `
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
budget: {sweep_interval: 10ms}
teams: [{id: t, monthly_budget_usd: 1, keys: [{id: k, hash: "{{hash}}"}]}]
`, map[string]http.Handler{"a": okUpstream("hi")})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, _, err := h.gw.budgets.Reserve(ctx, "t", "crashed-request", 1_000_000, 400_000); err != nil {
		t.Fatal(err)
	}
	month := "budget:{t}:" + time.Now().UTC().Format("2006-01")

	done := make(chan struct{})
	go func() {
		defer close(done)
		h.gw.SweepHolds(ctx)
	}()
	time.Sleep(50 * time.Millisecond)
	if got := h.mr.HGet(month, "reserved"); got != "400000" {
		t.Fatalf("reserved = %s before the hold expired, want 400000", got)
	}

	h.mr.SetTime(time.Now().Add(h.gw.cfg.Budget.HoldTTL + time.Second))
	deadline := time.Now().Add(2 * time.Second)
	for h.mr.HGet(month, "reserved") != "0" {
		if time.Now().After(deadline) {
			t.Fatalf("hold not swept: reserved = %s", h.mr.HGet(month, "reserved"))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if want := `gateway_budget_holds_swept_total{team="t"} 1`; !strings.Contains(h.metrics(), want) {
		t.Errorf("metrics missing %s", want)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SweepHolds did not stop when its context was cancelled")
	}
}
