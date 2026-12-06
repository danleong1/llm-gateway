package config

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDefaults(t *testing.T) {
	c, err := Parse([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":8080" || c.Redis.FailureMode != "fail_open" || c.Defaults.MaxTokens != 1024 {
		t.Errorf("listen %q, failure_mode %q, max_tokens %d", c.Listen, c.Redis.FailureMode, c.Defaults.MaxTokens)
	}
	if want := (Timeouts{Connect: 2 * time.Second, FirstToken: 30 * time.Second, Total: 120 * time.Second, ClientWrite: 30 * time.Second}); c.Timeouts != want {
		t.Errorf("timeouts = %+v, want %+v", c.Timeouts, want)
	}
	if want := (Retry{MaxAttempts: 3, BackoffBase: 100 * time.Millisecond, BackoffMax: 2 * time.Second, BudgetRatio: 0.2, BudgetBurst: 10}); c.Retry != want {
		t.Errorf("retry = %+v, want %+v", c.Retry, want)
	}
	if want := (CircuitBreaker{Window: 30 * time.Second, MinRequests: 10, FailureRate: 0.5, ConsecutiveFailures: 20, OpenDuration: 15 * time.Second, HalfOpenProbes: 2}); c.CircuitBreaker != want {
		t.Errorf("circuit_breaker = %+v, want %+v", c.CircuitBreaker, want)
	}
	// 3 attempts × 120s + 2 backoffs × 2s + a 30s client write, plus a minute.
	if want := (Budget{HoldTTL: 7*time.Minute + 34*time.Second, SweepInterval: 30 * time.Second}); c.Budget != want {
		t.Errorf("budget = %+v, want %+v", c.Budget, want)
	}
	if want := (Postgres{URLEnv: "DATABASE_URL", KeyCacheTTL: 30 * time.Second, LedgerQueue: 10_000, LedgerBatch: 500, LedgerFlushInterval: time.Second, ReconcileInterval: 5 * time.Minute}); c.Store != "config" || c.Postgres != want {
		t.Errorf("store = %q, postgres = %+v, want config and %+v", c.Store, c.Postgres, want)
	}
}

func TestHoldTTLDefaultFollowsRetriesAndTimeouts(t *testing.T) {
	c, err := Parse([]byte(`
retry: {max_attempts: 2, backoff_max: 5s}
timeouts: {total: 10s, client_write: 3s}
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxRequestDuration() != 28*time.Second {
		t.Errorf("MaxRequestDuration = %s, want 28s (2 × 10s + 5s + 3s)", c.MaxRequestDuration())
	}
	if c.Budget.HoldTTL != 88*time.Second {
		t.Errorf("hold_ttl = %s, want 1m28s", c.Budget.HoldTTL)
	}
}

func TestExplicitValuesAreKept(t *testing.T) {
	c, err := Parse([]byte(`
listen: ":9999"
redis: {failure_mode: fail_closed}
defaults: {max_tokens: 64}
budget: {hold_ttl: 1h, sweep_interval: 5s}
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":9999" || c.Redis.FailureMode != "fail_closed" || c.Defaults.MaxTokens != 64 ||
		c.Budget != (Budget{HoldTTL: time.Hour, SweepInterval: 5 * time.Second}) {
		t.Errorf("explicit values overwritten: %+v", c)
	}
}

func TestRouteStrategyDefaultsToPriority(t *testing.T) {
	c, err := Parse([]byte(`
providers: {a: {type: openai, base_url: "http://a"}}
routes:
  m: {targets: [a/x]}
  w: {targets: [a/x, a/y], strategy: weighted, weights: [3, 1]}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Routes["m"].Strategy; got != Priority {
		t.Errorf("default strategy = %q, want %q", got, Priority)
	}
	if got := c.Routes["w"]; got.Strategy != Weighted || !slices.Equal(got.Weights, []int{3, 1}) {
		t.Errorf("weighted route = %+v", got)
	}
}

func TestUnknownKeysAreRejected(t *testing.T) {
	_, err := Parse([]byte(`retry: {max_attempt: 3}`))
	if err == nil || !strings.Contains(err.Error(), "max_attempt") {
		t.Fatalf("err = %v, want the misspelt key named", err)
	}
}

func TestValidationErrors(t *testing.T) {
	const providers = "providers: {a: {type: openai, base_url: \"http://a\"}}\n"
	for _, tc := range []struct {
		name, yaml, want string
	}{
		{"unknown provider type", `providers: {a: {type: gemini, base_url: "http://a"}}`, `unknown type "gemini"`},
		{"missing base_url", `providers: {a: {type: openai}}`, "base_url is required"},
		{"empty provider model", `providers: {a: {type: openai, base_url: "http://a", models: [""]}}`, "empty model name"},
		{"bad failure mode", `redis: {failure_mode: maybe}`, "failure_mode"},
		{"team without id", `teams: [{rpm: 1}]`, "empty id"},
		{"duplicate team", `teams: [{id: t}, {id: t}]`, `duplicate team "t"`},
		{"soft limit above 100", `teams: [{id: t, soft_limit_pct: 101}]`, "soft_limit_pct"},
		{"route without targets", providers + `routes: {m: {targets: []}}`, `route "m": no targets`},
		{"target without model", providers + `routes: {m: {targets: [a]}}`, "must be provider/model"},
		{"target with unknown provider", providers + `routes: {m: {targets: [b/x]}}`, `unknown provider "b"`},
		{"pricing for unknown provider", providers + `pricing: {b/x: {input: 1}}`, "pricing:"},
		{"hold_ttl not above the longest request", `budget: {hold_ttl: 6m34s}`, "hold_ttl"},
		{"negative sweep interval", `budget: {sweep_interval: -1s}`, "sweep_interval"},
		{"unknown store", `store: mysql`, "store must be config or postgres"},
		{"key cache longer than the revocation bound", `postgres: {key_cache_ttl: 61s}`, "key_cache_ttl"},
		{"ledger batch above its queue", `postgres: {ledger_queue: 10, ledger_batch: 11}`, "ledger_queue >= ledger_batch"},
		{"negative ledger flush interval", `postgres: {ledger_flush_interval: -1s}`, "ledger_flush_interval"},
		{"negative reconcile interval", `postgres: {reconcile_interval: -1s}`, "reconcile_interval"},
		{"negative consecutive failures", `circuit_breaker: {consecutive_failures: -1}`, "consecutive_failures"},
		{"unknown strategy", providers + `routes: {m: {targets: [a/x], strategy: random}}`, `unknown strategy "random"`},
		{"weighted without weights", providers + `routes: {m: {targets: [a/x, a/y], strategy: weighted}}`, "one weight per target"},
		{"weights for another strategy", providers + `routes: {m: {targets: [a/x], weights: [1]}}`, "only used by strategy weighted"},
		{"shared breakers without redis", `circuit_breaker: {shared: true}`, "needs redis.addr"},
		{"negative hedge_after", providers + `routes: {m: {targets: [a/x], hedge_after: -1s}}`, "hedge_after"},
		{"zero weight", providers + `routes: {m: {targets: [a/x, a/y], strategy: weighted, weights: [1, 0]}}`, "positive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestExampleConfigsAreValid(t *testing.T) {
	for _, path := range []string{"../../config.example.yaml", "../../deploy/gateway.yaml"} {
		c, err := Load(path)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		for target := range c.Pricing {
			if !slices.Contains(c.Targets(), target) {
				t.Errorf("%s: %s is priced but not callable; add it to a route or its provider's models", path, target)
			}
		}
	}
}

func TestTargetsAreRouteTargetsPlusProviderModels(t *testing.T) {
	c, err := Parse([]byte(`
providers:
  a: {type: openai, base_url: "http://a", models: [direct, x]}
  b: {type: anthropic, base_url: "http://b"}
routes:
  m: {targets: [a/x, b/y]}
  n: {targets: [b/y]}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := c.Targets(), []string{"a/direct", "a/x", "b/y"}; !slices.Equal(got, want) {
		t.Errorf("Targets() = %v, want %v", got, want)
	}
}

// Budgets in cents must convert exactly: truncating the float product loses a
// micro-dollar on values like $2.01.
func TestBudgetMicrosIsExact(t *testing.T) {
	for _, tc := range []struct {
		usd  float64
		want int64
	}{{0, 0}, {0.05, 50_000}, {2.01, 2_010_000}, {4.35, 4_350_000}, {1000.07, 1_000_070_000}} {
		c, err := Parse(fmt.Appendf(nil, "teams: [{id: t, monthly_budget_usd: %v}]", tc.usd))
		if err != nil {
			t.Fatal(err)
		}
		if got := c.Teams[0].MonthlyBudgetMicros; got != tc.want {
			t.Errorf("MonthlyBudgetMicros for $%v = %d, want %d", tc.usd, got, tc.want)
		}
	}
}
