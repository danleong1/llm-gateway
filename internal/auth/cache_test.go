package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/danleong1/llm-gateway/internal/config"
)

// fakeKeyStore stands in for Postgres: a key is active until revoked.
type fakeKeyStore struct {
	mu      sync.Mutex
	active  map[string]*Principal
	lookups int
	err     error
}

func (f *fakeKeyStore) PrincipalByHash(_ context.Context, hash string) (*Principal, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	if f.err != nil {
		return nil, f.err
	}
	p, ok := f.active[hash]
	if !ok {
		return nil, ErrUnauthorized
	}
	return p, nil
}

func (f *fakeKeyStore) set(hash string, p *Principal) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p == nil {
		delete(f.active, hash)
		return
	}
	f.active[hash] = p
}

func bearer(key string) *http.Request {
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	return r
}

// cachedWithClock returns a cached authenticator whose clock the test moves.
func cachedWithClock(ks KeyStore, ttl time.Duration) (*Authenticator, *time.Time) {
	a := NewCached(ks, ttl)
	now := time.Unix(1_000_000, 0)
	a.now = func() time.Time { return now }
	return a, &now
}

// A key revoked in the store keeps working from another replica's cache for
// less than the cache TTL, and never after it.
func TestRevokedKeyRejectedWithinCacheTTL(t *testing.T) {
	key, hash, _ := GenerateKey()
	ks := &fakeKeyStore{active: map[string]*Principal{hash: {Team: &config.Team{ID: "t"}, Key: &config.Key{ID: "k"}}}}
	const ttl = 30 * time.Second
	a, now := cachedWithClock(ks, ttl)

	if _, err := a.Authenticate(bearer(key)); err != nil {
		t.Fatal(err)
	}
	ks.set(hash, nil)

	*now = now.Add(ttl - time.Millisecond)
	if _, err := a.Authenticate(bearer(key)); err != nil {
		t.Fatalf("inside the TTL the cached key should still work: %v", err)
	}
	if ks.lookups != 1 {
		t.Errorf("lookups = %d inside the TTL, want 1 (cached)", ks.lookups)
	}
	*now = now.Add(time.Millisecond)
	if _, err := a.Authenticate(bearer(key)); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("at the TTL: err = %v, want ErrUnauthorized", err)
	}
	if _, err := a.Authenticate(bearer(key)); !errors.Is(err, ErrUnauthorized) || ks.lookups != 3 {
		t.Errorf("a revoked key must not be cached: err = %v, lookups = %d", err, ks.lookups)
	}
}

func TestInvalidateTakesEffectImmediately(t *testing.T) {
	key, hash, _ := GenerateKey()
	other, otherHash, _ := GenerateKey()
	ks := &fakeKeyStore{active: map[string]*Principal{
		hash:      {Team: &config.Team{ID: "t", RPM: 1}, Key: &config.Key{ID: "k"}},
		otherHash: {Team: &config.Team{ID: "u"}, Key: &config.Key{ID: "o"}},
	}}
	a, _ := cachedWithClock(ks, time.Minute)
	for _, k := range []string{key, other} {
		if _, err := a.Authenticate(bearer(k)); err != nil {
			t.Fatal(err)
		}
	}

	ks.set(hash, &Principal{Team: &config.Team{ID: "t", RPM: 5}, Key: &config.Key{ID: "k"}})
	a.InvalidateTeam("t")
	p, err := a.Authenticate(bearer(key))
	if err != nil || p.Team.RPM != 5 {
		t.Fatalf("after InvalidateTeam: %+v, %v; want the new limit", p, err)
	}
	if _, err := a.Authenticate(bearer(other)); err != nil || ks.lookups != 3 {
		t.Errorf("InvalidateTeam should drop only team t: lookups = %d, err = %v", ks.lookups, err)
	}

	ks.set(hash, nil)
	a.Invalidate(hash)
	if _, err := a.Authenticate(bearer(key)); !errors.Is(err, ErrUnauthorized) {
		t.Errorf("after Invalidate: err = %v, want ErrUnauthorized", err)
	}
}

// A store outage is not a bad key: the error is not ErrUnauthorized, a key
// cached before the outage keeps working until its TTL, and none after.
func TestStoreErrorIsNotUnauthorized(t *testing.T) {
	key, hash, _ := GenerateKey()
	ks := &fakeKeyStore{active: map[string]*Principal{hash: {Team: &config.Team{ID: "t"}, Key: &config.Key{ID: "k"}}}}
	a, now := cachedWithClock(ks, time.Minute)
	if _, err := a.Authenticate(bearer(key)); err != nil {
		t.Fatal(err)
	}
	ks.err = errors.New("connection refused")
	if _, err := a.Authenticate(bearer(key)); err != nil {
		t.Errorf("cached key during an outage: %v", err)
	}
	unknown, _, _ := GenerateKey()
	if _, err := a.Authenticate(bearer(unknown)); err == nil || errors.Is(err, ErrUnauthorized) {
		t.Errorf("uncached key during an outage: err = %v, want a store error", err)
	}
	*now = now.Add(time.Minute)
	if _, err := a.Authenticate(bearer(key)); err == nil || errors.Is(err, ErrUnauthorized) {
		t.Errorf("expired key during an outage: err = %v, want a store error", err)
	}
}

func TestConcurrentLookupsAndInvalidation(t *testing.T) {
	key, hash, _ := GenerateKey()
	ks := &fakeKeyStore{active: map[string]*Principal{hash: {Team: &config.Team{ID: "t"}, Key: &config.Key{ID: "k"}}}}
	a := NewCached(ks, time.Millisecond)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				if _, err := a.Authenticate(bearer(key)); err != nil {
					t.Error(err)
					return
				}
				a.InvalidateTeam("t")
				a.Invalidate(hash)
			}
		})
	}
	wg.Wait()
}
