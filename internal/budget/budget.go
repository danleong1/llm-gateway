// Package budget enforces monthly spend limits per team.
//
// It uses reserve-then-settle accounting, like a card authorization hold:
// before a request is forwarded, its worst-case cost is reserved; afterwards the
// reservation is released and the real cost is added to spend. A request is
// admitted only if spent + reserved + its estimate fits under the limit, so
// concurrent requests cannot collectively overspend.
//
// Money is int64 micro-dollars (1 USD = 1_000_000) to avoid float drift.
package budget

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

var ErrExceeded = errors.New("budget exceeded")

const reserveSrc = `
-- KEYS[1] budget hash; ARGV: limit, estimate, ttl_seconds
local limit = tonumber(ARGV[1])
local est = tonumber(ARGV[2])
local spent = tonumber(redis.call('HGET', KEYS[1], 'spent') or '0')
local reserved = tonumber(redis.call('HGET', KEYS[1], 'reserved') or '0')
if limit > 0 and spent + reserved + est > limit then
  return {0, spent, reserved}
end
redis.call('HINCRBY', KEYS[1], 'reserved', est)
redis.call('EXPIRE', KEYS[1], ARGV[3])
return {1, spent, reserved + est}
`

const settleSrc = `
-- KEYS[1] budget hash; ARGV: reserved_estimate, actual_cost
redis.call('HINCRBY', KEYS[1], 'reserved', -tonumber(ARGV[1]))
return redis.call('HINCRBY', KEYS[1], 'spent', tonumber(ARGV[2]))
`

// Monthly keeps one budget hash per team per calendar month (UTC).
type Monthly struct {
	rdb     redis.Scripter
	reserve *redis.Script
	settle  *redis.Script
	now     func() time.Time
}

func NewMonthly(rdb redis.Scripter) *Monthly {
	return &Monthly{rdb: rdb, reserve: redis.NewScript(reserveSrc), settle: redis.NewScript(settleSrc), now: time.Now}
}

// State is a team's month-to-date position, in micro-dollars.
type State struct {
	Spent, Reserved, Limit int64
}

// Used is the fraction of the limit that is spent or reserved (0 when unlimited).
func (s State) Used() float64 {
	if s.Limit <= 0 {
		return 0
	}
	return float64(s.Spent+s.Reserved) / float64(s.Limit)
}

// Reservation must be passed to Settle exactly once.
type Reservation struct {
	key      string
	Estimate int64
}

func (m *Monthly) key(team string) string {
	return fmt.Sprintf("budget:{%s}:%s", team, m.now().UTC().Format("2006-01"))
}

// Reserve holds est micro-dollars against the team's budget. A limit of 0 means
// unlimited: spend is still tracked. It returns ErrExceeded when the hold does
// not fit.
func (m *Monthly) Reserve(ctx context.Context, team string, limit, est int64) (*Reservation, State, error) {
	key := m.key(team)
	const ttl = 40 * 24 * 60 * 60 // keep a month's totals a little past month end
	res, err := m.reserve.Run(ctx, m.rdb, []string{key}, limit, est, ttl).Int64Slice()
	if err != nil {
		return nil, State{}, err
	}
	st := State{Spent: res[1], Reserved: res[2], Limit: limit}
	if res[0] == 0 {
		return nil, st, ErrExceeded
	}
	return &Reservation{key: key, Estimate: est}, st, nil
}

// Settle releases the hold and records the actual cost.
func (m *Monthly) Settle(ctx context.Context, r *Reservation, actual int64) error {
	return m.settle.Run(ctx, m.rdb, []string{r.key}, r.Estimate, actual).Err()
}
