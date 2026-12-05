package store

import (
	"context"
	"fmt"

	"github.com/danleong1/llm-gateway/internal/config"
	"github.com/jackc/pgx/v5"
)

// Seed inserts the config file's teams and keys that are absent by ID, in one
// transaction. Rows that exist are left alone, so admin changes (PATCHed
// limits, revocations) survive restarts: in postgres mode the file is a
// first-boot seed, not the source of truth.
func (s *Store) Seed(ctx context.Context, teams []config.Team) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for _, t := range teams {
			if _, err := tx.Exec(ctx, `
				INSERT INTO teams (id, name, rpm_limit, tpm_limit, monthly_budget_micros, soft_limit_pct)
				VALUES ($1, $1, $2, $3, $4, $5)
				ON CONFLICT (id) DO NOTHING`,
				t.ID, t.RPM, t.TPM, t.MonthlyBudgetMicros, t.SoftLimitPct); err != nil {
				return fmt.Errorf("team %q: %w", t.ID, err)
			}
			for _, k := range t.Keys {
				models := k.Models
				if models == nil {
					models = []string{}
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO api_keys (id, team_id, key_hash, name, rpm_limit, tpm_limit, allowed_models)
					VALUES ($1, $2, $3, $1, $4, $5, $6)
					ON CONFLICT (id) DO NOTHING`,
					k.ID, t.ID, k.Hash, k.RPM, k.TPM, models); err != nil {
					return fmt.Errorf("team %q key %q: %w", t.ID, k.ID, classify(err))
				}
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("seed: %w", err)
	}
	return nil
}
