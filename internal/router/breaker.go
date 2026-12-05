// Package router holds the resilience primitives used when forwarding:
// per-target circuit breakers, a shared retry budget, and jittered backoff.
package router

import (
	"sync"
	"time"

	"github.com/danleong1/llm-gateway/internal/config"
)

type State int

const (
	Closed   State = iota // healthy: all requests pass
	Open                  // failing: requests skip this target
	HalfOpen              // cooling off: a few probe requests test recovery
)

func (s State) String() string {
	return [...]string{"closed", "open", "half_open"}[s]
}

// windowBuckets is how many buckets the failure-rate window is split into: the
// window slides forward one bucket (Window/windowBuckets) at a time.
const windowBuckets = 10

// Breaker stops sending traffic to a target whose recent failure rate is too
// high, so requests fail over immediately instead of each waiting for a timeout.
//
// Closed → Open when, over the last Window, at least MinRequests outcomes were
// recorded and the failure rate reaches FailureRate, or when the last
// ConsecutiveFailures outcomes all failed. Open → HalfOpen after OpenDuration.
// HalfOpen lets HalfOpenProbes requests through: if they all succeed the
// breaker closes, and any failure opens it again.
//
// Every Allow that returns true must be followed by exactly one Record.
type Breaker struct {
	cfg      config.CircuitBreaker
	now      func() time.Time
	onChange func(State)
	onTrip   func() // this breaker opened on its own outcomes, not through OpenFor

	mu          sync.Mutex
	state       State
	buckets     [windowBuckets]bucket
	consecutive int // failures in a row while closed
	openedAt    time.Time
	probes      int // probes let through in this half-open period
	probesOK    int
}

// bucket counts the outcomes recorded in one Window/windowBuckets slice of time.
type bucket struct {
	slot            int64 // which slice: time since the Unix epoch in bucket widths
	total, failures int
}

// NewBreaker returns a closed breaker. onChange is called on every state
// change and onTrip when the breaker opens on its own outcomes; both run under
// the breaker's lock and may be nil.
func NewBreaker(cfg config.CircuitBreaker, onChange func(State), onTrip func()) *Breaker {
	return &Breaker{cfg: cfg, now: time.Now, onChange: onChange, onTrip: onTrip}
}

// OpenFor opens the breaker for d, as another replica's breaker did for the
// same target. A breaker already open for longer is left as it is.
func (b *Breaker) OpenFor(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	openedAt := b.now().Add(d - b.cfg.OpenDuration)
	if b.state == Open && !openedAt.After(b.openedAt) {
		return
	}
	b.set(Open)
	b.openedAt = openedAt
	b.consecutive = 0
}

func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// Allow reports whether a request may be sent to the target now.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case Open:
		if b.now().Sub(b.openedAt) < b.cfg.OpenDuration {
			return false
		}
		b.set(HalfOpen)
		b.probes, b.probesOK = 0, 0
		fallthrough
	case HalfOpen:
		if b.probes >= b.cfg.HalfOpenProbes {
			return false
		}
		b.probes++
		return true
	default:
		return true
	}
}

// Record reports the outcome of a request that Allow let through. ok should be
// true for anything that is not the target's fault (including client errors).
func (b *Breaker) Record(ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	switch b.state {
	case Closed:
		cur := b.bucketAt(now)
		cur.total++
		if ok {
			b.consecutive = 0
		} else {
			cur.failures++
			b.consecutive++
		}
		total, failures := b.window(now)
		if b.consecutive >= b.cfg.ConsecutiveFailures ||
			total >= b.cfg.MinRequests && float64(failures)/float64(total) >= b.cfg.FailureRate {
			b.trip(now)
		}
	case HalfOpen:
		if !ok {
			b.trip(now)
			return
		}
		b.probesOK++
		if b.probesOK >= b.cfg.HalfOpenProbes {
			b.set(Closed)
			b.buckets, b.consecutive = [windowBuckets]bucket{}, 0
		}
	case Open:
		// A slow request that started before the breaker opened; ignore it.
	}
}

// bucketAt returns the bucket for now, emptying it first if it still holds an
// older slice.
func (b *Breaker) bucketAt(now time.Time) *bucket {
	slot := b.slot(now)
	cur := &b.buckets[slot%windowBuckets]
	if cur.slot != slot {
		*cur = bucket{slot: slot}
	}
	return cur
}

// window sums the buckets that fall inside the last Window.
func (b *Breaker) window(now time.Time) (total, failures int) {
	slot := b.slot(now)
	for _, bk := range b.buckets {
		if slot-bk.slot < windowBuckets {
			total += bk.total
			failures += bk.failures
		}
	}
	return total, failures
}

func (b *Breaker) slot(now time.Time) int64 {
	return now.UnixNano() / max(int64(b.cfg.Window/windowBuckets), 1)
}

func (b *Breaker) trip(now time.Time) {
	b.set(Open)
	b.openedAt = now
	b.consecutive = 0
	if b.onTrip != nil {
		b.onTrip()
	}
}

func (b *Breaker) set(s State) {
	if b.state == s {
		return
	}
	b.state = s
	if b.onChange != nil {
		b.onChange(s)
	}
}
