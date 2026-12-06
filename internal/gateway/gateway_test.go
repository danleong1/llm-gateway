package gateway

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/danleong1/llm-gateway/internal/auth"
	"github.com/danleong1/llm-gateway/internal/config"
	"github.com/danleong1/llm-gateway/internal/openai"
	"github.com/danleong1/llm-gateway/internal/store"
	"github.com/danleong1/llm-gateway/internal/store/storetest"
	"github.com/redis/go-redis/v9"
)

const (
	testKey        = "gw-test-key"
	testAdminToken = "test-admin-token"
)

// harness is a gateway wired to fake upstreams and an in-memory Redis, and
// optionally to a real Postgres store.
type harness struct {
	t   *testing.T
	gw  *Gateway
	srv *httptest.Server
	mr  *miniredis.Miniredis
	st  *store.Store // nil unless built by newStoreHarness
}

// newHarness builds a gateway from YAML. "{{upstream:NAME}}" placeholders are
// replaced with the URL of the matching fake upstream, and the test team's key
// hash is filled in.
func newHarness(t *testing.T, yaml string, upstreams map[string]http.Handler) *harness {
	t.Helper()
	return buildHarness(t, yaml, upstreams, nil)
}

// newStoreHarness is newHarness with store: postgres: the YAML teams are
// seeded into a fresh database and keys are looked up there.
func newStoreHarness(t *testing.T, yaml string, upstreams map[string]http.Handler) *harness {
	t.Helper()
	return buildHarness(t, yaml, upstreams, storetest.New(t))
}

func buildHarness(t *testing.T, yaml string, upstreams map[string]http.Handler, st *store.Store) *harness {
	t.Helper()
	for name, h := range upstreams {
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		yaml = strings.ReplaceAll(yaml, "{{upstream:"+name+"}}", s.URL)
	}
	yaml = strings.ReplaceAll(yaml, "{{hash}}", auth.HashKey(testKey))
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	opts := Options{Redis: rdb, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if st != nil {
		if err := st.Seed(context.Background(), cfg.Teams); err != nil {
			t.Fatal(err)
		}
		opts.Store = st
		opts.AdminToken = testAdminToken
	}
	gw, err := New(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw.Handler())
	t.Cleanup(srv.Close)
	return &harness{t: t, gw: gw, srv: srv, mr: mr, st: st}
}

func (h *harness) post(body string) (*http.Response, string) {
	h.t.Helper()
	return h.postAs(testKey, body)
}

func (h *harness) postAs(key, body string) (*http.Response, string) {
	h.t.Helper()
	req, _ := http.NewRequest("POST", h.srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// metrics returns the /metrics exposition text.
func (h *harness) metrics() string {
	h.t.Helper()
	resp, err := http.Get(h.srv.URL + "/metrics")
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// okUpstream is an OpenAI-compatible upstream that always succeeds.
func okUpstream(text string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"`+text+`"}}]}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"`+text+`"}}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)
	})
}

const chatBody = `{"model":"m","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`

func TestRequiresAPIKey(t *testing.T) {
	h := newHarness(t, `
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`, map[string]http.Handler{"a": okUpstream("hi")})

	resp, err := http.Post(h.srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(chatBody))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	if resp, body := h.post(chatBody); resp.StatusCode != 200 || !strings.Contains(body, `"hi"`) {
		t.Fatalf("authorized request: %d %s", resp.StatusCode, body)
	}
}

func TestRateLimitedPerKey(t *testing.T) {
	h := newHarness(t, `
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}", rpm: 2}]}]
`, map[string]http.Handler{"a": okUpstream("hi")})

	for i := 0; i < 2; i++ {
		if resp, body := h.post(chatBody); resp.StatusCode != 200 {
			t.Fatalf("request %d: %d %s", i, resp.StatusCode, body)
		}
	}
	resp, body := h.post(chatBody)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("3rd request: status %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if !strings.Contains(body, "rate_limit_exceeded") {
		t.Errorf("body = %s", body)
	}
}

func TestRateLimitHeadersReportTightestBucket(t *testing.T) {
	h := newHarness(t, `
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
teams: [{id: t, rpm: 10, tpm: 1000, keys: [{id: k, hash: "{{hash}}", rpm: 3, tpm: 2000}]}]
`, map[string]http.Handler{"a": okUpstream("hi")})
	req, err := openai.ParseRequest([]byte(chatBody))
	if err != nil {
		t.Fatal(err)
	}
	estTokens := req.EstimatePromptTokens() + 10

	resp, body := h.post(chatBody)
	if resp.StatusCode != 200 {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	// The key's RPM (3) is tighter than the team's (10); the team's TPM (1000)
	// is tighter than the key's (2000). Remaining is read before settlement.
	if got := resp.Header.Get("X-Ratelimit-Remaining-Requests"); got != "2" {
		t.Errorf("remaining requests = %q, want 2", got)
	}
	if got, want := resp.Header.Get("X-Ratelimit-Remaining-Tokens"), strconv.Itoa(1000-estTokens); got != want {
		t.Errorf("remaining tokens = %q, want %s", got, want)
	}

	h.post(chatBody)
	h.post(chatBody)
	resp, _ = h.post(chatBody)
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("4th request: status %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	for _, name := range []string{"X-Ratelimit-Remaining-Requests", "X-Ratelimit-Remaining-Tokens"} {
		if got := resp.Header.Get(name); got != "0" {
			t.Errorf("429 %s = %q, want 0", name, got)
		}
	}
}

func TestRateLimitHeadersOmitUnlimitedDimension(t *testing.T) {
	for _, tc := range []struct {
		name, limits, present, absent string
	}{
		{"requests only", "rpm: 5", "X-Ratelimit-Remaining-Requests", "X-Ratelimit-Remaining-Tokens"},
		{"tokens only", "tpm: 500", "X-Ratelimit-Remaining-Tokens", "X-Ratelimit-Remaining-Requests"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, `
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
teams: [{id: t, `+tc.limits+`, keys: [{id: k, hash: "{{hash}}"}]}]
`, map[string]http.Handler{"a": okUpstream("hi")})
			resp, body := h.post(chatBody)
			if resp.StatusCode != 200 {
				t.Fatalf("%d %s", resp.StatusCode, body)
			}
			if resp.Header.Get(tc.present) == "" {
				t.Errorf("%s missing", tc.present)
			}
			if _, ok := resp.Header[tc.absent]; ok {
				t.Errorf("%s = %q for an unlimited dimension", tc.absent, resp.Header.Get(tc.absent))
			}
		})
	}
}

