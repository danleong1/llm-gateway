package budget

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// redisStart is the time the Lua scripts read with TIME, unless a test moves it.
var redisStart = time.Unix(1_800_000_000, 0)

func setup(t *testing.T) (*Monthly, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	mr.SetTime(redisStart)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	m := NewMonthly(rdb, time.Minute)
	m.now = func() time.Time { return time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC) }
	return m, mr
}

const month = "budget:{search}:2026-12"

func TestReserveSettle(t *testing.T) {
	m, mr := setup(t)
	ctx := context.Background()

	r, st, err := m.Reserve(ctx, "search", "req-1", 1000, 600)
	if err != nil || st.Reserved != 600 {
		t.Fatalf("reserve: %v %+v", err, st)
	}
	// A second 600 hold would overcommit the 1000 limit.
	if _, _, err := m.Reserve(ctx, "search", "req-2", 1000, 600); !errors.Is(err, ErrExceeded) {
		t.Fatalf("want ErrExceeded, got %v", err)
	}
	// Actual cost was 150: the hold is released and only 150 is spent.
	if err := m.Settle(ctx, r, 150); err != nil {
		t.Fatal(err)
	}
	if got := mr.HGet(month, "spent"); got != "150" {
		t.Errorf("spent = %s", got)
	}
	if got := mr.HGet(month, "reserved"); got != "0" {
		t.Errorf("reserved = %s", got)
	}
	if _, _, err := m.Reserve(ctx, "search", "req-3", 1000, 600); err != nil {
		t.Errorf("should fit after settle: %v", err)
	}
}

func TestUnlimitedStillTracksSpend(t *testing.T) {
	m, mr := setup(t)
	r, _, err := m.Reserve(context.Background(), "t", "req-1", 0, 1_000_000_000)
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
			if _, _, err := m.Reserve(context.Background(), "t", strconv.Itoa(i), 1000, 30); err == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 33 {
		t.Fatalf("admitted %d, want 33", ok.Load())
	}
}

func TestExpiredHoldIsReleasedBySweep(t *testing.T) {
	m, mr := setup(t)
	ctx := context.Background()
	if _, _, err := m.Reserve(ctx, "search", "orphan", 1000, 600); err != nil {
		t.Fatal(err)
	}

	mr.SetTime(redisStart.Add(59 * time.Second))
	if swept, err := m.Sweep(ctx, "search"); err != nil || swept != (Swept{}) {
		t.Fatalf("sweep before expiry: %+v %v", swept, err)
	}
	mr.SetTime(redisStart.Add(61 * time.Second))
	swept, err := m.Sweep(ctx, "search")
	if err != nil || swept != (Swept{Holds: 1, Micros: 600}) {
		t.Fatalf("sweep after expiry: %+v %v", swept, err)
	}
	if got := mr.HGet(month, "reserved"); got != "0" {
		t.Errorf("reserved = %s, want 0", got)
	}
	if mr.Exists(month+":holds") || mr.Exists(month+":hold_amounts") {
		t.Error("hold records left after the sweep")
	}
	if _, _, err := m.Reserve(ctx, "search", "next", 1000, 1000); err != nil {
		t.Errorf("the released amount should be available again: %v", err)
	}
}

