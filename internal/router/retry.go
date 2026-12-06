package router

import (
	"math/rand/v2"
	"sync"
	"time"
)

// RetryBudget caps retries to a fraction of request volume. Without it, a
// provider outage turns every request into MaxAttempts requests and the
// surviving providers get hit by a retry storm.
//
// Each request deposits ratio tokens (up to a cap of burst); each retry
// withdraws one. With ratio 0.2, sustained retries are limited to 20% of
// traffic, while a burst of up to `burst` retries is always available.
type RetryBudget struct {
	mu     sync.Mutex
	tokens float64
	ratio  float64
	burst  float64
}

func NewRetryBudget(ratio float64, burst int) *RetryBudget {
	return &RetryBudget{tokens: float64(burst), ratio: ratio, burst: float64(burst)}
}

// OnRequest is called once per incoming request.
func (r *RetryBudget) OnRequest() {
	r.mu.Lock()
	r.tokens = min(r.burst, r.tokens+r.ratio)
	r.mu.Unlock()
}

// TryRetry spends one retry if the budget allows it.
func (r *RetryBudget) TryRetry() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tokens < 1 {
		return false
	}
	r.tokens--
	return true
}

// Refund returns a retry that ended up not being sent.
func (r *RetryBudget) Refund() {
	r.mu.Lock()
	r.tokens = min(r.burst, r.tokens+1)
	r.mu.Unlock()
}

// Backoff returns a "full jitter" delay for the nth retry (n starts at 1): a
// random duration between 0 and min(max, base·2^(n-1)). The randomness spreads
// retries out so clients that failed together do not retry together.
func Backoff(n int, base, maxDelay time.Duration) time.Duration {
	d := maxDelay
	if n-1 < 32 {
		if e := base << (n - 1); e > 0 && e < maxDelay {
			d = e
		}
	}
	return time.Duration(rand.Int64N(int64(d) + 1))
}
