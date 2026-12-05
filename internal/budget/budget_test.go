package budget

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

func setup(t *testing.T) (*Monthly, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	m := NewMonthly(rdb)
	m.now = func() time.Time { return time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC) }
	return m, mr
}

func TestReserveSettle(t *testing.T) {
	m, mr := setup(t)
	ctx := context.Background()

	r, st, err := m.Reserve(ctx, "search", 1000, 600)
	if err != nil || st.Reserved != 600 {
		t.Fatalf("reserve: %v %+v", err, st)
	}
	// A second 600 hold would overcommit the 1000 limit.
	if _, _, err := m.Reserve(ctx, "search", 1000, 600); !errors.Is(err, ErrExceeded) {
		t.Fatalf("want ErrExceeded, got %v", err)
	}
	// Actual cost was 150: the hold is released and only 150 is spent.
	if err := m.Settle(ctx, r, 150); err != nil {
		t.Fatal(err)
	}
	if got := mr.HGet("budget:{search}:2026-12", "spent"); got != "150" {
		t.Errorf("spent = %s", got)
	}
	if got := mr.HGet("budget:{search}:2026-12", "reserved"); got != "0" {
		t.Errorf("reserved = %s", got)
	}
	if _, _, err := m.Reserve(ctx, "search", 1000, 600); err != nil {
		t.Errorf("should fit after settle: %v", err)
	}
}

func TestUnlimitedStillTracksSpend(t *testing.T) {
	m, mr := setup(t)
	r, _, err := m.Reserve(context.Background(), "t", 0, 1_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	_ = m.Settle(context.Background(), r, 42)
	if got := mr.HGet("budget:{t}:2026-12", "spent"); got != "42" {
		t.Errorf("spent = %s", got)
	}
}

// 100 concurrent requests each reserving 30 against a limit of 1000: at most 33
// can be admitted, never 34.
func TestConcurrentReservationsNeverOvercommit(t *testing.T) {
	m, _ := setup(t)
	var ok atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := m.Reserve(context.Background(), "t", 1000, 30); err == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 33 {
		t.Fatalf("admitted %d, want 33", ok.Load())
	}
}
