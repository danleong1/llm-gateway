package gateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/danleong1/llm-gateway/internal/auth"
	"github.com/danleong1/llm-gateway/internal/budget"
	"github.com/danleong1/llm-gateway/internal/openai"
	"github.com/danleong1/llm-gateway/internal/ratelimit"
)

// admission is what was reserved for a request before it was forwarded, so it
// can be reconciled with real usage afterwards.
type admission struct {
	requestID string // also the budget hold's ID
	principal *auth.Principal
	targets   []target
	estPrompt int
	estOutput int
	tpm       []ratelimit.Bucket  // token buckets charged estTokens(), to reconcile
	hold      *budget.Reservation // budget held for this request, to settle
}

func (a *admission) estTokens() int { return a.estPrompt + a.estOutput }

// rateBuckets lists the buckets a request draws from, by dimension. All keys
// share the team's hash tag so the Lua script stays on one Redis Cluster slot.
func rateBuckets(p *auth.Principal, tokens int) (rpm, tpm []ratelimit.Bucket) {
	prefix := "rl:{" + p.Team.ID + "}"
	add := func(to *[]ratelimit.Bucket, suffix string, limit, cost int) {
		if limit > 0 {
			*to = append(*to, ratelimit.Bucket{Key: prefix + suffix, Capacity: float64(limit), Cost: float64(cost)})
		}
	}
	add(&rpm, ":team:rpm", p.Team.RPM, 1)
	add(&tpm, ":team:tpm", p.Team.TPM, tokens)
	add(&rpm, ":key:"+p.Key.ID+":rpm", p.Key.RPM, 1)
	add(&tpm, ":key:"+p.Key.ID+":tpm", p.Key.TPM, tokens)
	return rpm, tpm
}

// setRateLimitHeaders reports, per dimension, the least remaining across its
// buckets. remaining is nil when the request was refused, which reports 0. A
// dimension with no limited bucket gets no header.
func setRateLimitHeaders(h http.Header, rpm, tpm []ratelimit.Bucket, remaining []int64) {
	set := func(name string, buckets, offset int) {
		if buckets == 0 {
			return
		}
		var least int64
		if remaining != nil {
			least = minInt64(remaining[offset : offset+buckets])
		}
		h.Set(name, strconv.FormatInt(least, 10))
	}
	set("X-Ratelimit-Remaining-Requests", len(rpm), 0)
	set("X-Ratelimit-Remaining-Tokens", len(tpm), len(rpm))
}

// estCostMicros is the worst-case cost of the request: the estimated tokens
// priced at the most expensive target it might be routed to.
func (g *Gateway) estCostMicros(a *admission) int64 {
	var worst int64
	for _, t := range a.targets {
		worst = max(worst, g.cfg.Pricing.Micros(t.name, a.estPrompt, a.estOutput))
	}
	return worst
}

// admit applies rate limits, then holds budget. It writes the rejection itself
// and returns false when the request must not proceed.
func (g *Gateway) admit(ctx context.Context, w http.ResponseWriter, a *admission) bool {
	if g.limiter == nil {
		return true
	}
	ctx, span := g.tracer.Start(ctx, "admission")
	defer span.End()
	if !g.admitRate(ctx, w, a) {
		return false
	}
	if !g.holdBudget(ctx, w, a) {
		g.refundTokens(ctx, a, float64(a.estTokens()))
		return false
	}
	return true
}

func (g *Gateway) holdBudget(ctx context.Context, w http.ResponseWriter, a *admission) bool {
	team := a.principal.Team
	hold, st, err := g.budgets.Reserve(ctx, team.ID, a.requestID, team.MonthlyBudgetMicros, g.estCostMicros(a))
	switch {
	case errors.Is(err, budget.ErrExceeded):
		g.m.BudgetRejected.WithLabelValues(team.ID).Inc()
		openai.WriteError(w, http.StatusPaymentRequired, "budget_exceeded",
			fmt.Sprintf("team %q has reached its monthly budget of $%.2f", team.ID, float64(team.MonthlyBudgetMicros)/1e6))
		return false
	case err != nil:
		g.m.RedisErrors.WithLabelValues("budget").Inc()
		return g.redisDown(w, "budget store", err)
	}
	a.hold = hold
	if st.Limit > 0 {
		g.m.BudgetUsed.WithLabelValues(team.ID).Set(st.Used())
	}
	if team.SoftLimitPct > 0 && st.Used()*100 >= float64(team.SoftLimitPct) {
		w.Header().Set("X-Gateway-Budget-Warning", fmt.Sprintf("team %s has used %.0f%% of its monthly budget", team.ID, st.Used()*100))
	}
	return true
}

