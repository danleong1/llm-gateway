package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Team is a row of teams. Limits of 0 mean unlimited.
type Team struct {
	ID                  string    `json:"id"`
	Name                string    `json:"name"`
	RPM                 int       `json:"rpm"`
	TPM                 int       `json:"tpm"`
	MonthlyBudgetMicros int64     `json:"monthly_budget_micros"`
	SoftLimitPct        int       `json:"soft_limit_pct"`
	CreatedAt           time.Time `json:"created_at"`
}

// TeamPatch changes the fields that are set.
type TeamPatch struct {
	Name                *string `json:"name"`
	RPM                 *int    `json:"rpm"`
	TPM                 *int    `json:"tpm"`
	MonthlyBudgetMicros *int64  `json:"monthly_budget_micros"`
	SoftLimitPct        *int    `json:"soft_limit_pct"`
}

const teamColumns = `id, name, rpm_limit, tpm_limit, monthly_budget_micros, soft_limit_pct, created_at`

func scanTeam(row pgx.Row) (Team, error) {
	var t Team
	err := row.Scan(&t.ID, &t.Name, &t.RPM, &t.TPM, &t.MonthlyBudgetMicros, &t.SoftLimitPct, &t.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// CreateTeam inserts a team. It returns ErrConflict if the ID is taken.
func (s *Store) CreateTeam(ctx context.Context, t Team) (Team, error) {
	created, err := scanTeam(s.pool.QueryRow(ctx, `
		INSERT INTO teams (id, name, rpm_limit, tpm_limit, monthly_budget_micros, soft_limit_pct)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING `+teamColumns,
		t.ID, t.Name, t.RPM, t.TPM, t.MonthlyBudgetMicros, t.SoftLimitPct))
	if err != nil {
		return Team{}, fmt.Errorf("create team %q: %w", t.ID, classify(err))
	}
	return created, nil
}

// ListTeams returns every team, ordered by ID.
func (s *Store) ListTeams(ctx context.Context) ([]Team, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+teamColumns+` FROM teams ORDER BY id`)
	if err != nil {
		return nil, err
	}
	teams, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Team, error) { return scanTeam(row) })
	if err != nil {
		return nil, fmt.Errorf("list teams: %w", err)
	}
	return teams, nil
}

// UpdateTeam applies the patch and returns the team as stored. It returns
// ErrNotFound if there is no such team.
func (s *Store) UpdateTeam(ctx context.Context, id string, p TeamPatch) (Team, error) {
	t, err := scanTeam(s.pool.QueryRow(ctx, `
		UPDATE teams SET
			name = COALESCE($2, name),
			rpm_limit = COALESCE($3, rpm_limit),
			tpm_limit = COALESCE($4, tpm_limit),
			monthly_budget_micros = COALESCE($5, monthly_budget_micros),
			soft_limit_pct = COALESCE($6, soft_limit_pct)
		WHERE id = $1
		RETURNING `+teamColumns,
		id, p.Name, p.RPM, p.TPM, p.MonthlyBudgetMicros, p.SoftLimitPct))
	if err != nil {
		return Team{}, fmt.Errorf("update team %q: %w", id, err)
	}
	return t, nil
}

// TeamExists reports whether a team with this ID exists.
func (s *Store) TeamExists(ctx context.Context, id string) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM teams WHERE id = $1)`, id).Scan(&exists)
	return exists, err
}
