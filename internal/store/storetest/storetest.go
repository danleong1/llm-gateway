// Package storetest gives tests a real, migrated Postgres database. One
// container is started per test binary, on first use, and each test gets its
// own database in it.
package storetest

import (
	"context"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danleong1/llm-gateway/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
)

// Image matches the postgres service in deploy/docker-compose.yml.
const Image = "postgres:19-alpine"

var (
	startOnce sync.Once
	container *postgres.PostgresContainer
	adminDSN  string
	startErr  error
	databases atomic.Int64

	dsnsMu sync.Mutex
	dsns   = map[*store.Store]string{}
)

// Main runs the package's tests and then stops the container, if one started.
// Call it from TestMain.
func Main(m *testing.M) {
	code := m.Run()
	if container != nil {
		if err := testcontainers.TerminateContainer(container); err != nil {
			fmt.Fprintln(os.Stderr, "storetest: terminate postgres:", err)
		}
	}
	os.Exit(code)
}

// New returns a store on a fresh, migrated database with this month's and
// next month's usage partitions. It skips the test when Docker is unavailable.
func New(t *testing.T) *store.Store {
	t.Helper()
	testcontainers.SkipIfProviderIsNotHealthy(t)
	startOnce.Do(start)
	if startErr != nil {
		t.Fatalf("storetest: start postgres: %v", startErr)
	}
	ctx := context.Background()

	name := fmt.Sprintf("test_%d", databases.Add(1))
	admin, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close(ctx) }()
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}

	cfg, err := pgx.ParseConfig(adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	dsn := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable", cfg.User, cfg.Password, cfg.Host, cfg.Port, name)
	s, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	dsnsMu.Lock()
	dsns[s] = dsn
	dsnsMu.Unlock()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.EnsurePartitions(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	return s
}

// UsageRows reads every ledger row of a store made by New, ordered by
// created_at then request_id, on a connection of its own.
func UsageRows(t *testing.T, s *store.Store) []store.Usage {
	t.Helper()
	dsnsMu.Lock()
	dsn := dsns[s]
	dsnsMu.Unlock()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	rows, err := conn.Query(ctx, `
		SELECT request_id, team_id, key_id, logical_model, provider, model, prompt_tokens, completion_tokens,
		       cost_micros, status, attempts, ttft_ms, latency_ms, created_at
		FROM usage ORDER BY created_at, request_id`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.Usage, error) {
		var u store.Usage
		err := row.Scan(&u.RequestID, &u.TeamID, &u.KeyID, &u.LogicalModel, &u.Provider, &u.Model, &u.PromptTokens, &u.CompletionTokens,
			&u.CostMicros, &u.Status, &u.Attempts, &u.TTFTMillis, &u.LatencyMillis, &u.CreatedAt)
		return u, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func start() {
	ctx := context.Background()
	container, startErr = postgres.Run(ctx, Image,
		postgres.WithDatabase("gateway"),
		postgres.WithUsername("gateway"),
		postgres.WithPassword("gateway"),
		postgres.BasicWaitStrategies(),
	)
	if startErr != nil {
		return
	}
	adminDSN, startErr = container.ConnectionString(ctx, "sslmode=disable")
}
