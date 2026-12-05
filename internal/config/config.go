// Package config loads the gateway's YAML configuration.
package config

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/danleong1/llm-gateway/internal/pricing"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen    string                    `yaml:"listen"`
	Providers map[string]ProviderConfig `yaml:"providers"`
	Routes    map[string]Route          `yaml:"routes"`
	Defaults  Defaults                  `yaml:"defaults"`
	Timeouts  Timeouts                  `yaml:"timeouts"`
	Teams     []Team                    `yaml:"teams"`
	Redis     Redis                     `yaml:"redis"`
	Budget    Budget                    `yaml:"budget"`
	Pricing   pricing.Table             `yaml:"pricing"` // keyed by "provider/model"

	// Store is where teams and keys live: "config" (this file only) or
	// "postgres" (seeded from this file, managed with the admin API).
	Store    string   `yaml:"store"`
	Postgres Postgres `yaml:"postgres"`

	Retry          Retry          `yaml:"retry"`
	CircuitBreaker CircuitBreaker `yaml:"circuit_breaker"`
}

type Retry struct {
	MaxAttempts int           `yaml:"max_attempts"` // total attempts per request, across targets
	BackoffBase time.Duration `yaml:"backoff_base"`
	BackoffMax  time.Duration `yaml:"backoff_max"`
	BudgetRatio float64       `yaml:"budget_ratio"` // long-run retries per request
	BudgetBurst int           `yaml:"budget_burst"` // retries always available in a burst
}

type CircuitBreaker struct {
	Window              time.Duration `yaml:"window"` // sliding, in 10 buckets
	MinRequests         int           `yaml:"min_requests"`
	FailureRate         float64       `yaml:"failure_rate"`
	ConsecutiveFailures int           `yaml:"consecutive_failures"` // trips at once, whatever the window holds
	OpenDuration        time.Duration `yaml:"open_duration"`
	HalfOpenProbes      int           `yaml:"half_open_probes"`
	Shared              bool          `yaml:"shared"` // replicas open each other's breakers through Redis pub/sub
}

type Redis struct {
	Addr string `yaml:"addr"` // empty disables rate limiting and budgets
	// FailureMode decides what happens when Redis is unreachable:
	// "fail_open" lets requests through unmetered, "fail_closed" rejects them.
	FailureMode string `yaml:"failure_mode"`
}

// Budget controls how holds orphaned by a crashed replica are released.
type Budget struct {
	HoldTTL       time.Duration `yaml:"hold_ttl"`       // unsettled holds are released after this; must exceed MaxRequestDuration
	SweepInterval time.Duration `yaml:"sweep_interval"` // how often each replica releases expired holds
}

// Postgres configures the store when store is "postgres".
type Postgres struct {
	URLEnv      string        `yaml:"url_env"`       // environment variable holding the connection URL
	KeyCacheTTL time.Duration `yaml:"key_cache_ttl"` // how long a replica trusts a looked-up key; at most MaxKeyCacheTTL

	LedgerQueue         int           `yaml:"ledger_queue"`          // usage rows waiting to be written; more are dropped
	LedgerBatch         int           `yaml:"ledger_batch"`          // rows per insert
	LedgerFlushInterval time.Duration `yaml:"ledger_flush_interval"` // longest a row waits for a partial batch

	ReconcileInterval time.Duration `yaml:"reconcile_interval"` // how often Redis budget spend is checked against the ledger
}

// MaxKeyCacheTTL bounds key_cache_ttl, and so how long a revoked key can
// still be used on a replica that did not revoke it.
const MaxKeyCacheTTL = 60 * time.Second

// URL reads the Postgres connection URL from the environment variable named in config.
func (p Postgres) URL() string { return os.Getenv(p.URLEnv) }

// Team owns API keys. Its limits are shared by all of its keys.
type Team struct {
	ID  string `yaml:"id"`
	RPM int    `yaml:"rpm"` // requests per minute; 0 = unlimited
	TPM int    `yaml:"tpm"` // tokens per minute; 0 = unlimited

	MonthlyBudgetUSD    float64 `yaml:"monthly_budget_usd"` // 0 = unlimited; Parse converts it to MonthlyBudgetMicros
	MonthlyBudgetMicros int64   `yaml:"-"`                  // the limit admission enforces; set directly by the store
	SoftLimitPct        int     `yaml:"soft_limit_pct"`     // warn once spend passes this share

	Keys []Key `yaml:"keys"`
}

// usdToMicros converts a configured dollar amount to micro-dollars, rounding
// so that cents convert exactly.
func usdToMicros(usd float64) int64 { return int64(math.Round(usd * 1_000_000)) }

// Key is a virtual API key. Only its SHA-256 hash is stored.
type Key struct {
	ID     string   `yaml:"id"`
	Hash   string   `yaml:"hash"`
	RPM    int      `yaml:"rpm"`
	TPM    int      `yaml:"tpm"`
	Models []string `yaml:"models"` // allowlist of model names; empty = all
}

