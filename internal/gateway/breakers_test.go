package gateway

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/danleong1/llm-gateway/internal/router"
	"github.com/redis/go-redis/v9"
)

const sharedBreakers = `
providers:
  a: {type: openai, base_url: "{{upstream:a}}"}
  b: {type: openai, base_url: "{{upstream:b}}"}
routes: {m: {targets: [a/x, b/y]}}
redis: {addr: set-by-the-harness}
circuit_breaker: {min_requests: 2, open_duration: 1m, shared: true}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`

// A second replica of h's gateway: same config, same Redis.
func (h *harness) replica() *Gateway {
	h.t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: h.mr.Addr()})
	h.t.Cleanup(func() { _ = rdb.Close() })
	gw, err := New(h.gw.cfg, Options{Redis: rdb, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		h.t.Fatal(err)
	}
	return gw
}

func TestBreakerTripIsSharedWithOtherReplicas(t *testing.T) {
	h := newHarness(t, sharedBreakers, map[string]http.Handler{"a": failing(503), "b": okUpstream("from-b")})
	other := h.replica()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.gw.ShareBreakers(ctx)
	go other.ShareBreakers(ctx)
	for i := 0; h.mr.PubSubNumSub(breakerChannel)[breakerChannel] < 2; i++ {
		if i == 200 {
			t.Fatal("replicas never subscribed")
		}
		time.Sleep(5 * time.Millisecond)
	}

	h.post(chatBody)
	h.post(chatBody)
	if h.gw.targets["a/x"].breaker.State() != router.Open {
		t.Fatal("setup: a's breaker should open on the first replica after 2 failures")
	}
	for i := 0; other.targets["a/x"].breaker.State() != router.Open; i++ {
		if i == 200 {
			t.Fatal("the other replica never opened its breaker for a")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if other.targets["b/y"].breaker.State() != router.Closed {
		t.Error("only a's breaker should open")
	}
}

func TestBreakerTripsStayLocalUnlessShared(t *testing.T) {
	h := newHarness(t, twoTargets, map[string]http.Handler{"a": failing(503), "b": okUpstream("from-b")})
	done := make(chan struct{})
	go func() {
		h.gw.ShareBreakers(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("ShareBreakers should return at once without circuit_breaker.shared")
	}
	if n := h.mr.PubSubNumSub(breakerChannel)[breakerChannel]; n != 0 {
		t.Errorf("%d subscribers without circuit_breaker.shared", n)
	}
}
