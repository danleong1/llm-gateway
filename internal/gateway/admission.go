package gateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/danleong1/llm-gateway/internal/auth"
	"github.com/danleong1/llm-gateway/internal/openai"
	"github.com/danleong1/llm-gateway/internal/ratelimit"
)

// admission is what was reserved for a request before it was forwarded, so it
// can be reconciled with real usage afterwards.
type admission struct {
	principal *auth.Principal
	estPrompt int
	estOutput int
	tpm       []ratelimit.Bucket // token buckets charged estTokens(), to reconcile
}

func (a *admission) estTokens() int { return a.estPrompt + a.estOutput }

// rateBuckets lists the buckets a request draws from. All keys share the team's
// hash tag so the Lua script stays on one Redis Cluster slot.
func rateBuckets(p *auth.Principal, tokens int) (all, tpm []ratelimit.Bucket) {
	prefix := "rl:{" + p.Team.ID + "}"
	add := func(suffix string, limit, cost int, isTPM bool) {
		if limit <= 0 {
			return
		}
		b := ratelimit.Bucket{Key: prefix + suffix, Capacity: float64(limit), Cost: float64(cost)}
		all = append(all, b)
		if isTPM {
			tpm = append(tpm, b)
		}
	}
	add(":team:rpm", p.Team.RPM, 1, false)
	add(":team:tpm", p.Team.TPM, tokens, true)
	add(":key:"+p.Key.ID+":rpm", p.Key.RPM, 1, false)
	add(":key:"+p.Key.ID+":tpm", p.Key.TPM, tokens, true)
	return all, tpm
}

// admit applies rate limits. It writes the rejection itself and returns false
// when the request must not proceed.
func (g *Gateway) admit(ctx context.Context, w http.ResponseWriter, a *admission) bool {
	if g.limiter == nil {
		return true
	}
	all, tpm := rateBuckets(a.principal, a.estTokens())
	d, err := g.limiter.Take(ctx, all)
	switch {
	case errors.Is(err, ratelimit.ErrExceedsCapacity):
		openai.WriteError(w, http.StatusTooManyRequests, "rate_limit_exceeded",
			fmt.Sprintf("request needs ~%d tokens, more than this key's per-minute token limit; lower max_tokens", a.estTokens()))
		return false
	case err != nil:
		return g.redisDown(w, "rate limiter", err)
	case !d.Allowed:
		secs := int(math.Ceil(d.RetryAfter.Seconds()))
		w.Header().Set("Retry-After", strconv.Itoa(max(secs, 1)))
		openai.WriteError(w, http.StatusTooManyRequests, "rate_limit_exceeded",
			fmt.Sprintf("rate limit reached for team %q; retry after %s", a.principal.Team.ID, d.RetryAfter.Round(time.Millisecond)))
		return false
	}
	a.tpm = tpm
	if len(d.Remaining) > 0 {
		w.Header().Set("X-Ratelimit-Remaining", strconv.FormatInt(minInt64(d.Remaining), 10))
	}
	return true
}

// settle reconciles reservations with what the request actually used. It runs
// after the client may have gone, so it uses a context that is not cancelled
// with the request.
func (g *Gateway) settle(reqCtx context.Context, a *admission, res result) {
	if g.limiter == nil || len(a.tpm) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(reqCtx), 2*time.Second)
	defer cancel()
	in, out := res.tokens(a.estPrompt)
	delta := float64(a.estTokens() - (in + out))
	deltas := make([]float64, len(a.tpm))
	for i := range deltas {
		deltas[i] = delta
	}
	if err := g.limiter.Adjust(ctx, a.tpm, deltas); err != nil {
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
