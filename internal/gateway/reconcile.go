package gateway

import (
	"context"
	"time"
)

// reconcileRetry is how often the first reconcile pass is retried until it
// completes; until then /readyz keeps the replica out of traffic.
const reconcileRetry = time.Second

// ReconcileBudgets checks every team's Redis spend for this month against the
// usage ledger, retrying every reconcileRetry until one pass completes (which
// makes the replica ready), then every postgres.reconcile_interval until ctx
// is cancelled. Without a store or Redis it returns at once.
func (g *Gateway) ReconcileBudgets(ctx context.Context) {
	if g.store == nil || g.budgets == nil {
		return
	}
	for !g.reconcileBudgets(ctx) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(reconcileRetry):
		}
	}
	g.reconciled.Store(true)
	runEvery(ctx, g.cfg.Postgres.ReconcileInterval, func(ctx context.Context) { g.reconcileBudgets(ctx) })
}

// reconcileBudgets runs one pass: it records each team's drift and raises
// Redis spent to the ledger sum where Redis has less (budget.Monthly.Reconcile).
// It reports whether every team was reconciled.
func (g *Gateway) reconcileBudgets(ctx context.Context) (complete bool) {
	month := time.Now()
	ledger, err := g.store.MonthSpend(ctx, month)
	if err != nil {
		if ctx.Err() == nil {
			g.m.StoreErrors.WithLabelValues("reconcile").Inc()
			g.log.Warn("budget reconcile: reading the ledger failed", "err", err)
		}
		return false
	}
	teams, err := g.teamIDs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			g.m.StoreErrors.WithLabelValues("list_teams").Inc()
			g.log.Warn("budget reconcile: listing teams failed", "err", err)
		}
		return false
	}
	complete = true
	for _, team := range teams {
		r, err := g.budgets.Reconcile(ctx, team, month, ledger[team])
		if err != nil {
			if ctx.Err() != nil {
				return false
			}
			g.m.RedisErrors.WithLabelValues("budget").Inc()
			g.log.Warn("budget reconcile failed", "team", team, "err", err)
			complete = false
			continue
		}
		g.m.BudgetDrift.WithLabelValues(team).Set(float64(r.Before-ledger[team]) / 1e6)
		if r.After > r.Before {
			g.m.BudgetRestored.WithLabelValues(team).Inc()
			g.log.Warn("restored budget spend from the usage ledger", "team", team, "redis_micros", r.Before, "ledger_micros", r.After)
		}
	}
	return complete
}
