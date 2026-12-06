# store

Read README.md in this directory before changing this package. Fix it in the same change if the code it names has moved.

- Schema changes are a new `migrations/NNNN_name.sql`; never edit a shipped migration.
- Money columns are `BIGINT` micro-dollars; never store or return a plaintext key.
- Tests use `storetest.New` (real Postgres), never a mocked pool.

@README.md
