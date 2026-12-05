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

// WriteLedger writes queued usage rows to Postgres until ctx is cancelled,
// then flushes what is left. Without a store it returns at once.
func (g *Gateway) WriteLedger(ctx context.Context) {
	if g.ledger == nil {
		return
	}
	g.ledger.Run(ctx)
}