func (g *Gateway) admitRate(ctx context.Context, w http.ResponseWriter, a *admission) bool {
	rpm, tpm := rateBuckets(a.principal, a.estTokens())
	d, err := g.limiter.Take(ctx, slices.Concat(rpm, tpm))
	switch {
	case errors.Is(err, ratelimit.ErrExceedsCapacity):
		g.m.RateLimited.WithLabelValues(a.principal.Team.ID).Inc()
		setRateLimitHeaders(w.Header(), rpm, tpm, nil)
		openai.WriteError(w, http.StatusTooManyRequests, "rate_limit_exceeded",
			fmt.Sprintf("request needs ~%d tokens, more than this key's per-minute token limit; lower max_tokens", a.estTokens()))
		return false
	case err != nil:
		g.m.RedisErrors.WithLabelValues("ratelimit").Inc()
		return g.redisDown(w, "rate limiter", err)
	case !d.Allowed:
		g.m.RateLimited.WithLabelValues(a.principal.Team.ID).Inc()
		secs := int(math.Ceil(d.RetryAfter.Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
		setRateLimitHeaders(w.Header(), rpm, tpm, nil)
		openai.WriteError(w, http.StatusTooManyRequests, "rate_limit_exceeded",
			fmt.Sprintf("rate limit reached for team %q; retry after %s", a.principal.Team.ID, d.RetryAfter.Round(time.Millisecond)))
		return false
	}
	a.tpm = tpm
	setRateLimitHeaders(w.Header(), rpm, tpm, d.Remaining)
	return true
}

// settle reconciles reservations with what the request actually used. It runs
// after the client may have gone, so it uses a context that is not cancelled
// with the request.
func (g *Gateway) settle(reqCtx context.Context, a *admission, res result) (in, out int, cost int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), 2*time.Second)
	defer cancel()
	ctx, span := g.tracer.Start(ctx, "settle")
	defer span.End()

	in, out = res.tokens(a.estPrompt)
	if res.target != nil {
		cost = g.cfg.Pricing.Micros(res.target.name, in, out)
	}
	g.refundTokens(ctx, a, float64(a.estTokens()-(in+out)))
	if a.hold != nil {
		if err := g.budgets.Settle(ctx, a.hold, cost); err != nil {
			g.m.RedisErrors.WithLabelValues("budget").Inc()
			g.log.Warn("budget settle failed", "team", a.principal.Team.ID, "err", err)
		}
	}
	return in, out, cost
}

// refundTokens returns delta tokens to the request's TPM buckets (negative
// charges more).
func (g *Gateway) refundTokens(ctx context.Context, a *admission, delta float64) {
	if g.limiter == nil || len(a.tpm) == 0 || delta == 0 {
		return
	}
	deltas := make([]float64, len(a.tpm))
	for i := range deltas {
		deltas[i] = delta
	}
	if err := g.limiter.Adjust(ctx, a.tpm, deltas); err != nil {
		g.m.RedisErrors.WithLabelValues("ratelimit").Inc()
		g.log.Warn("rate limit reconcile failed", "err", err)
	}
}

// redisDown applies the configured failure mode when Redis is unreachable.
func (g *Gateway) redisDown(w http.ResponseWriter, what string, err error) bool {
	if g.cfg.Redis.FailureMode == "fail_closed" {
		g.log.Error(what+" unavailable; rejecting (fail_closed)", "err", err)
		openai.WriteError(w, http.StatusServiceUnavailable, "service_unavailable", what+" unavailable")
		return false
	}
	g.log.Warn(what+" unavailable; allowing unmetered (fail_open)", "err", err)
	return true
}

func minInt64(xs []int64) int64 {
	m := xs[0]
	for _, x := range xs[1:] {
		m = min(m, x)
	}
	return m
}