// A request larger than a bucket's capacity can never fit: it is refused with
// remaining 0 but no Retry-After, because waiting would not help.
func TestRequestAboveTokenCapacityHasNoRetryAfter(t *testing.T) {
	h := newHarness(t, `
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
teams: [{id: t, tpm: 100, keys: [{id: k, hash: "{{hash}}"}]}]
`, map[string]http.Handler{"a": okUpstream("hi")})
	resp, body := h.post(`{"model":"m","max_tokens":500,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(body, "rate_limit_exceeded") {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Ratelimit-Remaining-Tokens"); got != "0" {
		t.Errorf("remaining tokens = %q, want 0", got)
	}
	if got := resp.Header.Get("Retry-After"); got != "" {
		t.Errorf("Retry-After = %q, want none", got)
	}
}

func TestTPMReconciledWithActualUsage(t *testing.T) {
	h := newHarness(t, `
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
teams: [{id: t, tpm: 100, keys: [{id: k, hash: "{{hash}}"}]}]
`, map[string]http.Handler{"a": okUpstream("hi")})

	// Each request reserves ~18 tokens (prompt estimate + max_tokens 10) but the
	// upstream reports 7, so the difference is refunded and 10 requests fit in 100.
	for i := 0; i < 10; i++ {
		if resp, body := h.post(chatBody); resp.StatusCode != 200 {
			t.Fatalf("request %d refused: %s", i, body)
		}
	}
}

func TestBudgetHoldsAndSettles(t *testing.T) {
	// $1000 per 1M tokens = 1000 micro-dollars per token. Each request holds
	// ~17 tokens (17,000 µ$) and settles at the 7 tokens actually used (7,000 µ$).
	h := newHarness(t, `
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
pricing: {a/x: {input: 1000, output: 1000}}
teams: [{id: t, monthly_budget_usd: 0.05, soft_limit_pct: 50, keys: [{id: k, hash: "{{hash}}"}]}]
`, map[string]http.Handler{"a": okUpstream("hi")})

	for i := 0; i < 5; i++ {
		resp, body := h.post(chatBody)
		if resp.StatusCode != 200 {
			t.Fatalf("request %d: %d %s", i, resp.StatusCode, body)
		}
		warned := resp.Header.Get("X-Gateway-Budget-Warning") != ""
		if i == 0 && warned {
			t.Error("first request should not warn")
		}
		if i == 4 && !warned {
			t.Error("request past the soft limit should warn")
		}
	}
	// spent 35,000 + hold 17,000 > 50,000
	resp, body := h.post(chatBody)
	if resp.StatusCode != http.StatusPaymentRequired || !strings.Contains(body, "budget_exceeded") {
		t.Fatalf("6th request: %d %s", resp.StatusCode, body)
	}
}

// Prometheus rate() cannot see the increment that creates a series, so the
// first failovers of an outage would vanish from the dashboard.
func TestCountersExistBeforeFirstIncrement(t *testing.T) {
	h := newHarness(t, `
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`, map[string]http.Handler{"a": okUpstream("hi")})

	metrics := h.metrics()
	for _, want := range []string{
		`gateway_failovers_total{from="a/x"} 0`,
		`gateway_hedges_total{target="a/x"} 0`,
		`gateway_upstream_attempts_total{outcome="retryable_error",target="a/x"} 0`,
		`gateway_upstream_attempts_total{outcome="success",target="a/x"} 0`,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics missing %s before any request", want)
		}
	}
}

func TestMetricsExposed(t *testing.T) {
	h := newHarness(t, `
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
pricing: {a/x: {input: 1000, output: 1000}}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`, map[string]http.Handler{"a": okUpstream("hi")})
	h.post(chatBody)

	metrics := h.metrics()
	for _, want := range []string{
		`gateway_requests_total{model="m",status="200",team="t"} 1`,
		`gateway_tokens_total{direction="output",target="a/x",team="t"} 2`,
		`gateway_upstream_attempts_total{outcome="success",target="a/x"} 1`,
		`gateway_circuit_state{target="a/x"} 0`,
		`gateway_cost_usd_total{target="a/x",team="t"} 0.007`,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics missing %s", want)
		}
	}
}
