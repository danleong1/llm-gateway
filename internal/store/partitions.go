package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const partitionLockID = 7_201_545_002

// MonthStart is the first instant (UTC) of the month containing t.
func MonthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// EnsurePartitions creates the usage partitions for the month containing now
// and the next one, if they do not exist. A row whose month has no partition
// cannot be inserted, so this runs at startup and periodically after.
func (s *Store) EnsurePartitions(ctx context.Context, now time.Time) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, partitionLockID); err != nil {
			return err
		}
		month := MonthStart(now)
		for range 2 {
			next := month.AddDate(0, 1, 0)
			ddl := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s PARTITION OF usage FOR VALUES FROM ('%s') TO ('%s')`,
				partitionName(month), month.Format(time.RFC3339), next.Format(time.RFC3339))
			if _, err := tx.Exec(ctx, ddl); err != nil {
				return fmt.Errorf("create partition %s: %w", partitionName(month), err)
			}
			month = next
		}
		return nil
	})
}

// partitionName is the usage partition for the month starting at month.
func partitionName(month time.Time) string {
	return fmt.Sprintf("usage_%04d_%02d", month.Year(), int(month.Month()))
}
