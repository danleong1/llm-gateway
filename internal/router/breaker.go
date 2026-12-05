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

// Breaker stops sending traffic to a target whose recent failure rate is too
// high, so requests fail over immediately instead of each waiting for a timeout.
//
// Closed → Open when, within a window of at least MinRequests requests, the
// failure rate reaches FailureRate. Open → HalfOpen after OpenDuration.
// HalfOpen lets HalfOpenProbes requests through: if they all succeed the
// breaker closes, and any failure opens it again.
//
// Every Allow that returns true must be followed by exactly one Record.
type Breaker struct {
	cfg      config.CircuitBreaker
	now      func() time.Time
	onChange func(State)

	mu          sync.Mutex
	state       State
	windowStart time.Time
	total       int
	failures    int
	openedAt    time.Time
	probes      int // probes let through in this half-open period
	probesOK    int
}

func NewBreaker(cfg config.CircuitBreaker, onChange func(State)) *Breaker {
	return &Breaker{cfg: cfg, now: time.Now, onChange: onChange}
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
		if now.Sub(b.windowStart) > b.cfg.Window {
			b.windowStart, b.total, b.failures = now, 0, 0
		}
		b.total++
		if !ok {
			b.failures++
		}
		if b.total >= b.cfg.MinRequests && float64(b.failures)/float64(b.total) >= b.cfg.FailureRate {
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
			b.windowStart, b.total, b.failures = now, 0, 0
		}
	case Open:
		// A slow request that started before the breaker opened; ignore it.
	}
}

func (b *Breaker) trip(now time.Time) {
	b.set(Open)
	b.openedAt = now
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
