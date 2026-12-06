// Package gateway is the HTTP front door: it authenticates callers, enforces
// rate limits and budgets, and forwards requests along a target chain with
// failover.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/danleong1/llm-gateway/internal/admin"
	"github.com/danleong1/llm-gateway/internal/auth"
	"github.com/danleong1/llm-gateway/internal/budget"
	"github.com/danleong1/llm-gateway/internal/config"
	"github.com/danleong1/llm-gateway/internal/openai"
	"github.com/danleong1/llm-gateway/internal/providers"
	"github.com/danleong1/llm-gateway/internal/providers/anthropic"
	"github.com/danleong1/llm-gateway/internal/providers/openaicompat"
	"github.com/danleong1/llm-gateway/internal/ratelimit"
	"github.com/danleong1/llm-gateway/internal/router"
	"github.com/danleong1/llm-gateway/internal/store"
	"github.com/danleong1/llm-gateway/internal/telemetry"
	"github.com/danleong1/llm-gateway/internal/usage"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

const maxBodyBytes = 10 << 20

type Gateway struct {
	cfg     *config.Config
	auth    *auth.Authenticator
	targets map[string]target // every allowed "provider/model", from config.Targets
	rdb     *redis.Client
	store   *store.Store       // nil unless store is postgres
	admin   http.Handler       // nil unless a store and an admin token are set
	ledger  *usage.Writer      // nil unless store is postgres
	limiter *ratelimit.Limiter // nil when Redis is not configured
	budgets *budget.Monthly    // nil when Redis is not configured
	// reconciled is set once ReconcileBudgets completes its first pass; with a
	// store and Redis, the replica is not ready before then.
	reconciled atomic.Bool
	retries    *router.RetryBudget
	intN       func(n int) int // random in [0, n), for weighted routes
	replica    string          // random ID, so a replica ignores its own breaker announcements
	m          *telemetry.Metrics
	tracer     trace.Tracer
	log        *slog.Logger
}

// Options carries the gateway's external dependencies.
type Options struct {
	Redis   *redis.Client      // optional; without it there are no rate limits or budgets
	Metrics *telemetry.Metrics // optional; a fresh registry is created if nil
	Logger  *slog.Logger
	// Store is optional; with it, keys and teams come from Postgres instead of
	// cfg.Teams. It must be migrated and seeded already.
	Store *store.Store
	// AdminToken enables the admin API under /admin, which needs Store.
	AdminToken string
}

