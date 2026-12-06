package gateway

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/danleong1/llm-gateway/internal/auth"
	"github.com/danleong1/llm-gateway/internal/store"
	"github.com/danleong1/llm-gateway/internal/store/storetest"
)

func TestMain(m *testing.M) { storetest.Main(m) }

const storeConfig = `
store: postgres
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
pricing: {a/x: {input: 1000, output: 1000}}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`

// addTeamKey creates a team and one key for it directly in the store, as the
// admin API would, and returns the plaintext key.
func (h *harness) addTeamKey(team store.Team) string {
	h.t.Helper()
	ctx := context.Background()
	if _, err := h.st.CreateTeam(ctx, team); err != nil {
		h.t.Fatal(err)
	}
	key, hash, err := auth.GenerateKey()
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.st.CreateKey(ctx, store.Key{ID: team.ID + "-key", TeamID: team.ID, Hash: hash}); err != nil {
		h.t.Fatal(err)
	}
	return key
}

func TestKeysAndLimitsComeFromStore(t *testing.T) {
	h := newStoreHarness(t, storeConfig, map[string]http.Handler{"a": okUpstream("hi")})

	if resp, body := h.post(chatBody); resp.StatusCode != 200 {
		t.Fatalf("seeded key: %d %s", resp.StatusCode, body)
	}
	key := h.addTeamKey(store.Team{ID: "db", RPM: 1})
	if resp, body := h.postAs(key, chatBody); resp.StatusCode != 200 {
		t.Fatalf("key created in the store: %d %s", resp.StatusCode, body)
	}
	if resp, _ := h.postAs(key, chatBody); resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("second request against the store team's RPM of 1: status %d, want 429", resp.StatusCode)
	}
	if resp, _ := h.postAs("gw-not-a-key", chatBody); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unknown key: status %d, want 401", resp.StatusCode)
	}

	budgetKey := h.addTeamKey(store.Team{ID: "broke", MonthlyBudgetMicros: 1})
	if resp, body := h.postAs(budgetKey, chatBody); resp.StatusCode != http.StatusPaymentRequired || !strings.Contains(body, "budget_exceeded") {
		t.Errorf("budget from the store: %d %s, want 402", resp.StatusCode, body)
	}
}

// A store outage is not a bad key: uncached keys get 503, not 401, and the
// gateway reports itself unready.
func TestStoreDownIsServiceUnavailable(t *testing.T) {
	h := newStoreHarness(t, storeConfig, map[string]http.Handler{"a": okUpstream("hi")})
	h.st.Close()

	resp, body := h.post(chatBody)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "service_unavailable") {
		t.Fatalf("store down: %d %s, want 503 service_unavailable", resp.StatusCode, body)
	}
	if want := `gateway_store_errors_total{op="auth"} 1`; !strings.Contains(h.metrics(), want) {
		t.Errorf("metrics missing %s", want)
	}
	ready, err := http.Get(h.srv.URL + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(ready.Body)
	ready.Body.Close()
	if ready.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(b), "postgres unreachable") {
		t.Errorf("/readyz = %d %q with the store down, want 503 postgres unreachable", ready.StatusCode, b)
	}
}

// Holds of teams that exist only in Postgres are swept too.
func TestSweeperCoversStoreTeams(t *testing.T) {
	h := newStoreHarness(t, storeConfig, map[string]http.Handler{"a": okUpstream("hi")})
	h.addTeamKey(store.Team{ID: "db"})
	ctx := context.Background()
	if _, _, err := h.gw.budgets.Reserve(ctx, "db", "crashed-request", 0, 400_000); err != nil {
		t.Fatal(err)
	}
	h.mr.SetTime(time.Now().Add(h.gw.cfg.Budget.HoldTTL + time.Second))
	h.gw.sweepHolds(ctx)
	month := "budget:{db}:" + time.Now().UTC().Format("2006-01")
	if got := h.mr.HGet(month, "reserved"); got != "0" {
		t.Errorf("reserved = %s after the sweep, want 0", got)
	}
}

// A failed partition run is counted and logged, never fatal; without a store
// the job returns at once.
func TestPartitionJobCountsStoreErrors(t *testing.T) {
	upstreams := map[string]http.Handler{"a": okUpstream("hi")}
	newHarness(t, strings.Replace(storeConfig, "store: postgres\n", "", 1), upstreams).gw.MaintainPartitions(context.Background())

	h := newStoreHarness(t, storeConfig, upstreams)
	h.gw.ensurePartitions(context.Background())
	h.st.Close()
	h.gw.ensurePartitions(context.Background())
	if want := `gateway_store_errors_total{op="partitions"} 1`; !strings.Contains(h.metrics(), want) {
		t.Errorf("metrics missing %s", want)
	}
}
