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
	return config.CircuitBreaker{Window: 30 * time.Second, MinRequests: 4, FailureRate: 0.5, ConsecutiveFailures: 100, OpenDuration: 10 * time.Second, HalfOpenProbes: 2}
}

func TestBreakerOpensOnFailureRate(t *testing.T) {
	c := newClock()
	var changes []State
	b := NewBreaker(cfg(), func(s State) { changes = append(changes, s) }, nil)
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
	b := NewBreaker(cfg(), nil, nil)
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

func TestBreakerOldFailuresAgeOut(t *testing.T) {
	c := newClock()
	b := NewBreaker(cfg(), nil, nil)
	b.now = c.now
	for i := 0; i < 3; i++ {
		b.Allow()
		b.Record(false)
	}
	c.advance(31 * time.Second)
	b.Allow()
	b.Record(false)
	if b.State() != Closed {
		t.Fatal("failures older than the window should not count")
	}
}

// The window slides one 3s bucket at a time: one failure recorded in each of
// the 10 buckets leaves the window bucket by bucket, oldest first.
func TestBreakerWindowSlidesBucketByBucket(t *testing.T) {
	c := newClock()
	conf := cfg()
	conf.MinRequests = 100
	b := NewBreaker(conf, nil, nil)
	b.now = c.now
	start := c.t
	for range 10 {
		b.Allow()
		b.Record(false)
		c.advance(3 * time.Second)
	}
	for aged := range 11 {
		now := start.Add(27*time.Second + time.Duration(aged)*3*time.Second)
		if total, failures := b.window(now); total != 10-aged || failures != 10-aged {
			t.Fatalf("%v after the first failure: window has %d outcomes, %d failures; want %d of each", now.Sub(start), total, failures, 10-aged)
		}
	}
}

func TestBreakerOpensOnConsecutiveFailures(t *testing.T) {
	c := newClock()
	conf := cfg()
	conf.MinRequests, conf.ConsecutiveFailures = 1000, 3
	b := NewBreaker(conf, nil, nil)
	b.now = c.now
	for _, ok := range []bool{false, false, true, false, false} {
		b.Allow()
		b.Record(ok)
	}
	if b.State() != Closed {
		t.Fatal("a success should reset the run of failures")
	}
	b.Allow()
	b.Record(false)
	if b.State() != Open {
		t.Fatal("3 failures in a row should open the breaker")
	}
}

func defaultBreakerConfig(t *testing.T) config.CircuitBreaker {
	t.Helper()
	c, err := config.Parse([]byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	return c.CircuitBreaker
}

// A target that hard-fails after 20s of 30% errors trips within a bounded
// number of failures, wherever in the window the outage starts.
func TestBreakerTripsSoonAfterMidWindowOutage(t *testing.T) {
	c := newClock()
	b := NewBreaker(defaultBreakerConfig(t), nil, nil)
	b.now = c.now
	for i := range 400 {
		b.Allow()
		b.Record(i%10 >= 3)
		c.advance(50 * time.Millisecond)
	}
	if b.State() != Closed {
		t.Fatal("30% errors should not open the breaker")
	}
	failures := 0
	for b.State() == Closed && failures < 1000 {
		b.Allow()
		b.Record(false)
		failures++
		c.advance(50 * time.Millisecond)
	}
	if failures > 20 {
		t.Errorf("breaker opened after %d failures of a hard-down target, want at most 20", failures)
	}
}

// At a steady 30% error rate the breaker never judges a target on only the few
// outcomes after a window boundary, even when failures arrive in runs.
func TestBreakerNoFalseTripAtSteadyErrorRate(t *testing.T) {
	c := newClock()
	b := NewBreaker(defaultBreakerConfig(t), nil, nil)
	b.now = c.now
	for range 25 {
		b.Allow()
		b.Record(true)
		c.advance(50 * time.Millisecond)
	}
	// Blocks of 14 successes then 6 failures, phased so that a run of failures
	// starts just after the first 30s.
	for k := range 2400 {
		b.Allow()
		b.Record((k+18)%20 < 14)
		if b.State() != Closed {
			t.Fatalf("breaker opened at a steady 30%% error rate after %v", time.Duration(k+26)*50*time.Millisecond)
		}
		c.advance(50 * time.Millisecond)
	}
}

func TestBreakerOpenForAnotherReplica(t *testing.T) {
	c := newClock()
	trips := 0
	b := NewBreaker(cfg(), nil, func() { trips++ })
	b.now = c.now
	b.OpenFor(5 * time.Second)
	b.OpenFor(time.Second) // shorter than what is left: ignored
	if b.State() != Open || b.Allow() {
		t.Fatal("OpenFor should open the breaker")
	}
	c.advance(5 * time.Second)
	if !b.Allow() || b.State() != HalfOpen {
		t.Fatal("the breaker should half-open after the 5s it was opened for, not open_duration")
	}
	b.Record(false)
	if trips != 1 {
		t.Errorf("onTrip called %d times, want 1: for the failed probe, not for OpenFor", trips)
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

func TestLatencyMovingAverage(t *testing.T) {
	l := NewLatency()
	if _, ok := l.Average(false); ok {
		t.Fatal("no average before the first sample")
	}
	l.Observe(false, 100*time.Millisecond)
	l.Observe(false, 200*time.Millisecond)
	if avg, ok := l.Average(false); !ok || avg != 120*time.Millisecond {
		t.Errorf("average = %v, %v; want 120ms (100ms moved a fifth of the way to 200ms)", avg, ok)
	}
	if _, ok := l.Average(true); ok {
		t.Error("non-streaming samples must not count for streams")
	}
}

func TestLatencyExploresUnmeasuredAndStaleTargetsOnce(t *testing.T) {
	c := newClock()
	l := NewLatency()
	l.now = c.now
	if !l.Explore(false) {
		t.Fatal("a target with no sample should be explored")
	}
	if l.Explore(false) {
		t.Fatal("only one request should explore it at a time")
	}
	l.Observe(false, time.Second)
	c.advance(29 * time.Second)
	if l.Explore(false) {
		t.Fatal("a recent sample needs no exploration")
	}
	c.advance(time.Second)
	if !l.Explore(false) {
		t.Fatal("a 30s-old sample should be explored again")
	}
	if l.Explore(false) {
		t.Fatal("the stale target was already claimed")
	}
	if !l.Explore(true) {
		t.Fatal("streams are explored separately")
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
