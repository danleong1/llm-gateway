// Package auth resolves a virtual API key to the team and key that own it.
//
// Keys are never stored in plaintext: config and Postgres hold only
// "sha256:<hex>" hashes, and lookups hash the presented key first. Because
// lookups are keyed by a hash of the input, their timing reveals nothing
// useful about valid keys.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/danleong1/llm-gateway/internal/config"
)

var ErrUnauthorized = errors.New("invalid or missing API key")

// Principal is the authenticated caller.
type Principal struct {
	Team *config.Team
	Key  *config.Key
}

// Allows reports whether the key may call the given model. An empty allowlist
// means every model is allowed.
func (p *Principal) Allows(model string) bool {
	return len(p.Key.Models) == 0 || slices.Contains(p.Key.Models, model)
}

// KeyStore finds the principal owning an unrevoked key hash. It returns
// ErrUnauthorized when there is none; any other error means the lookup failed.
type KeyStore interface {
	PrincipalByHash(ctx context.Context, hash string) (*Principal, error)
}

// Authenticator looks keys up either in a fixed map built from config (New)
// or in a KeyStore behind a per-replica cache (NewCached).
type Authenticator struct {
	byHash map[string]*Principal // config mode; nil with a store

	store  KeyStore
	ttl    time.Duration
	now    func() time.Time
	mu     sync.RWMutex
	cached map[string]cachedPrincipal
}

type cachedPrincipal struct {
	principal *Principal
	expires   time.Time
}

func New(teams []config.Team) (*Authenticator, error) {
	a := &Authenticator{byHash: map[string]*Principal{}}
	for ti := range teams {
		team := &teams[ti]
		for ki := range team.Keys {
			key := &team.Keys[ki]
			if !strings.HasPrefix(key.Hash, "sha256:") {
				return nil, fmt.Errorf("team %q key %q: hash must start with %q", team.ID, key.ID, "sha256:")
			}
			if _, dup := a.byHash[key.Hash]; dup {
				return nil, fmt.Errorf("team %q key %q: duplicate key hash", team.ID, key.ID)
			}
			a.byHash[key.Hash] = &Principal{Team: team, Key: key}
		}
	}
	return a, nil
}

// Authenticate reads "Authorization: Bearer <key>".
func (a *Authenticator) Authenticate(r *http.Request) (*Principal, error) {
	key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || key == "" {
		return nil, ErrUnauthorized
	}
	hash := HashKey(key)
	if a.store != nil {
		return a.lookup(r.Context(), hash)
	}
	p, ok := a.byHash[hash]
	if !ok {
		return nil, ErrUnauthorized
	}
	return p, nil
}

// NewCached authenticates against store, caching each found key for ttl. A
// key revoked in the store stops working on every replica within ttl, and at
// once on a replica that is told with Invalidate.
func NewCached(store KeyStore, ttl time.Duration) *Authenticator {
	return &Authenticator{store: store, ttl: ttl, now: time.Now, cached: map[string]cachedPrincipal{}}
}

// lookup serves a cached principal until it expires, then asks the store. The
// expiry counts from before the query, so a revocation committed after the
// query started is seen within ttl of that commit. Misses and store errors are
// never cached.
func (a *Authenticator) lookup(ctx context.Context, hash string) (*Principal, error) {
	now := a.now()
	a.mu.RLock()
	c, ok := a.cached[hash]
	a.mu.RUnlock()
	if ok && now.Before(c.expires) {
		return c.principal, nil
	}
	p, err := a.store.PrincipalByHash(ctx, hash)
	if errors.Is(err, ErrUnauthorized) {
		a.mu.Lock()
		delete(a.cached, hash)
		a.mu.Unlock()
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("key store: %w", err)
	}
	a.mu.Lock()
	a.cached[hash] = cachedPrincipal{principal: p, expires: now.Add(a.ttl)}
	a.mu.Unlock()
	return p, nil
}

// Invalidate drops the cached principal for a key hash, so this replica sees
// a revocation immediately.
func (a *Authenticator) Invalidate(hash string) {
	a.mu.Lock()
	delete(a.cached, hash)
	a.mu.Unlock()
}

// InvalidateTeam drops every cached principal of a team, so this replica
// applies changed limits or budget on the team's next request.
func (a *Authenticator) InvalidateTeam(teamID string) {
	a.mu.Lock()
	for hash, c := range a.cached {
		if c.principal.Team.ID == teamID {
			delete(a.cached, hash)
		}
	}
	a.mu.Unlock()
}

func HashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// GenerateKey returns a new random key ("gw-" + 32 hex chars) and its hash.
func GenerateKey() (key, hash string, err error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	key = "gw-" + hex.EncodeToString(b)
	return key, HashKey(key), nil
}
