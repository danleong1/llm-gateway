// Package auth resolves a virtual API key to the team and key that own it.
//
// Keys are never stored in plaintext: config holds only "sha256:<hex>" hashes,
// and lookups hash the presented key first. Because the map is keyed by a hash
// of the input, lookup timing reveals nothing useful about valid keys.
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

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

type Authenticator struct {
	byHash map[string]*Principal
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
	p, ok := a.byHash[HashKey(key)]
	if !ok {
		return nil, ErrUnauthorized
	}
	return p, nil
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