type ProviderConfig struct {
	// Type is "openai" (any OpenAI-compatible API, including Ollama) or "anthropic".
	Type      string `yaml:"type"`
	BaseURL   string `yaml:"base_url"`
	APIKeyEnv string `yaml:"api_key_env"`
	// Models are callable directly as "provider/model", in addition to the
	// targets of every route. Any other model is rejected.
	Models []string `yaml:"models"`
}

// APIKey reads the provider's key from the environment variable named in config.
func (p ProviderConfig) APIKey() string {
	if p.APIKeyEnv == "" {
		return ""
	}
	return os.Getenv(p.APIKeyEnv)
}

// Route maps a logical model name ("smart", "fast") to an ordered list of
// "provider/model" targets.
type Route struct {
	Targets []string `yaml:"targets"`
	// Strategy picks each request's first target: "priority" (the first one),
	// "weighted" (at random, by Weights) or "least_latency" (the lowest recent
	// latency). The other targets follow in configured order as fallbacks.
	Strategy string `yaml:"strategy"`
	Weights  []int  `yaml:"weights"` // weighted only: one per target
	// HedgeAfter, if set, starts the next target alongside an attempt that has
	// produced no output (response or first chunk) after this long; the first
	// to answer is used and the other cancelled.
	HedgeAfter time.Duration `yaml:"hedge_after"`
}

// Routing strategies.
const (
	Priority     = "priority"
	Weighted     = "weighted"
	LeastLatency = "least_latency"
)

type Defaults struct {
	MaxTokens int `yaml:"max_tokens"` // used when the client sets no output cap
}

type Timeouts struct {
	Connect     time.Duration `yaml:"connect"`
	FirstToken  time.Duration `yaml:"first_token"`
	Total       time.Duration `yaml:"total"`
	ClientWrite time.Duration `yaml:"client_write"` // longest one write to the client may block
}

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(raw)
}

func Parse(raw []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	for i := range c.Teams {
		c.Teams[i].MonthlyBudgetMicros = usdToMicros(c.Teams[i].MonthlyBudgetUSD)
	}
	c.applyDefaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.Redis.FailureMode == "" {
		c.Redis.FailureMode = "fail_open"
	}
	if c.Defaults.MaxTokens == 0 {
		c.Defaults.MaxTokens = 1024
	}
	for name, r := range c.Routes {
		setDefault(&r.Strategy, Priority)
		c.Routes[name] = r
	}
	setDefault(&c.Retry.MaxAttempts, 3)
	setDefault(&c.Retry.BackoffBase, 100*time.Millisecond)
	setDefault(&c.Retry.BackoffMax, 2*time.Second)
	setDefault(&c.Retry.BudgetRatio, 0.2)
	setDefault(&c.Retry.BudgetBurst, 10)
	setDefault(&c.CircuitBreaker.Window, 30*time.Second)
	setDefault(&c.CircuitBreaker.MinRequests, 10)
	setDefault(&c.CircuitBreaker.FailureRate, 0.5)
	setDefault(&c.CircuitBreaker.ConsecutiveFailures, 20)
	setDefault(&c.CircuitBreaker.OpenDuration, 15*time.Second)
	setDefault(&c.CircuitBreaker.HalfOpenProbes, 2)
	if c.Timeouts.Connect == 0 {
		c.Timeouts.Connect = 2 * time.Second
	}
	if c.Timeouts.FirstToken == 0 {
		c.Timeouts.FirstToken = 30 * time.Second
	}
	if c.Timeouts.Total == 0 {
		c.Timeouts.Total = 120 * time.Second
	}
	setDefault(&c.Timeouts.ClientWrite, 30*time.Second)
	setDefault(&c.Budget.HoldTTL, c.MaxRequestDuration()+time.Minute)
	setDefault(&c.Budget.SweepInterval, 30*time.Second)
	setDefault(&c.Store, "config")
	setDefault(&c.Postgres.URLEnv, "DATABASE_URL")
	setDefault(&c.Postgres.KeyCacheTTL, 30*time.Second)
	setDefault(&c.Postgres.LedgerQueue, 10_000)
	setDefault(&c.Postgres.LedgerBatch, 500)
	setDefault(&c.Postgres.LedgerFlushInterval, time.Second)
	setDefault(&c.Postgres.ReconcileInterval, 5*time.Minute)
}

// MaxRequestDuration is the longest a request can spend forwarding: every
// attempt runs to timeouts.total, with the longest backoff between them, and
// the last write to a client that stopped reading waits timeouts.client_write.
func (c *Config) MaxRequestDuration() time.Duration {
	attempts := time.Duration(c.Retry.MaxAttempts)
	return attempts*c.Timeouts.Total + (attempts-1)*c.Retry.BackoffMax + c.Timeouts.ClientWrite
}

func setDefault[T comparable](v *T, def T) {
	var zero T
	if *v == zero {
		*v = def
	}
}

