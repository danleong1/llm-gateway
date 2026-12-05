package gateway

import (
	"context"
	"encoding/json"
	"time"
)

// breakerChannel is the Redis pub/sub channel replicas announce breaker trips on.
const breakerChannel = "gateway:breaker:open"

// breakerTrip is one replica's announcement that its breaker for a target opened.
type breakerTrip struct {
	Target  string `json:"target"`
	OpenMS  int64  `json:"open_ms"` // how long it stays open, so clock skew does not matter
	Replica string `json:"replica"`
}

// publishTrip announces that this replica's breaker for target opened. It runs
// in the background: it is called under the breaker's lock, and a slow or
// unreachable Redis must not hold up requests.
func (g *Gateway) publishTrip(target string) {
	msg, _ := json.Marshal(breakerTrip{Target: target, OpenMS: g.cfg.CircuitBreaker.OpenDuration.Milliseconds(), Replica: g.replica})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := g.rdb.Publish(ctx, breakerChannel, msg).Err(); err != nil {
			g.m.RedisErrors.WithLabelValues("breaker").Inc()
			g.log.Warn("breaker trip not shared", "target", target, "err", err)
		}
	}()
}

// ShareBreakers opens this replica's breaker for a target whenever another
// replica announces that its breaker for that target opened, for as long as
// that one stays open, until ctx is cancelled. It returns at once unless
// circuit_breaker.shared is set. The subscription reconnects on its own if
// Redis goes away; trips announced meanwhile are missed, and each replica
// still trips on its own outcomes.
func (g *Gateway) ShareBreakers(ctx context.Context) {
	if !g.cfg.CircuitBreaker.Shared || g.rdb == nil {
		return
	}
	sub := g.rdb.Subscribe(ctx, breakerChannel)
	defer func() { _ = sub.Close() }()
	msgs := sub.Channel()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-msgs:
			if !ok {
				return
			}
			g.applyTrip(msg.Payload)
		}
	}
}

func (g *Gateway) applyTrip(payload string) {
	var trip breakerTrip
	if err := json.Unmarshal([]byte(payload), &trip); err != nil || trip.Replica == g.replica {
		return
	}
	if t, ok := g.targets[trip.Target]; ok {
		t.breaker.OpenFor(time.Duration(trip.OpenMS) * time.Millisecond)
	}
}
