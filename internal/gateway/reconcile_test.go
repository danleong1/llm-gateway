package gateway

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/danleong1/llm-gateway/internal/openai"
	"github.com/danleong1/llm-gateway/internal/store"
)

// After Redis loses a team's month (a restart without persistence), the
// reconciler restores spent from the ledger, so the budget holds again; spend
// Redis has but the ledger has not written yet is never taken away.
func TestReconcileRestoresSpendAndNeverLowersIt(t *testing.T) {
	h := newStoreHarness(t, storeConfig+"postgres: {reconcile_interval: 1h}\n", map[string]http.Handler{"a": okUpstream("hi")})
	req, err := openai.ParseRequest([]byte(chatBody))
	if err != nil {
		t.Fatal(err)
	}
	// Each request costs 7000 micros (5 + 2 tokens at $1000/1M) and holds its
	// worst case, hold micros. The budget fits 14000 spent plus one hold, minus 1.
	hold := int64(req.EstimatePromptTokens()+10) * 1000
	key := h.addTeamKey(store.Team{ID: "capped", MonthlyBudgetMicros: 14_000 + hold - 1})
	month := "budget:{capped}:" + time.Now().UTC().Format("2006-01")
	spent := func() int64 {
		n, _ := strconv.ParseInt(h.mr.HGet(month, "spent"), 10, 64)
		return n
	}

	for i := range 2 {
		if resp, b := h.postAs(key, chatBody); resp.StatusCode != 200 {
			t.Fatalf("request %d: %d %s", i, resp.StatusCode, b)
		}
	}
	h.ledgerRows()
	if spent() != 14_000 {
		t.Fatalf("spent = %d before the loss, want 14000", spent())
	}

	h.mr.FlushAll()
	if resp, _ := h.postAs(key, chatBody); resp.StatusCode != 200 {
		t.Fatal("first request after the loss should pass: Redis forgot the spend")
	}
	// That request's cost is in Redis but not yet in the ledger (writer stopped).
	h.gw.reconcileBudgets(context.Background())
	if spent() != 14_000 {
		t.Errorf("spent = %d after reconcile, want the ledger's 14000 (it had 7000 of its own)", spent())
	}
	metrics := h.metrics()
	for _, want := range []string{
		`gateway_budget_spend_restored_total{team="capped"} 1`,
		`gateway_budget_ledger_drift_usd{team="capped"} -0.007`,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics missing %s", want)
		}
	}
	if resp, b := h.postAs(key, chatBody); resp.StatusCode != http.StatusPaymentRequired {
		t.Errorf("with spend restored, 14000 plus a hold exceeds the budget: %d %s, want 402", resp.StatusCode, b)
	}

	// The ledger catches up: now Redis is behind by the unflushed request, and
	// the next pass raises it to the full 21000. It never goes back down.
	h.ledgerRows()
	h.gw.reconcileBudgets(context.Background())
	if spent() != 21_000 {
		t.Errorf("spent = %d once the ledger caught up, want 21000", spent())
	}
	h.mr.HSet(month, "spent", "30000")
	h.gw.reconcileBudgets(context.Background())
	if spent() != 30_000 {
		t.Errorf("spent = %d; reconcile lowered Redis spend to the ledger", spent())
	}
	if want := `gateway_budget_ledger_drift_usd{team="capped"} 0.009`; !strings.Contains(h.metrics(), want) {
		t.Errorf("metrics missing %s", want)
	}
}
