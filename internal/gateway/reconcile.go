package gateway

import (
	"context"
	"time"
)

// ReconcileBudgets checks every team's Redis spend for this month against the
// usage ledger at once, then every postgres.reconcile_interval until ctx is
// cancelled. Without a store or Redis it returns at once.
func (g *Gateway) ReconcileBudgets(ctx context.Context) {
	if g.store == nil || g.budgets == nil {
		return
	}
	g.reconcileBudgets(ctx)
	runEvery(ctx, g.cfg.Postgres.ReconcileInterval, g.reconcileBudgets)
}

// reconcileBudgets runs one pass: it records each team's drift and raises
// Redis spent to the ledger sum where Redis has less (budget.Monthly.Reconcile).
func (g *Gateway) reconcileBudgets(ctx context.Context) {
	month := time.Now()
	ledger, err := g.store.MonthSpend(ctx, month)
	if err != nil {
		if ctx.Err() == nil {
			g.m.StoreErrors.WithLabelValues("reconcile").Inc()
			g.log.Warn("budget reconcile: reading the ledger failed", "err", err)
		}
		return
	}
	teams, err := g.teamIDs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			g.m.StoreErrors.WithLabelValues("list_teams").Inc()
			g.log.Warn("budget reconcile: listing teams failed", "err", err)
		}
		return
	}
	for _, team := range teams {
		r, err := g.budgets.Reconcile(ctx, team, month, ledger[team])
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			g.m.RedisErrors.WithLabelValues("budget").Inc()
			g.log.Warn("budget reconcile failed", "team", team, "err", err)
			continue
		}
		g.m.BudgetDrift.WithLabelValues(team).Set(float64(r.Before-ledger[team]) / 1e6)
		if r.After > r.Before {
			g.m.BudgetRestored.WithLabelValues(team).Inc()
			g.log.Warn("restored budget spend from the usage ledger", "team", team, "redis_micros", r.Before, "ledger_micros", r.After)
		}
	}
}
