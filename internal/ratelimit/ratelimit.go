// Package ratelimit enforces requests-per-minute and tokens-per-minute limits
// shared by every gateway replica, using token buckets kept in Redis.
//
// One Lua script checks and decrements all of a request's buckets (key and
// team, RPM and TPM) in a single atomic step, so concurrent requests on
// different replicas cannot both squeeze through the last slot.
package ratelimit

import (
	"context"
	_ "embed"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

//go:embed take.lua
var takeSrc string

//go:embed adjust.lua
var adjustSrc string

// ErrExceedsCapacity means one request costs more than a bucket can ever hold,
// so waiting would not help.
var ErrExceedsCapacity = errors.New("request is larger than the rate limit allows")

// Bucket is one token bucket. Capacity is the per-minute limit and the bucket
// refills at Capacity tokens per minute.
type Bucket struct {
	Key      string
	Capacity float64
	Cost     float64
}

func (b Bucket) refillPerMs() float64 { return b.Capacity / 60_000 }

type Decision struct {
	Allowed    bool
	RetryAfter time.Duration
	Remaining  []int64 // per bucket, when allowed
}

type Limiter struct {
	rdb    redis.Scripter
	take   *redis.Script
	adjust *redis.Script
}

func New(rdb redis.Scripter) *Limiter {
	return &Limiter{rdb: rdb, take: redis.NewScript(takeSrc), adjust: redis.NewScript(adjustSrc)}
}

// Take spends each bucket's Cost if every bucket can afford it, and nothing otherwise.
func (l *Limiter) Take(ctx context.Context, buckets []Bucket) (Decision, error) {
	if len(buckets) == 0 {
		return Decision{Allowed: true}, nil
	}
	keys := make([]string, len(buckets))
	args := make([]any, 0, 3*len(buckets))
	for i, b := range buckets {
		if b.Cost > b.Capacity {
			return Decision{}, ErrExceedsCapacity
		}
		keys[i] = b.Key
		args = append(args, b.Capacity, b.refillPerMs(), b.Cost)
	}
	res, err := l.take.Run(ctx, l.rdb, keys, args...).Int64Slice()
	if err != nil {
		return Decision{}, err
	}
	if res[0] == 0 {
		return Decision{RetryAfter: time.Duration(res[1]) * time.Millisecond}, nil
	}
	return Decision{Allowed: true, Remaining: res[1:]}, nil
}

// Adjust adds delta[i] tokens back to buckets[i] (negative charges more). Used
// to reconcile a token estimate with the real usage after a response.
func (l *Limiter) Adjust(ctx context.Context, buckets []Bucket, delta []float64) error {
	if len(buckets) == 0 {
		return nil
	}
	keys := make([]string, len(buckets))
	args := make([]any, 0, 2*len(buckets))
	for i, b := range buckets {
		keys[i] = b.Key
		args = append(args, b.Capacity, delta[i])
	}
	return l.adjust.Run(ctx, l.rdb, keys, args...).Err()
}