func TestSettleBeforeExpiryRemovesHold(t *testing.T) {
	m, mr := setup(t)
	ctx := context.Background()
	r, _, err := m.Reserve(ctx, "search", "req-1", 1000, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Settle(ctx, r, 150); err != nil {
		t.Fatal(err)
	}
	if mr.Exists(month+":holds") || mr.Exists(month+":hold_amounts") {
		t.Error("settle left the hold recorded")
	}
	mr.SetTime(redisStart.Add(time.Hour))
	if swept, err := m.Sweep(ctx, "search"); err != nil || swept != (Swept{}) {
		t.Fatalf("a settled hold was swept: %+v %v", swept, err)
	}
	if got := mr.HGet(month, "reserved"); got != "0" {
		t.Errorf("reserved = %s, want 0", got)
	}
	if got := mr.HGet(month, "spent"); got != "150" {
		t.Errorf("spent = %s, want 150", got)
	}
}

// A request that outlives its hold settles after the sweep: its cost is still
// recorded once, but its hold must not be released a second time.
func TestSettleAfterSweepDoesNotDoubleRelease(t *testing.T) {
	m, mr := setup(t)
	ctx := context.Background()
	slow, _, err := m.Reserve(ctx, "search", "slow", 1000, 600)
	if err != nil {
		t.Fatal(err)
	}
	mr.SetTime(redisStart.Add(30 * time.Second))
	live, _, err := m.Reserve(ctx, "search", "live", 1000, 300)
	if err != nil {
		t.Fatal(err)
	}
	mr.SetTime(redisStart.Add(61 * time.Second))
	if swept, err := m.Sweep(ctx, "search"); err != nil || swept != (Swept{Holds: 1, Micros: 600}) {
		t.Fatalf("sweep: %+v %v", swept, err)
	}

	if err := m.Settle(ctx, slow, 100); err != nil {
		t.Fatal(err)
	}
	if got := mr.HGet(month, "reserved"); got != "300" {
		t.Errorf("reserved = %s after the late settle, want 300 (the live hold only)", got)
	}
	if got := mr.HGet(month, "spent"); got != "100" {
		t.Errorf("spent = %s, want 100", got)
	}
	if err := m.Settle(ctx, live, 50); err != nil {
		t.Fatal(err)
	}
	if got := mr.HGet(month, "reserved"); got != "0" {
		t.Errorf("reserved = %s, want 0", got)
	}
}

func TestSweepOnlyReleasesExpiredHolds(t *testing.T) {
	m, mr := setup(t)
	ctx := context.Background()
	for i, offset := range []time.Duration{0, 10 * time.Second, 50 * time.Second} {
		mr.SetTime(redisStart.Add(offset))
		if _, _, err := m.Reserve(ctx, "search", fmt.Sprint("req-", i), 0, int64(100*(i+1))); err != nil {
			t.Fatal(err)
		}
	}
	// At +75s the holds taken at 0s and 10s have expired; the one from 50s has not.
	mr.SetTime(redisStart.Add(75 * time.Second))
	swept, err := m.Sweep(ctx, "search")
	if err != nil || swept != (Swept{Holds: 2, Micros: 300}) {
		t.Fatalf("sweep: %+v %v", swept, err)
	}
	if got := mr.HGet(month, "reserved"); got != "300" {
		t.Errorf("reserved = %s, want 300", got)
	}
	if members, _ := mr.ZMembers(month + ":holds"); len(members) != 1 || members[0] != "req-2" {
		t.Errorf("holds left = %v, want [req-2]", members)
	}
}

func TestSweepCoversPreviousMonth(t *testing.T) {
	m, mr := setup(t)
	ctx := context.Background()
	m.now = func() time.Time { return time.Date(2026, 11, 30, 23, 59, 50, 0, time.UTC) }
	if _, _, err := m.Reserve(ctx, "search", "late", 0, 600); err != nil {
		t.Fatal(err)
	}
	m.now = func() time.Time { return time.Date(2026, 12, 1, 0, 1, 0, 0, time.UTC) }
	mr.SetTime(redisStart.Add(2 * time.Minute))
	if swept, err := m.Sweep(ctx, "search"); err != nil || swept != (Swept{Holds: 1, Micros: 600}) {
		t.Fatalf("sweep: %+v %v", swept, err)
	}
	if got := mr.HGet("budget:{search}:2026-11", "reserved"); got != "0" {
		t.Errorf("November reserved = %s, want 0", got)
	}
}

// Reserves, settles and sweeps race while Redis time moves forward. However
// they interleave, reserved never goes below zero and ends at exactly zero.
func TestConcurrentReservesAndSweepsNeverGoNegative(t *testing.T) {
	m, mr := setup(t)
	ctx := context.Background()
	var clock atomic.Int64
	var wg sync.WaitGroup
	var spent atomic.Int64
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, _, err := m.Reserve(ctx, "search", strconv.Itoa(i), 0, 100)
			if err != nil {
				t.Error(err)
				return
			}
			if i%2 == 0 { // the other half are orphans
				time.Sleep(time.Duration(rand.IntN(3)) * time.Millisecond)
				if err := m.Settle(ctx, r, 10); err != nil {
					t.Error(err)
				}
				spent.Add(10)
			}
		}()
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				mr.SetTime(redisStart.Add(time.Duration(clock.Add(2)) * time.Second))
				if _, err := m.Sweep(ctx, "search"); err != nil {
					t.Error(err)
				}
				if v, _ := strconv.Atoi(mr.HGet(month, "reserved")); v < 0 {
					t.Errorf("reserved went negative: %d", v)
				}
			}
		}()
	}
	wg.Wait()

	mr.SetTime(redisStart.Add(time.Hour))
	if _, err := m.Sweep(ctx, "search"); err != nil {
		t.Fatal(err)
	}
	if got := mr.HGet(month, "reserved"); got != "0" {
		t.Errorf("reserved = %s, want 0", got)
	}
	if got := mr.HGet(month, "spent"); got != strconv.FormatInt(spent.Load(), 10) {
		t.Errorf("spent = %s, want %d", got, spent.Load())
	}
}