func New(cfg *config.Config, opts Options) (*Gateway, error) {
	var authn *auth.Authenticator
	if opts.Store != nil {
		authn = auth.NewCached(opts.Store, cfg.Postgres.KeyCacheTTL)
	} else {
		var err error
		if authn, err = auth.New(cfg.Teams); err != nil {
			return nil, err
		}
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
		cfg:     cfg,
		auth:    authn,
		targets: map[string]target{},
		rdb:     opts.Redis,
		store:   opts.Store,
		retries: router.NewRetryBudget(cfg.Retry.BudgetRatio, cfg.Retry.BudgetBurst),
		intN:    rand.IntN,
		replica: newRequestID(),
		m:       opts.Metrics,
		tracer:  otel.Tracer("llm-gateway"),
		log:     opts.Logger,
	}
	if opts.Store != nil {
		g.ledger = usage.NewWriter(opts.Store, usage.Options{
			Queue:         cfg.Postgres.LedgerQueue,
			Batch:         cfg.Postgres.LedgerBatch,
			FlushInterval: cfg.Postgres.LedgerFlushInterval,
		}, g.m, opts.Logger)
	}
	switch {
	case opts.AdminToken != "" && opts.Store != nil:
		g.admin = admin.New(opts.Store, authn, opts.AdminToken, opts.Logger)
	case opts.AdminToken != "":
		opts.Logger.Warn("admin token set but store is not postgres: the admin API is disabled")
	}
	if opts.Redis != nil {
		g.limiter = ratelimit.New(opts.Redis)
		g.budgets = budget.NewMonthly(opts.Redis, cfg.Budget.HoldTTL)
	}
	// Only these targets can ever be resolved, so breakers and target labels
	// stay bounded by config; their state and counters show in metrics before
	// the first request, so rate() sees an outage's first failures.
	for _, name := range cfg.Targets() {
		prov, model, _ := config.SplitTarget(name)
		g.targets[name] = target{name: name, provider: ps[prov], model: model, breaker: g.newBreaker(name), latency: router.NewLatency()}
		for _, outcome := range attemptOutcomes {
			g.m.Attempts.WithLabelValues(name, outcome)
		}
		g.m.Failovers.WithLabelValues(name)
		g.m.Hedges.WithLabelValues(name)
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
	if g.admin != nil {
		mux.Handle("/admin/", g.admin)
	}
	return mux
}

// serveReady reports whether the gateway can serve. With fail_open it can work
// without Redis, so only fail_closed makes Redis a readiness dependency. Keys
// not yet cached need Postgres, so a configured store always is one.
func (g *Gateway) serveReady(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if g.rdb != nil && g.cfg.Redis.FailureMode == "fail_closed" {
		if err := g.rdb.Ping(ctx).Err(); err != nil {
			http.Error(w, "redis unreachable", http.StatusServiceUnavailable)
			return
		}
	}
	if g.store != nil {
		if err := g.store.Ping(ctx); err != nil {
			http.Error(w, "postgres unreachable", http.StatusServiceUnavailable)
			return
		}
		if g.budgets != nil && !g.reconciled.Load() {
			http.Error(w, "budget spend not yet reconciled with the ledger", http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// authenticate resolves the caller's key. A bad key is 401; a key store that
// cannot be reached is 503, since the key may well be valid.
func (g *Gateway) authenticate(w http.ResponseWriter, r *http.Request) (*auth.Principal, bool) {
	p, err := g.auth.Authenticate(r)
	switch {
	case errors.Is(err, auth.ErrUnauthorized):
		openai.WriteError(w, http.StatusUnauthorized, "authentication_error", err.Error())
		return nil, false
	case err != nil:
		g.m.StoreErrors.WithLabelValues("auth").Inc()
		g.log.Error("key lookup failed", "err", err)
		openai.WriteError(w, http.StatusServiceUnavailable, "service_unavailable", "key store unavailable")
		return nil, false
	}
	return p, true
}

// teamIDs lists every team: from Postgres when it is the store, else config.
func (g *Gateway) teamIDs(ctx context.Context) ([]string, error) {
	if g.store == nil {
		ids := make([]string, len(g.cfg.Teams))
		for i, t := range g.cfg.Teams {
			ids[i] = t.ID
		}
		return ids, nil
	}
	teams, err := g.store.ListTeams(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(teams))
	for i, t := range teams {
		ids[i] = t.ID
	}
	return ids, nil
}

// target is one concrete upstream model a request can be sent to.
type target struct {
	name     string // "provider/model"
	provider providers.Provider
	model    string
	breaker  *router.Breaker
	latency  *router.Latency
}

// newBreaker returns a circuit breaker for a target, reporting its state in
// gateway_circuit_state and, with circuit_breaker.shared, announcing its trips
// to the other replicas.
func (g *Gateway) newBreaker(name string) *router.Breaker {
	gauge := g.m.CircuitState.WithLabelValues(name)
	gauge.Set(0)
	var onTrip func()
	if g.cfg.CircuitBreaker.Shared && g.rdb != nil {
		onTrip = func() { g.publishTrip(name) }
	}
	return router.NewBreaker(g.cfg.CircuitBreaker, func(s router.State) {
		gauge.Set(float64(s))
		g.log.Warn("circuit breaker state changed", "target", name, "state", s.String())
	}, onTrip)
}

// route is what a model name resolves to: its targets in configured order and
// how a request picks the first one (see attemptPlan).
type route struct {
	targets    []target
	strategy   string
	weights    []int
	hedgeAfter time.Duration // 0: no hedging
}

// resolve maps the client's model to a route: a logical route ("smart") gives
// its configured chain and strategy; "provider/model" addresses one target
// directly, and only if config allows it (config.Targets).
func (g *Gateway) resolve(model string) (route, error) {
	rt := route{strategy: config.Priority}
	names := []string{model}
	if r, ok := g.cfg.Routes[model]; ok {
		names, rt.strategy, rt.weights, rt.hedgeAfter = r.Targets, r.Strategy, r.Weights, r.HedgeAfter
	}
	rt.targets = make([]target, 0, len(names))
	for _, n := range names {
		t, ok := g.targets[n]
		if !ok {
			return route{}, fmt.Errorf("unknown model %q", model)
		}
		rt.targets = append(rt.targets, t)
	}
	return rt, nil
}

// serveModels lists the models the caller's key may use: every model resolve
// accepts (the routes and the allowed concrete targets) that the key allows.
func (g *Gateway) serveModels(w http.ResponseWriter, r *http.Request) {
	principal, ok := g.authenticate(w, r)
	if !ok {
		return
	}
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	data := make([]model, 0, len(g.cfg.Routes)+len(g.targets))
	for name := range g.cfg.Routes {
		if principal.Allows(name) {
			data = append(data, model{ID: name, Object: "model", OwnedBy: "llm-gateway"})
		}
	}
	for name, t := range g.targets {
		if principal.Allows(name) {
			data = append(data, model{ID: name, Object: "model", OwnedBy: t.provider.Name()})
		}
	}
	slices.SortFunc(data, func(a, b model) int { return strings.Compare(a.ID, b.ID) })
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}
