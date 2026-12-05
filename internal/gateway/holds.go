package gateway

import (
	"context"
	"time"
)

// SweepHolds releases expired budget holds every budget.sweep_interval until
// ctx is cancelled. Every replica runs it; sweeps are atomic, so they do not
// conflict.
func (g *Gateway) SweepHolds(ctx context.Context) {
	if g.budgets == nil {
		return
	}
	runEvery(ctx, g.cfg.Budget.SweepInterval, g.sweepHolds)
}

// runEvery calls fn every interval until ctx is cancelled.
func runEvery(ctx context.Context, interval time.Duration, fn func(context.Context)) {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			fn(ctx)
		}
	}
}

// sweepHolds runs one sweep for every team.
func (g *Gateway) sweepHolds(ctx context.Context) {
	teams, err := g.teamIDs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			g.m.StoreErrors.WithLabelValues("list_teams").Inc()
			g.log.Warn("budget hold sweep: listing teams failed", "err", err)
		}
		return
	}
	for _, team := range teams {
		swept, err := g.budgets.Sweep(ctx, team)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			g.m.RedisErrors.WithLabelValues("budget").Inc()
			g.log.Warn("budget hold sweep failed", "team", team, "err", err)
			continue
		}
		if swept.Holds > 0 {
			g.m.HoldsSwept.WithLabelValues(team).Add(float64(swept.Holds))
			g.log.Warn("released expired budget holds", "team", team, "holds", swept.Holds, "micros", swept.Micros)
		}
	}
}
