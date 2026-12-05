package gateway

import (
	"context"
	"time"

	"github.com/danleong1/llm-gateway/internal/store"
)

// recordUsage queues the request's ledger row after it settled. Requests that
// never authenticated have no team to charge and are not recorded.
func (g *Gateway) recordUsage(rl *requestLog, status int, elapsed time.Duration) {
	if g.ledger == nil || rl.key == "" {
		return
	}
	u := store.Usage{
		RequestID:        rl.id,
		TeamID:           rl.team,
		KeyID:            rl.key,
		LogicalModel:     rl.model,
		PromptTokens:     rl.in,
		CompletionTokens: rl.out,
		CostMicros:       rl.costMicros,
		Status:           status,
		Attempts:         rl.res.attempts,
		LatencyMillis:    elapsed.Milliseconds(),
		CreatedAt:        rl.start,
	}
	if t := rl.res.target; t != nil {
		u.Provider, u.Model = t.provider.Name(), t.model
	}
	if rl.res.ttft > 0 {
		ms := rl.res.ttft.Milliseconds()
		u.TTFTMillis = &ms
	}
	g.ledger.Record(u)
}

// partitionInterval is how often MaintainPartitions makes sure next month's
// usage partition exists; cmd/gateway also creates it at startup.
const partitionInterval = time.Hour

// MaintainPartitions creates this and next month's usage partitions every
// partitionInterval until ctx is cancelled. Without a store it returns at once.
func (g *Gateway) MaintainPartitions(ctx context.Context) {
	if g.store == nil {
		return
	}
	runEvery(ctx, partitionInterval, g.ensurePartitions)
}

func (g *Gateway) ensurePartitions(ctx context.Context) {
	if err := g.store.EnsurePartitions(ctx, time.Now()); err != nil && ctx.Err() == nil {
		g.m.StoreErrors.WithLabelValues("partitions").Inc()
		g.log.Error("creating usage partitions failed", "err", err)
	}
}

// WriteLedger writes queued usage rows to Postgres until ctx is cancelled,
// then flushes what is left. Without a store it returns at once.
func (g *Gateway) WriteLedger(ctx context.Context) {
	if g.ledger == nil {
		return
	}
	g.ledger.Run(ctx)
}
