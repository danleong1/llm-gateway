package ratelimit

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func setup(t *testing.T) (*Limiter, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	mr.SetTime(time.Unix(1_700_000_000, 0))
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return New(rdb), mr
}

func TestTakeUntilEmptyThenRefill(t *testing.T) {
	l, mr := setup(t)
	ctx := context.Background()
	b := []Bucket{{Key: "rl:{t}:rpm", Capacity: 3, Cost: 1}}

	for i := 0; i < 3; i++ {
		d, err := l.Take(ctx, b)
		if err != nil || !d.Allowed {
			t.Fatalf("request %d: allowed=%v err=%v", i, d.Allowed, err)
		}
	}
	d, _ := l.Take(ctx, b)
	if d.Allowed {
		t.Fatal("4th request should be limited")
	}
	// 3 per minute = one token every 20s.
	if d.RetryAfter != 20*time.Second {
		t.Errorf("RetryAfter = %v, want 20s", d.RetryAfter)
	}

	mr.SetTime(time.Unix(1_700_000_020, 0))
	if d, _ := l.Take(ctx, b); !d.Allowed {
		t.Error("should be allowed after refill")
	}
}

func TestAllOrNothing(t *testing.T) {
	l, _ := setup(t)
	ctx := context.Background()
	rpm := Bucket{Key: "rl:{t}:rpm", Capacity: 100, Cost: 1}
	tpm := Bucket{Key: "rl:{t}:tpm", Capacity: 1000, Cost: 800}

	if d, _ := l.Take(ctx, []Bucket{rpm, tpm}); !d.Allowed || d.Remaining[0] != 99 || d.Remaining[1] != 200 {
		t.Fatalf("first take: %+v", d)
	}
	// TPM can't afford another 800, so RPM must not be charged either.
	if d, _ := l.Take(ctx, []Bucket{rpm, tpm}); d.Allowed {
		t.Fatal("second take should be refused by TPM")
	}
	tpm.Cost = 1
	if d, _ := l.Take(ctx, []Bucket{rpm, tpm}); d.Remaining[0] != 98 {
		t.Errorf("RPM was charged for a refused request: remaining %d, want 98", d.Remaining[0])
	}
}

func TestAdjustRefundsAndCharges(t *testing.T) {
	l, _ := setup(t)
	ctx := context.Background()
	tpm := Bucket{Key: "rl:{t}:tpm", Capacity: 1000, Cost: 600}
	_, _ = l.Take(ctx, []Bucket{tpm}) // 400 left

	// Estimated 600 but only used 100: refund 500.
	if err := l.Adjust(ctx, []Bucket{tpm}, []float64{500}); err != nil {
		t.Fatal(err)
	}
	tpm.Cost = 900
	if d, _ := l.Take(ctx, []Bucket{tpm}); !d.Allowed {
		t.Fatal("refund should have made room for 900")
	}
	// Under-estimate by 300: level goes negative and blocks the next request.
	_ = l.Adjust(ctx, []Bucket{tpm}, []float64{-300})
	tpm.Cost = 1
	if d, _ := l.Take(ctx, []Bucket{tpm}); d.Allowed {
		t.Error("bucket in debt should refuse")
	}
}

func TestCostAboveCapacity(t *testing.T) {
	l, _ := setup(t)
	_, err := l.Take(context.Background(), []Bucket{{Key: "k", Capacity: 10, Cost: 11}})
	if !errors.Is(err, ErrExceedsCapacity) {
		t.Fatalf("err = %v", err)
	}
}

// Many goroutines (standing in for gateway replicas) race for 50 slots.
func TestConcurrentTakersNeverOverAdmit(t *testing.T) {
	l, _ := setup(t)
	b := []Bucket{{Key: "rl:{t}:rpm", Capacity: 50, Cost: 1}}
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if d, err := l.Take(context.Background(), b); err == nil && d.Allowed {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 50 {
		t.Fatalf("allowed %d requests, want exactly 50", allowed.Load())
	}
}
