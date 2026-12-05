// Package budget enforces monthly spend limits per team.
//
// It uses reserve-then-settle accounting, like a card authorization hold:
// before a request is forwarded, its worst-case cost is reserved; afterwards the
// reservation is released and the real cost is added to spend. A request is
// admitted only if spent + reserved + its estimate fits under the limit, so
// concurrent requests cannot collectively overspend.
//
// Every hold expires: if the replica serving a request dies before settling,
// Sweep releases the hold once its TTL has passed.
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
-- KEYS[1] budget hash, KEYS[2] hold expiries (zset), KEYS[3] hold amounts (hash)
-- ARGV: limit, estimate, ttl_seconds, hold_id, hold_ttl_ms
local limit = tonumber(ARGV[1])
local est = tonumber(ARGV[2])
local spent = tonumber(redis.call('HGET', KEYS[1], 'spent') or '0')
local reserved = tonumber(redis.call('HGET', KEYS[1], 'reserved') or '0')
if limit > 0 and spent + reserved + est > limit then
  return {0, spent, reserved}
end
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
redis.call('HINCRBY', KEYS[1], 'reserved', est)
redis.call('ZADD', KEYS[2], now + tonumber(ARGV[5]), ARGV[4])
redis.call('HSET', KEYS[3], ARGV[4], ARGV[2])
for i = 1, 3 do
  redis.call('EXPIRE', KEYS[i], ARGV[3])
end
return {1, spent, reserved + est}
`

// settleSrc releases the hold only while it is still recorded: a hold the
// sweeper already released must not be subtracted from reserved twice.
const settleSrc = `
-- KEYS: as reserveSrc; ARGV: hold_id, actual_cost
if redis.call('ZREM', KEYS[2], ARGV[1]) == 1 then
  local est = tonumber(redis.call('HGET', KEYS[3], ARGV[1]) or '0')
  redis.call('HDEL', KEYS[3], ARGV[1])
  redis.call('HINCRBY', KEYS[1], 'reserved', -est)
end
return redis.call('HINCRBY', KEYS[1], 'spent', tonumber(ARGV[2]))
`

const sweepSrc = `
-- KEYS: as reserveSrc; ARGV: max_holds
-- Releases holds whose expiry, in Redis server time, has passed.
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local expired = redis.call('ZRANGEBYSCORE', KEYS[2], '-inf', now, 'LIMIT', 0, tonumber(ARGV[1]))
local released = 0
for _, id in ipairs(expired) do
  released = released + tonumber(redis.call('HGET', KEYS[3], id) or '0')
  redis.call('ZREM', KEYS[2], id)
  redis.call('HDEL', KEYS[3], id)
end
if released > 0 then
  redis.call('HINCRBY', KEYS[1], 'reserved', -released)
end
return {#expired, released}
`

// reconcileSrc raises spent to the ledger's sum and never lowers it: spend
// Redis has recorded but the ledger has not yet written must not be lost.
const reconcileSrc = `
-- KEYS[1] budget hash; ARGV: ledger_spent, ttl_seconds
local ledger = tonumber(ARGV[1])
local spent = tonumber(redis.call('HGET', KEYS[1], 'spent') or '0')
if ledger > spent then
  redis.call('HSET', KEYS[1], 'spent', ledger)
  redis.call('EXPIRE', KEYS[1], ARGV[2])
  return {spent, ledger}
end
return {spent, spent}
`

// sweepBatch bounds how long one sweep script blocks Redis; any remaining
// expired holds are released by the next sweep.
const sweepBatch = 1000

// monthTTL keeps a month's totals a little past month end.
const monthTTL = 40 * 24 * 60 * 60

// Monthly keeps one budget hash per team per calendar month (UTC).
type Monthly struct {
	rdb       redis.Scripter
	reserve   *redis.Script
	settle    *redis.Script
	sweep     *redis.Script
	reconcile *redis.Script
	holdTTL   time.Duration
	now       func() time.Time
}

// NewMonthly returns budgets whose holds expire holdTTL after Reserve unless
// settled first. holdTTL must exceed the longest a request can run.
func NewMonthly(rdb redis.Scripter, holdTTL time.Duration) *Monthly {
	return &Monthly{
		rdb:       rdb,
		reserve:   redis.NewScript(reserveSrc),
		settle:    redis.NewScript(settleSrc),
		sweep:     redis.NewScript(sweepSrc),
		reconcile: redis.NewScript(reconcileSrc),
		holdTTL:   holdTTL,
		now:       time.Now,
	}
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
	keys   []string
	holdID string
}

// keys returns the team's budget hash for the month containing t, then its
// hold expiries and hold amounts.
func keys(team string, t time.Time) []string {
	month := fmt.Sprintf("budget:{%s}:%s", team, t.UTC().Format("2006-01"))
	return []string{month, month + ":holds", month + ":hold_amounts"}
}

// Reserve holds est micro-dollars against the team's budget under holdID,
// which must be unique per request. A limit of 0 means unlimited: spend is
// still tracked. It returns ErrExceeded when the hold does not fit.
func (m *Monthly) Reserve(ctx context.Context, team, holdID string, limit, est int64) (*Reservation, State, error) {
	ks := keys(team, m.now())
	res, err := m.reserve.Run(ctx, m.rdb, ks, limit, est, monthTTL, holdID, m.holdTTL.Milliseconds()).Int64Slice()
	if err != nil {
		return nil, State{}, err
	}
	st := State{Spent: res[1], Reserved: res[2], Limit: limit}
	if res[0] == 0 {
		return nil, st, ErrExceeded
	}
	return &Reservation{keys: ks, holdID: holdID}, st, nil
}

// Settle releases the hold and records the actual cost. If the hold expired
// and was swept first, only the cost is recorded.
func (m *Monthly) Settle(ctx context.Context, r *Reservation, actual int64) error {
	return m.settle.Run(ctx, m.rdb, r.keys, r.holdID, actual).Err()
}

// Swept is what one Sweep released.
type Swept struct {
	Holds  int64
	Micros int64
}

// Sweep releases the team's expired holds. It covers the current and the
// previous month, so a hold taken just before a month boundary is not missed.
func (m *Monthly) Sweep(ctx context.Context, team string) (Swept, error) {
	now := m.now().UTC()
	previousMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Add(-time.Hour)
	var swept Swept
	for _, month := range []time.Time{now, previousMonth} {
		res, err := m.sweep.Run(ctx, m.rdb, keys(team, month), sweepBatch).Int64Slice()
		if err != nil {
			return swept, err
		}
		swept.Holds += res[0]
		swept.Micros += res[1]
	}
	return swept, nil
}

// Reconciled is a team's month spend in Redis before and after Reconcile.
type Reconciled struct {
	Before, After int64
}

// Reconcile raises the team's spent for the month containing month to
// ledgerSpent, the ledger's sum for that month, if Redis has less: Redis lost
// spend (a restart without persistence, an expired key) that the ledger kept.
// It never lowers spent, because the ledger lags Redis by the rows still
// queued for it.
func (m *Monthly) Reconcile(ctx context.Context, team string, month time.Time, ledgerSpent int64) (Reconciled, error) {
	res, err := m.reconcile.Run(ctx, m.rdb, keys(team, month)[:1], ledgerSpent, monthTTL).Int64Slice()
	if err != nil {
		return Reconciled{}, err
	}
	return Reconciled{Before: res[0], After: res[1]}, nil
}
