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
	tick := time.NewTicker(g.cfg.Budget.SweepInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			g.sweepHolds(ctx)
		}
	}
}

// sweepHolds runs one sweep for every configured team.
func (g *Gateway) sweepHolds(ctx context.Context) {
	for _, team := range g.cfg.Teams {
		swept, err := g.budgets.Sweep(ctx, team.ID)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			g.m.RedisErrors.WithLabelValues("budget").Inc()
			g.log.Warn("budget hold sweep failed", "team", team.ID, "err", err)
			continue
		}
		if swept.Holds > 0 {
			g.m.HoldsSwept.WithLabelValues(team.ID).Add(float64(swept.Holds))
			g.log.Warn("released expired budget holds", "team", team.ID, "holds", swept.Holds, "micros", swept.Micros)
		}
	}
}
