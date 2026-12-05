# admin

The control-plane API under `/admin`: teams, their keys and their usage, backed by the Postgres store. The gateway mounts it only when `store: postgres` and `GATEWAY_ADMIN_TOKEN` is set; otherwise `/admin/*` is 404. `cmd/gwctl` is its client.

## Routes

| Method and path | Does | Success |
|---|---|---|
| `POST /admin/teams` | Create a team: `id`, `name`, `rpm`, `tpm`, `monthly_budget_micros`, `soft_limit_pct` | 201 team |
| `GET /admin/teams` | List teams, by ID | 200 `{"object":"list","data":[...]}` |
| `PATCH /admin/teams/{id}` | Change any of `name`, `rpm`, `tpm`, `monthly_budget_micros`, `soft_limit_pct` | 200 team |
| `POST /admin/teams/{id}/keys` | Create a key: `name`, `rpm`, `tpm`, `models` | 201 key with `key`, the plaintext, shown only here |
| `DELETE /admin/keys/{id}` | Revoke a key (idempotent; keeps the first `revoked_at`) | 200 key |
| `GET /admin/teams/{id}/usage?from=&to=&group_by=model\|day` | Ledger totals in `[from, to)`: requests, tokens, `cost_micros`, per served `provider/model` or UTC day, plus `total`. `from` defaults to the start of this month, `to` to now; both take RFC 3339 or `YYYY-MM-DD`. | 200 |

Errors are OpenAI-shaped (`openai.WriteError`): 400 `invalid_request_error` (bad JSON, unknown fields, negative limits, `soft_limit_pct` outside 0-100, bad team ID or dates), 401 `authentication_error`, 404 `not_found`, 409 `conflict`, 503 `service_unavailable` when Postgres fails.

## Invariants

1. **Every route needs `Authorization: Bearer <GATEWAY_ADMIN_TOKEN>`.** `requireToken` compares SHA-256 digests of both tokens with `subtle.ConstantTimeCompare`, so neither content nor length leaks through timing. It runs before routing: without the token, even unknown paths are 401.
2. **Money is `int64` micro-dollars** (`monthly_budget_micros`). The API takes no dollar floats; `gwctl -budget-usd` converts a decimal string exactly.
3. **The plaintext key exists only in the create response.** Only its hash and an 11-character prefix (`gw-` + 8 hex) are stored; responses never include the hash.
4. **Changes reach admission without a restart.** `PATCH` calls `Authenticator.InvalidateTeam` and `DELETE` calls `Authenticator.Invalidate`, so the replica serving the call applies the change on the next request; every other replica within `postgres.key_cache_ttl` (default 30s, at most 60s), when its cached entry expires.
5. **Team IDs are `^[a-z0-9][a-z0-9_-]{0,62}$`**, so they are safe inside the Redis `{team}` hash tag, as metric labels and in URLs. Teams seeded from the config file are not checked against it.

## Owners

| Decision | Owner |
|---|---|
| Is the admin token right? | `requireToken` |
| Are limits valid? | `validateLimits` |
| Store error → status | `storeError` |
| Default and parsing of the usage window | `usage`, `parseTime` |

## Tests

`admin_test.go`, against a real Postgres from `storetest`:

- `TestRequiresAdminToken`: missing, empty, wrong, longer and scheme-less tokens are 401.
- `TestTeamCreateListUpdate`: 201/409/400 cases, partial PATCH, 404, unknown route.
- `TestTeamUpdateInvalidatesCachedKeys`: a PATCH reaches this replica's key cache at once.
- `TestKeyCreateAuthenticateRevoke`: the plaintext authenticates, the hash is never returned, revocation is immediate on this replica, revoke is idempotent, 404s.
- `TestUsageByModelAndDay`: grouping, totals, default window, 400s and 404.
- `TestStoreDownIsServiceUnavailable`

End to end through the gateway: `TestAdminAPIOnlyWithStoreAndToken` and `TestAdminChangesApplyWithoutRestart` in `internal/gateway/admin_test.go`. The client: `TestAdminCommands` in `cmd/gwctl/main_test.go`.