func (c *Config) validate() error {
	for name, p := range c.Providers {
		if p.Type != "openai" && p.Type != "anthropic" {
			return fmt.Errorf("provider %q: unknown type %q", name, p.Type)
		}
		if p.BaseURL == "" {
			return fmt.Errorf("provider %q: base_url is required", name)
		}
		if slices.Contains(p.Models, "") {
			return fmt.Errorf("provider %q: empty model name", name)
		}
	}
	if c.Redis.FailureMode != "fail_open" && c.Redis.FailureMode != "fail_closed" {
		return fmt.Errorf("redis.failure_mode must be fail_open or fail_closed")
	}
	if c.CircuitBreaker.ConsecutiveFailures < 0 {
		return fmt.Errorf("circuit_breaker.consecutive_failures must be positive")
	}
	if c.CircuitBreaker.Shared && c.Redis.Addr == "" {
		return fmt.Errorf("circuit_breaker.shared needs redis.addr")
	}
	if c.Budget.HoldTTL <= c.MaxRequestDuration() {
		return fmt.Errorf("budget.hold_ttl %s must exceed the longest a request can run (%s)", c.Budget.HoldTTL, c.MaxRequestDuration())
	}
	if c.Budget.SweepInterval < 0 {
		return fmt.Errorf("budget.sweep_interval must be positive")
	}
	if c.Store != "config" && c.Store != "postgres" {
		return fmt.Errorf("store must be config or postgres")
	}
	if c.Postgres.KeyCacheTTL < 0 || c.Postgres.KeyCacheTTL > MaxKeyCacheTTL {
		return fmt.Errorf("postgres.key_cache_ttl must be between 0 and %s, so revocations take effect within it", MaxKeyCacheTTL)
	}
	if c.Postgres.LedgerBatch < 0 || c.Postgres.LedgerQueue < c.Postgres.LedgerBatch || c.Postgres.LedgerFlushInterval < 0 {
		return fmt.Errorf("postgres: ledger_batch, ledger_queue and ledger_flush_interval must be positive, with ledger_queue >= ledger_batch")
	}
	if c.Postgres.ReconcileInterval < 0 {
		return fmt.Errorf("postgres.reconcile_interval must be positive")
	}
	seen := map[string]bool{}
	for _, t := range c.Teams {
		if t.ID == "" {
			return fmt.Errorf("team with empty id")
		}
		if seen[t.ID] {
			return fmt.Errorf("duplicate team %q", t.ID)
		}
		seen[t.ID] = true
		if t.SoftLimitPct < 0 || t.SoftLimitPct > 100 {
			return fmt.Errorf("team %q: soft_limit_pct must be 0-100", t.ID)
		}
	}
	for t := range c.Pricing {
		if err := c.checkTarget(t); err != nil {
			return fmt.Errorf("pricing: %w", err)
		}
	}
	for name, r := range c.Routes {
		if len(r.Targets) == 0 {
			return fmt.Errorf("route %q: no targets", name)
		}
		for _, t := range r.Targets {
			if err := c.checkTarget(t); err != nil {
				return fmt.Errorf("route %q: %w", name, err)
			}
		}
		if err := r.checkStrategy(); err != nil {
			return fmt.Errorf("route %q: %w", name, err)
		}
		if r.HedgeAfter < 0 {
			return fmt.Errorf("route %q: hedge_after must be positive", name)
		}
	}
	return nil
}

func (r Route) checkStrategy() error {
	switch r.Strategy {
	case Priority, LeastLatency:
		if len(r.Weights) > 0 {
			return fmt.Errorf("weights are only used by strategy %s", Weighted)
		}
	case Weighted:
		if len(r.Weights) != len(r.Targets) {
			return fmt.Errorf("strategy %s needs one weight per target", Weighted)
		}
		for _, w := range r.Weights {
			if w <= 0 {
				return fmt.Errorf("weights must be positive")
			}
		}
	default:
		return fmt.Errorf("unknown strategy %q (want %s, %s or %s)", r.Strategy, Priority, Weighted, LeastLatency)
	}
	return nil
}

func (c *Config) checkTarget(t string) error {
	prov, model, ok := SplitTarget(t)
	if !ok || model == "" {
		return fmt.Errorf("target %q must be provider/model", t)
	}
	if _, ok := c.Providers[prov]; !ok {
		return fmt.Errorf("target %q: unknown provider %q", t, prov)
	}
	return nil
}

// Targets lists, sorted and without duplicates, every "provider/model" a
// request may reach: the targets of every route plus each provider's models.
// It bounds the target and model metric labels and the set of breakers.
func (c *Config) Targets() []string {
	var targets []string
	for _, r := range c.Routes {
		targets = append(targets, r.Targets...)
	}
	for name, p := range c.Providers {
		for _, m := range p.Models {
			targets = append(targets, name+"/"+m)
		}
	}
	slices.Sort(targets)
	return slices.Compact(targets)
}

// SplitTarget splits "provider/model" at the first slash.
func SplitTarget(t string) (provider, model string, ok bool) {
	return strings.Cut(t, "/")
}
