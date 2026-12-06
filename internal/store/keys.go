package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/danleong1/llm-gateway/internal/auth"
	"github.com/danleong1/llm-gateway/internal/config"
	"github.com/jackc/pgx/v5"
)

// Key is a row of api_keys. Only the key's hash and a short prefix of the
// plaintext, for recognising it, are stored.
type Key struct {
	ID        string     `json:"id"`
	TeamID    string     `json:"team_id"`
	Hash      string     `json:"-"`
	Prefix    string     `json:"prefix"`
	Name      string     `json:"name"`
	RPM       int        `json:"rpm"`
	TPM       int        `json:"tpm"`
	Models    []string   `json:"models"`
	RevokedAt *time.Time `json:"revoked_at"`
	CreatedAt time.Time  `json:"created_at"`
}

const keyColumns = `id, team_id, key_hash, prefix, name, rpm_limit, tpm_limit, allowed_models, revoked_at, created_at`

func scanKey(row pgx.Row) (Key, error) {
	var k Key
	err := row.Scan(&k.ID, &k.TeamID, &k.Hash, &k.Prefix, &k.Name, &k.RPM, &k.TPM, &k.Models, &k.RevokedAt, &k.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return k, ErrNotFound
	}
	return k, err
}

// CreateKey inserts a key. It returns ErrNotFound if the team does not exist
// and ErrConflict if the ID or hash is taken.
func (s *Store) CreateKey(ctx context.Context, k Key) (Key, error) {
	if k.Models == nil {
		k.Models = []string{}
	}
	created, err := scanKey(s.pool.QueryRow(ctx, `
		INSERT INTO api_keys (id, team_id, key_hash, prefix, name, rpm_limit, tpm_limit, allowed_models)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING `+keyColumns,
		k.ID, k.TeamID, k.Hash, k.Prefix, k.Name, k.RPM, k.TPM, k.Models))
	if err != nil {
		return Key{}, fmt.Errorf("create key %q: %w", k.ID, classify(err))
	}
	return created, nil
}

// RevokeKey marks the key revoked and returns it, including its hash so the
// caller can drop it from caches. Revoking a revoked key keeps the first time.
func (s *Store) RevokeKey(ctx context.Context, id string) (Key, error) {
	k, err := scanKey(s.pool.QueryRow(ctx, `
		UPDATE api_keys SET revoked_at = COALESCE(revoked_at, now())
		WHERE id = $1
		RETURNING `+keyColumns, id))
	if err != nil {
		return Key{}, fmt.Errorf("revoke key %q: %w", id, err)
	}
	return k, nil
}

// PrincipalByHash returns the team and key owning an unrevoked key with this
// hash, or auth.ErrUnauthorized if there is none.
func (s *Store) PrincipalByHash(ctx context.Context, hash string) (*auth.Principal, error) {
	p := &auth.Principal{Team: &config.Team{}, Key: &config.Key{}}
	err := s.pool.QueryRow(ctx, `
		SELECT k.id, k.key_hash, k.rpm_limit, k.tpm_limit, k.allowed_models,
		       t.id, t.rpm_limit, t.tpm_limit, t.monthly_budget_micros, t.soft_limit_pct
		FROM api_keys k JOIN teams t ON t.id = k.team_id
		WHERE k.key_hash = $1 AND k.revoked_at IS NULL`, hash).Scan(
		&p.Key.ID, &p.Key.Hash, &p.Key.RPM, &p.Key.TPM, &p.Key.Models,
		&p.Team.ID, &p.Team.RPM, &p.Team.TPM, &p.Team.MonthlyBudgetMicros, &p.Team.SoftLimitPct)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, auth.ErrUnauthorized
	}
	if err != nil {
		return nil, fmt.Errorf("key lookup: %w", err)
	}
	return p, nil
}
