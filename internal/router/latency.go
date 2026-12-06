package router

import (
	"sync"
	"time"
)

const (
	latencyWeight = 0.2              // share of the moving average a new sample replaces
	latencyStale  = 30 * time.Second // an average this old is measured again
)

// Latency keeps an exponentially weighted moving average of a target's
// successful attempt latency for the least_latency strategy: to the first token
// for streams and to the full response otherwise, kept apart because they are
// not comparable.
//
// A target with no sample, or none for latencyStale, is due an exploration:
// Explore hands it to one request, so a target that was slow once is measured
// again instead of being avoided forever.
type Latency struct {
	now func() time.Time

	mu    sync.Mutex
	kinds [2]latencyAverage // [0] non-streaming, [1] streaming
}

type latencyAverage struct {
	avg     time.Duration
	sampled bool
	fresh   time.Time // last sample or exploration
}

func NewLatency() *Latency {
	return &Latency{now: time.Now}
}

// Observe records the latency of a successful attempt.
func (l *Latency) Observe(stream bool, d time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := &l.kinds[kind(stream)]
	if k.sampled {
		k.avg += time.Duration(latencyWeight * float64(d-k.avg))
	} else {
		k.avg, k.sampled = d, true
	}
	k.fresh = l.now()
}

// Explore reports whether the target is due an exploration and, if so, claims
// it, so concurrent requests do not all explore the same target.
func (l *Latency) Explore(stream bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := &l.kinds[kind(stream)]
	now := l.now()
	if !k.fresh.IsZero() && now.Sub(k.fresh) < latencyStale {
		return false
	}
	k.fresh = now
	return true
}

// Average returns the moving average; ok is false before the first sample.
func (l *Latency) Average(stream bool) (avg time.Duration, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := l.kinds[kind(stream)]
	return k.avg, k.sampled
}

func kind(stream bool) int {
	if stream {
		return 1
	}
	return 0
}
