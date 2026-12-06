package router

import (
	"testing"
	"time"

	"github.com/danleong1/llm-gateway/internal/config"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }
func newClock() *clock                   { return &clock{t: time.Unix(1_700_000_000, 0)} }
func cfg() config.CircuitBreaker {
	return config.CircuitBreaker{Window: 30 * time.Second, MinRequests: 4, FailureRate: 0.5, OpenDuration: 10 * time.Second, HalfOpenProbes: 2}
}

func TestBreakerOpensOnFailureRate(t *testing.T) {
	c := newClock()
	var changes []State
	b := NewBreaker(cfg(), func(s State) { changes = append(changes, s) })
	b.now = c.now

	// 1 failure in 3 requests: below MinRequests, stays closed.
	for _, ok := range []bool{true, false, true} {
		b.Allow()
		b.Record(ok)
	}
	if b.State() != Closed {
		t.Fatal("should stay closed below MinRequests")
	}
	// 4th request fails: 2/4 = 50% → open.
	b.Allow()
	b.Record(false)
	if b.State() != Open || b.Allow() {
		t.Fatal("should be open and refuse requests")
	}

	// After OpenDuration: half-open, exactly HalfOpenProbes probes allowed.
	c.advance(10 * time.Second)
	if !b.Allow() {
		t.Fatal("half-open should allow the 1st of 2 probes")
	}
	if !b.Allow() {
		t.Fatal("half-open should allow the 2nd of 2 probes")
	}
	if b.Allow() {
		t.Fatal("half-open should refuse a 3rd probe")
	}
	b.Record(true)
	b.Record(true)
	if b.State() != Closed {
		t.Fatalf("successful probes should close the breaker, got %v", b.State())
	}
	if want := []State{Open, HalfOpen, Closed}; len(changes) != 3 || changes[0] != want[0] || changes[1] != want[1] || changes[2] != want[2] {
		t.Errorf("state changes = %v", changes)
	}
}

func TestBreakerFailedProbeReopens(t *testing.T) {
	c := newClock()
	b := NewBreaker(cfg(), nil)
	b.now = c.now
	for i := 0; i < 4; i++ {
		b.Allow()
		b.Record(false)
	}
	c.advance(10 * time.Second)
	b.Allow()
	b.Record(false)
	if b.State() != Open || b.Allow() {
		t.Fatal("a failed probe should reopen the breaker")
	}
}

func TestBreakerWindowResets(t *testing.T) {
	c := newClock()
	b := NewBreaker(cfg(), nil)
	b.now = c.now
	for i := 0; i < 3; i++ {
		b.Allow()
		b.Record(false)
	}
	c.advance(31 * time.Second) // old failures age out
	b.Allow()
	b.Record(false)
	if b.State() != Closed {
		t.Fatal("failures from an expired window should not count")
	}
}

func TestRetryBudget(t *testing.T) {
	r := NewRetryBudget(0.5, 2)
	if !r.TryRetry() {
		t.Fatal("1st retry of the burst of 2 should be allowed")
	}
	if !r.TryRetry() {
		t.Fatal("2nd retry of the burst of 2 should be allowed")
	}
	if r.TryRetry() {
		t.Fatal("3rd retry should be refused: the burst is spent")
	}
	r.OnRequest()
	if r.TryRetry() {
		t.Fatal("half a token is not enough")
	}
	r.OnRequest()
	if !r.TryRetry() {
		t.Fatal("two requests at ratio 0.5 earn one retry")
	}
}

func TestBackoffBounds(t *testing.T) {
	for n := 1; n <= 40; n++ {
		d := Backoff(n, 100*time.Millisecond, 2*time.Second)
		ceiling := min(2*time.Second, 100*time.Millisecond<<min(n-1, 30))
		if d < 0 || d > ceiling {
			t.Fatalf("Backoff(%d) = %v, want within [0, %v]", n, d, ceiling)
		}
	}
}
