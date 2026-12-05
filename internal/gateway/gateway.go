// Package gateway is the HTTP front door: it authenticates callers, enforces
// rate limits and budgets, and forwards requests along a target chain with
// failover.
package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/danleong1/llm-gateway/internal/auth"
	"github.com/danleong1/llm-gateway/internal/budget"
	"github.com/danleong1/llm-gateway/internal/config"
	"github.com/danleong1/llm-gateway/internal/providers"
	"github.com/danleong1/llm-gateway/internal/providers/anthropic"
	"github.com/danleong1/llm-gateway/internal/providers/openaicompat"
	"github.com/danleong1/llm-gateway/internal/ratelimit"
	"github.com/danleong1/llm-gateway/internal/router"
	"github.com/danleong1/llm-gateway/internal/telemetry"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

const maxBodyBytes = 10 << 20

type Gateway struct {
	cfg       *config.Config
	auth      *auth.Authenticator
	providers map[string]providers.Provider
	rdb       *redis.Client
	limiter   *ratelimit.Limiter // nil when Redis is not configured
	budgets   *budget.Monthly    // nil when Redis is not configured
	retries   *router.RetryBudget
	m         *telemetry.Metrics
	tracer    trace.Tracer
	log       *slog.Logger

	mu       sync.Mutex
	breakers map[string]*router.Breaker // per "provider/model" target
}

// Options carries the gateway's external dependencies.
type Options struct {
	Redis   *redis.Client      // optional; without it there are no rate limits or budgets
	Metrics *telemetry.Metrics // optional; a fresh registry is created if nil
	Logger  *slog.Logger
}

func New(cfg *config.Config, opts Options) (*Gateway, error) {
	authn, err := auth.New(cfg.Teams)
	if err != nil {
		return nil, err
	}
	client := newHTTPClient(cfg.Timeouts.Connect)
	ps := make(map[string]providers.Provider, len(cfg.Providers))
	for name, pc := range cfg.Providers {
		switch pc.Type {
		case "openai":
			ps[name] = openaicompat.New(name, pc.BaseURL, pc.APIKey(), client)
		case "anthropic":
			ps[name] = anthropic.New(name, pc.BaseURL, pc.APIKey(), client, cfg.Defaults.MaxTokens)
		default:
			return nil, fmt.Errorf("provider %q: unsupported type %q", name, pc.Type)
		}
	}
	if opts.Metrics == nil {
		opts.Metrics = telemetry.NewMetrics()
	}
	g := &Gateway{
		cfg:       cfg,
		auth:      authn,
		providers: ps,
		rdb:       opts.Redis,
		retries:   router.NewRetryBudget(cfg.Retry.BudgetRatio, cfg.Retry.BudgetBurst),
		m:         opts.Metrics,
		tracer:    otel.Tracer("llm-gateway"),
		log:       opts.Logger,
		breakers:  map[string]*router.Breaker{},
	}
	if opts.Redis != nil {
		g.limiter = ratelimit.New(opts.Redis)
		g.budgets = budget.NewMonthly(opts.Redis, cfg.Budget.HoldTTL)
	}
	// Create breakers for configured targets up front so their state shows in
	// metrics before the first request.
	for _, r := range cfg.Routes {
		for _, t := range r.Targets {
			g.breaker(t)
		}
	}
	return g, nil
}

// newHTTPClient returns one shared, pooled client for all upstream calls. There is
// no overall client timeout: streams can run for minutes, so deadlines come
// from per-attempt contexts instead.
func newHTTPClient(connect time.Duration) *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: connect, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 2 * connect,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        256,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
	}}
}

func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", g.serveChat)
	mux.HandleFunc("GET /v1/models", g.serveModels)
	mux.Handle("GET /metrics", g.m.Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", g.serveReady)
	return mux
}

// serveReady reports whether the gateway can serve. With fail_open it can work
// without Redis, so only fail_closed makes Redis a readiness dependency.
func (g *Gateway) serveReady(w http.ResponseWriter, r *http.Request) {
	if g.rdb != nil && g.cfg.Redis.FailureMode == "fail_closed" {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if err := g.rdb.Ping(ctx).Err(); err != nil {
			http.Error(w, "redis unreachable", http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// target is one concrete upstream model a request can be sent to.
type target struct {
	name     string // "provider/model"
	provider providers.Provider
	model    string
	breaker  *router.Breaker
}

// breaker returns the circuit breaker for a target, creating it on first use.
func (g *Gateway) breaker(name string) *router.Breaker {
	g.mu.Lock()
	defer g.mu.Unlock()
	b, ok := g.breakers[name]
	if !ok {
		gauge := g.m.CircuitState.WithLabelValues(name)
		gauge.Set(0)
		b = router.NewBreaker(g.cfg.CircuitBreaker, func(s router.State) {
			gauge.Set(float64(s))
			g.log.Warn("circuit breaker state changed", "target", name, "state", s.String())
		})
		g.breakers[name] = b
	}
	return b
}

// resolve maps the client's model to targets: a logical route ("smart") gives
// its configured chain; "provider/model" addresses one target directly.
func (g *Gateway) resolve(model string) ([]target, error) {
	names := []string{model}
	if r, ok := g.cfg.Routes[model]; ok {
		names = r.Targets
	}
	out := make([]target, 0, len(names))
	for _, n := range names {
		prov, m, ok := config.SplitTarget(n)
		p, found := g.providers[prov]
		if !ok || !found || m == "" {
			return nil, fmt.Errorf("unknown model %q", model)
		}
		out = append(out, target{name: n, provider: p, model: m, breaker: g.breaker(n)})
	}
	return out, nil
}

func (g *Gateway) serveModels(w http.ResponseWriter, _ *http.Request) {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	ids := make([]string, 0, len(g.cfg.Routes))
	for name := range g.cfg.Routes {
		ids = append(ids, name)
	}
	sort.Strings(ids)
	data := make([]model, 0, len(ids))
	for _, id := range ids {
		data = append(data, model{ID: id, Object: "model", OwnedBy: "llm-gateway"})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}
