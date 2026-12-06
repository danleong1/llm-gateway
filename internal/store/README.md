# store

The Postgres control plane and usage ledger, used when `store: postgres`: teams, API keys (hashes only) and one usage row per authenticated request. Queries use `pgx` directly; there is no ORM.

## Schema

`migrations/NNNN_name.sql`, embedded and applied in version order by `Store.Migrate`. Each migration runs in one transaction with its row in `schema_migrations`; a session advisory lock serializes replicas migrating at the same startup. Migrations are append-only: never edit one that has shipped, add the next number.

| Table | Columns | Notes |
|---|---|---|
| `teams` | `id`, `name`, `rpm_limit`, `tpm_limit`, `monthly_budget_micros`, `soft_limit_pct`, `log_prompts`, `created_at` | Limits of 0 mean unlimited. `log_prompts` is in the SPEC data model and unused. |
| `api_keys` | `id`, `team_id` → `teams`, `key_hash` (unique, `sha256:`), `prefix`, `name`, `rpm_limit`, `tpm_limit`, `allowed_models text[]`, `revoked_at`, `created_at` | Never the plaintext key. `prefix` is the first 11 characters (`gw-` + 8 hex) of admin-created keys, for recognising them; empty for seeded keys. |
| `usage` | `request_id`, `team_id`, `key_id`, `logical_model`, `provider`, `model`, `prompt_tokens`, `completion_tokens`, `cost_micros`, `status`, `attempts`, `ttft_ms`, `latency_ms`, `created_at` | Range-partitioned by month on `created_at` (`usage_YYYY_MM`), index `(team_id, created_at)`. Append-only, no foreign keys. |

## Invariants

1. **Money is `BIGINT` micro-dollars**, scanned into `int64`. Never `numeric` or floats; sums are cast back to `bigint`.
2. **Only hashes are stored.** `PrincipalByHash` is the only lookup; it ignores revoked keys and returns `auth.ErrUnauthorized` when nothing matches.
3. **A usage row needs a partition.** `EnsurePartitions` creates this month's and next month's under a transaction advisory lock, so replicas racing at startup do not collide. `cmd/gateway` runs it at startup and `Gateway.MaintainPartitions` every hour, so the next month always exists before it starts.
4. **`created_at` is when the request arrived**, which is also when its budget hold was taken, so a month's ledger sum matches the Redis month it was charged to.
5. **YAML is a first-boot seed in postgres mode.** On every start `Seed` inserts, in one transaction, the config file's teams and keys whose IDs are not in Postgres yet, and leaves existing rows alone. Admin changes (PATCHed limits, revocations) survive restarts; editing a team or key that already exists in the file changes nothing, so use the admin API. A file key whose hash belongs to another key ID fails startup with `ErrConflict`.
6. **Errors carry their kind.** Unique violations are `ErrConflict`, foreign-key violations and missing rows are `ErrNotFound`.

## Tests

`store_test.go` runs against a real Postgres from `storetest` (one `postgres:19-alpine` container per test binary via testcontainers-go, a fresh database per test). Tests skip when Docker is unavailable.

- `TestMigrateIsIdempotent`
- `TestTeamsCreateListUpdate`: conflict, check constraint, partial patch, not found.
- `TestKeyLookupAndRevocation`: lookup joins team limits; unknown and revoked hashes are `ErrUnauthorized`; revoking twice keeps the first time.
- `TestSeedInsertsOnlyWhatIsAbsent`: reseeding keeps PATCHed limits, budgets, allowlists and revocations, and adds keys new to the file.
- `TestUsageInsertSummaryAndMonthSpend`: COPY insert, group by model and day, half-open range, month sums.
- `TestEnsurePartitionsCoversThisAndNextMonth`, `TestConcurrentEnsurePartitions`
