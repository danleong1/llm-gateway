// Package telemetry defines the gateway's Prometheus metrics and OpenTelemetry
// tracing setup.
//
// Label values are restricted to bounded sets (configured teams, configured
// targets, HTTP status codes) to keep cardinality under control: never label by
// key, request or user ID.
package telemetry

import (
	"context"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/trace"
)

type Metrics struct {
	reg *prometheus.Registry

	Requests        *prometheus.CounterVec   // team, model, status
	Duration        *prometheus.HistogramVec // model, stream
	TTFT            *prometheus.HistogramVec // target
	Attempts        *prometheus.CounterVec   // target, outcome
	AttemptDuration *prometheus.HistogramVec // target, outcome
	Failovers       *prometheus.CounterVec   // from
	Hedges          *prometheus.CounterVec   // target
	Tokens          *prometheus.CounterVec   // team, target, direction
	CostUSD         *prometheus.CounterVec   // team, target
	RateLimited     *prometheus.CounterVec   // team
	BudgetRejected  *prometheus.CounterVec   // team
	BudgetUsed      *prometheus.GaugeVec     // team
	HoldsSwept      *prometheus.CounterVec   // team
	BudgetDrift     *prometheus.GaugeVec     // team
	BudgetRestored  *prometheus.CounterVec   // team
	CircuitState    *prometheus.GaugeVec     // target
	RedisErrors     *prometheus.CounterVec   // op
	StoreErrors     *prometheus.CounterVec   // op
	Inflight        prometheus.Gauge

	LedgerQueueDepth  prometheus.Gauge
	LedgerRowsWritten prometheus.Counter
	LedgerRowsDropped *prometheus.CounterVec // reason
	LedgerFlushErrors prometheus.Counter
}

func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	f := factory{reg}
	latency := []float64{.05, .1, .25, .5, 1, 2.5, 5, 10, 20, 40, 80}
	return &Metrics{
		reg:             reg,
		Requests:        f.counter("gateway_requests_total", "Chat requests by final HTTP status.", "team", "model", "status"),
		Duration:        f.histogram("gateway_request_duration_seconds", "End-to-end request latency.", latency, "model", "stream"),
		TTFT:            f.histogram("gateway_ttft_seconds", "Time from request arrival to the first streamed token sent to the client.", []float64{.05, .1, .2, .3, .5, .75, 1, 1.5, 2, 3, 5, 10, 30}, "target"),
		Attempts:        f.counter("gateway_upstream_attempts_total", "Upstream attempts by outcome.", "target", "outcome"),
		AttemptDuration: f.histogram("gateway_upstream_attempt_seconds", "Upstream attempt latency (to completion, or to first token for streams).", latency, "target", "outcome"),
		Failovers:       f.counter("gateway_failovers_total", "Failed attempts that moved on to another attempt.", "from"),
		Hedges:          f.counter("gateway_hedges_total", "Hedged attempts, started alongside an attempt with no output after the route's hedge_after, by the target hedged to.", "target"),
		Tokens:          f.counter("gateway_tokens_total", "Tokens processed.", "team", "target", "direction"),
		CostUSD:         f.counter("gateway_cost_usd_total", "Spend in USD.", "team", "target"),
		RateLimited:     f.counter("gateway_ratelimit_rejections_total", "Requests rejected by rate limits.", "team"),
		BudgetRejected:  f.counter("gateway_budget_rejections_total", "Requests rejected by the monthly budget.", "team"),
		BudgetUsed:      f.gauge("gateway_budget_used_ratio", "Share of the monthly budget spent or reserved, as of the last request.", "team"),
		HoldsSwept:      f.counter("gateway_budget_holds_swept_total", "Expired budget holds released because their request never settled.", "team"),
		BudgetDrift:     f.gauge("gateway_budget_ledger_drift_usd", "This month's spend in Redis minus the usage ledger's sum, at the last reconciliation. Positive: rows not yet written; negative: Redis lost spend.", "team"),
		BudgetRestored:  f.counter("gateway_budget_spend_restored_total", "Reconciliations that raised Redis spend to the usage ledger's sum.", "team"),
		CircuitState:    f.gauge("gateway_circuit_state", "Circuit breaker state: 0 closed, 1 open, 2 half-open.", "target"),
		RedisErrors:     f.counter("gateway_redis_errors_total", "Redis failures, handled by the configured failure mode.", "op"),
		StoreErrors:     f.counter("gateway_store_errors_total", "Postgres failures outside the admin API and the ledger writer.", "op"),
		Inflight:        f.plainGauge("gateway_inflight_requests", "Requests currently being served."),

		LedgerQueueDepth:  f.plainGauge("gateway_ledger_queue_depth", "Usage rows queued for the ledger, not yet written."),
		LedgerRowsWritten: f.plainCounter("gateway_ledger_rows_written_total", "Usage rows written to the Postgres ledger."),
		LedgerRowsDropped: f.counter("gateway_ledger_rows_dropped_total", "Usage rows never written: the queue was full, or their batch insert failed.", "reason"),
		LedgerFlushErrors: f.plainCounter("gateway_ledger_flush_errors_total", "Failed ledger batch inserts."),
	}
}

// Handler serves /metrics in OpenMetrics format, which carries exemplars
// (trace IDs attached to histogram observations).
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{EnableOpenMetrics: true})
}

// ObserveWithTrace records a histogram observation with the current trace ID as
// an exemplar, so a slow bucket in Grafana links straight to its trace.
func ObserveWithTrace(ctx context.Context, o prometheus.Observer, v float64) {
	sc := trace.SpanContextFromContext(ctx)
	if eo, ok := o.(prometheus.ExemplarObserver); ok && sc.IsSampled() {
		eo.ObserveWithExemplar(v, prometheus.Labels{"trace_id": sc.TraceID().String()})
		return
	}
	o.Observe(v)
}

type factory struct{ reg prometheus.Registerer }

func (f factory) counter(name, help string, labels ...string) *prometheus.CounterVec {
	c := prometheus.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, labels)
	f.reg.MustRegister(c)
	return c
}

func (f factory) histogram(name, help string, buckets []float64, labels ...string) *prometheus.HistogramVec {
	h := prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: name, Help: help, Buckets: buckets}, labels)
	f.reg.MustRegister(h)
	return h
}

func (f factory) gauge(name, help string, labels ...string) *prometheus.GaugeVec {
	g := prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: name, Help: help}, labels)
	f.reg.MustRegister(g)
	return g
}

func (f factory) plainCounter(name, help string) prometheus.Counter {
	c := prometheus.NewCounter(prometheus.CounterOpts{Name: name, Help: help})
	f.reg.MustRegister(c)
	return c
}

func (f factory) plainGauge(name, help string) prometheus.Gauge {
	g := prometheus.NewGauge(prometheus.GaugeOpts{Name: name, Help: help})
	f.reg.MustRegister(g)
	return g
}
