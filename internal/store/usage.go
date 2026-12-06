package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Usage is one ledger row: what one authenticated request did and cost.
type Usage struct {
	RequestID        string
	TeamID           string
	KeyID            string
	LogicalModel     string // the model the client asked for; "unknown" if it never resolved
	Provider         string // the provider that served the response; empty if none did
	Model            string // the provider's model name; empty if none served
	PromptTokens     int
	CompletionTokens int
	CostMicros       int64
	Status           int
	Attempts         int
	TTFTMillis       *int64 // time to first streamed token; nil for non-streams and streams that never started
	LatencyMillis    int64
	CreatedAt        time.Time // when the request arrived, which fixes its budget month
}

var usageColumns = []string{
	"request_id", "team_id", "key_id", "logical_model", "provider", "model",
	"prompt_tokens", "completion_tokens", "cost_micros", "status", "attempts",
	"ttft_ms", "latency_ms", "created_at",
}

// InsertUsage writes rows with one COPY.
func (s *Store) InsertUsage(ctx context.Context, rows []Usage) error {
	_, err := s.pool.CopyFrom(ctx, pgx.Identifier{"usage"}, usageColumns, pgx.CopyFromSlice(len(rows), func(i int) ([]any, error) {
		u := rows[i]
		return []any{
			u.RequestID, u.TeamID, u.KeyID, u.LogicalModel, u.Provider, u.Model,
			u.PromptTokens, u.CompletionTokens, u.CostMicros, u.Status, u.Attempts,
			u.TTFTMillis, u.LatencyMillis, u.CreatedAt,
		}, nil
	}))
	if err != nil {
		return fmt.Errorf("insert usage: %w", err)
	}
	return nil
}

// GroupBy is how UsageSummary buckets rows.
type GroupBy string

const (
	GroupByModel GroupBy = "model" // the served "provider/model"; empty for requests no provider served
	GroupByDay   GroupBy = "day"   // UTC date, YYYY-MM-DD
)

var groupExpr = map[GroupBy]string{
	GroupByModel: `CASE WHEN provider = '' THEN '' ELSE provider || '/' || model END`,
	GroupByDay:   `to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD')`,
}

// ValidGroupBy reports whether UsageSummary accepts g.
func ValidGroupBy(g GroupBy) bool { _, ok := groupExpr[g]; return ok }

// UsageGroup is the total of one group's rows.
type UsageGroup struct {
	Group            string `json:"group"`
	Requests         int64  `json:"requests"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	CostMicros       int64  `json:"cost_micros"`
}

// UsageSummary totals the team's rows created in [from, to), by group, ordered
// by group.
func (s *Store) UsageSummary(ctx context.Context, team string, from, to time.Time, by GroupBy) ([]UsageGroup, error) {
	expr, ok := groupExpr[by]
	if !ok {
		return nil, fmt.Errorf("usage summary: unknown group_by %q", by)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+expr+` AS grp, count(*), COALESCE(sum(prompt_tokens), 0)::bigint, COALESCE(sum(completion_tokens), 0)::bigint, COALESCE(sum(cost_micros), 0)::bigint
		FROM usage
		WHERE team_id = $1 AND created_at >= $2 AND created_at < $3
		GROUP BY grp ORDER BY grp`, team, from, to)
	if err != nil {
		return nil, fmt.Errorf("usage summary: %w", err)
	}
	groups, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (UsageGroup, error) {
		var g UsageGroup
		err := row.Scan(&g.Group, &g.Requests, &g.PromptTokens, &g.CompletionTokens, &g.CostMicros)
		return g, err
	})
	if err != nil {
		return nil, fmt.Errorf("usage summary: %w", err)
	}
	return groups, nil
}

// MonthSpend is each team's ledger spend in micro-dollars for the month
// containing month. Teams without rows are absent.
func (s *Store) MonthSpend(ctx context.Context, month time.Time) (map[string]int64, error) {
	start := MonthStart(month)
	rows, err := s.pool.Query(ctx, `
		SELECT team_id, sum(cost_micros)::bigint FROM usage
		WHERE created_at >= $1 AND created_at < $2
		GROUP BY team_id`, start, start.AddDate(0, 1, 0))
	if err != nil {
		return nil, fmt.Errorf("month spend: %w", err)
	}
	spend := map[string]int64{}
	var team string
	var micros int64
	_, err = pgx.ForEachRow(rows, []any{&team, &micros}, func() error {
		spend[team] = micros
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("month spend: %w", err)
	}
	return spend, nil
}
