# Architecture

How a chat request moves through the gateway, which package does what, and which single function owns each decision. `README.md` explains why each mechanism is designed the way it is; this doc says where it lives.

## Request flow

`Gateway.Handler` (`internal/gateway/gateway.go`) mounts:

| Route | Handler |
|---|---|
| `POST /v1/chat/completions` | `serveChat` |
| `GET /v1/models` | `serveModels` (bearer key required; lists the route names and allowed `provider/model` targets that the key's allowlist permits) |
| `GET /metrics` | `Metrics.Handler` (OpenMetrics, with exemplars) |
| `/admin/...` | `internal/admin` (only with `store: postgres` and `GATEWAY_ADMIN_TOKEN`; see [admin README](../internal/admin/README.md)) |
| `GET /healthz` | always 200 |
| `GET /readyz` | `serveReady` (pings Redis only under `fail_closed`, and Postgres when it is the store; with a store and Redis, 503 until the first budget reconcile pass completes) |

`serveChat` (`internal/gateway/chat.go`) runs these steps in order. Any step that rejects writes an OpenAI-shaped error with `openai.WriteError` and returns.

1. **Trace and observe.** Extract `traceparent`, start the `chat.completions` span, wrap the writer in `statusRecorder` and `deadlineWriter` (each write bounded by `timeouts.client_write`), and `defer observe(...)`. `observe` records request metrics, span attributes and one access-log line on every exit path, and with a store queues the request's usage-ledger row (`recordUsage`), never blocking.
2. **Authenticate.** `Gateway.authenticate` calls `auth.Authenticator.Authenticate`, which hashes the bearer key with `auth.HashKey` and looks up the `Principal` (team and key): in the config file's teams, or with `store: postgres` in Postgres behind a per-replica cache (`postgres.key_cache_ttl`, at most 60s). 401 for a bad key; 503 `service_unavailable` when the store cannot be reached.
3. **Parse.** Read at most `maxBodyBytes` and call `openai.ParseRequest`. 400 on failure.
4. **Allow.** `Principal.Allows` checks the key's model allowlist. 403 on failure.
5. **Resolve.** `Gateway.resolve` maps a route name to its target chain, or a `provider/model` string to one target if `config.Targets` allows it (a route target or a provider `models` entry). Each `target` carries its `router.Breaker`. 404 on failure.
6. **Admit.** `admit` (`internal/gateway/admission.go`), skipped when Redis is not configured:
   - `admitRate` builds buckets with `rateBuckets` and charges them all with one `ratelimit.Limiter.Take`, and `setRateLimitHeaders` reports what is left. 429 on rejection.
   - `holdBudget` reserves `estCostMicros` with `budget.Monthly.Reserve`. 402 on rejection, and `admit` refunds the TPM charge.
   - Redis errors in either step go to `redisDown`, which applies `redis.failure_mode`.
7. **Forward.** `forward` (`internal/gateway/forward.go`) walks `attemptPlan`, whose first target is chosen by the route's strategy. Per attempt: spend a retry with `RetryBudget.TryRetry` if `chargesRetryBudget` says so (not for the first attempt, nor for the first move to a different target), skip if `Breaker.Allow` is false, back off with `router.Backoff` only when retrying the same target, then run `open` in its own goroutine, which waits for the attempt's output (a full response, or a stream's first chunk) without writing to the client. On a route with `hedge_after`, an attempt with no output by then gets a hedge: the next target in the plan, started alongside it. The first attempt with output is written by `commit` (`commitStream` relays a stream); `abandon` cancels the other. Otherwise `classify` decides whether to try again.
8. **Settle.** `settle` runs with a context detached from the client (`context.WithoutCancel`, 2s timeout). It takes usage from `result.tokens`, prices it with `pricing.Table.Micros`, refunds or charges the TPM difference with `refundTokens`, and calls `Monthly.Settle` on the hold.

## Replicas and the load balancer

```
client ──> nginx lb (:8000) ──round robin──> gateway (:8080), gateway-2 (:8081) ──> providers
                                              └── shared: Redis (limits, budgets, breaker trips), Postgres (keys, ledger)
```

Replicas keep no request state of their own, so the compose stack runs two behind nginx (`deploy/nginx/gateway-lb.conf`) without sticky sessions. Everything that must agree across replicas goes through Redis or Postgres: rate-limit buckets, budget holds and spend, shared breaker trips (`circuit_breaker.shared`), keys and the usage ledger. What stays per replica: breaker state between shared trips, the retry budget, `router.Latency`, and the key cache (`postgres.key_cache_ttl`). nginx passes a request to the other replica only when it could not connect to the first; see [CONTRIBUTING](CONTRIBUTING.md#load-balancer) for its settings.

## Package map

| Package | Responsibility |
|---|---|
| `cmd/gateway` | Loads config, starts tracing, connects Redis. With `store: postgres` it also opens Postgres (`$DATABASE_URL`), migrates, creates usage partitions and inserts the config file's teams and keys that are not there yet (a first-boot seed; existing rows are never overwritten). Runs the hold sweeper and the shared-breaker subscriber, and with a store the ledger writer, budget reconciler and partition job; serves; drains on SIGTERM (30s), then stops the jobs, flushes the ledger and closes Postgres and Redis, in that order. Flag: `-config`; env `GATEWAY_ADMIN_TOKEN` enables `/admin`. |
| `cmd/mock-provider` | OpenAI-compatible fake with runtime faults at `/admin/faults`. Flag: `-addr` (default `:9000`). |
| `cmd/gwctl` | `genkey` and `hash <key>`; `team create\|list`, `key create\|revoke`, `usage` against the admin API (`-url`/`GATEWAY_URL`, `-token`/`GATEWAY_ADMIN_TOKEN`). |
| `internal/gateway` | HTTP handlers and the request pipeline above. [README](../internal/gateway/README.md) |
| `internal/ratelimit` | Token buckets in Redis via `take.lua` and `adjust.lua`. [README](../internal/ratelimit/README.md) |
| `internal/budget` | Monthly reserve-then-settle budgets in Redis. [README](../internal/budget/README.md) |
| `internal/router` | `Breaker`, `RetryBudget`, `Backoff`, `Latency`. [README](../internal/router/README.md) |
| `internal/providers` | `Provider` and `Stream` interfaces, `*providers.Error` classification, `SSEReader`. |
| `internal/providers/openaicompat` | Pass-through adapter for OpenAI, Ollama and the mock. |
| `internal/providers/anthropic` | Translates OpenAI chat to the Messages API and back, including streams. |
| `internal/auth` | Key hashing, lookup (config map or cached `KeyStore`), model allowlist. |
| `internal/admin` | Admin API: teams, keys, usage. [README](../internal/admin/README.md) |
| `internal/store` | Postgres: migrations, teams, keys, usage ledger, partitions. [README](../internal/store/README.md) |
| `internal/usage` | Batched, non-blocking usage-ledger writer. [README](../internal/usage/README.md) |
| `internal/config` | YAML loading, defaults, validation (`config.Parse`). |
| `internal/openai` | Client-facing wire types, `ParseRequest`, token estimates, `WriteError`. |
| `internal/pricing` | USD-per-1M-token table to micro-dollars. |
| `internal/telemetry` | Prometheus metrics, `ObserveWithTrace` exemplars, OTLP tracing setup. |

## Who owns each decision

One rule, one function. Extend the owner; do not write a second version.

| Decision | Owner |
|---|---|
| Is this bearer key valid, and whose is it? | `auth.Authenticator.Authenticate` (config map, or `Authenticator.lookup` → `store.PrincipalByHash`) |
| How long a replica trusts a looked-up key | `auth.Authenticator.lookup`, TTL `postgres.key_cache_ttl` capped by `config.MaxKeyCacheTTL` |
| 401 or 503 for a failed lookup | `Gateway.authenticate` |
| Which teams exist (sweeper, reconciler) | `Gateway.teamIDs` |
| How a key is hashed | `auth.HashKey` |
| May this key use this model? | `auth.Principal.Allows` |
| Which targets does a model name map to, with which strategy? | `Gateway.resolve` |
| Which concrete `provider/model` targets exist at all | `config.Config.Targets` |
| Prompt token estimate | `openai.Request.EstimatePromptTokens` |
| Output token cap | `openai.Request.MaxOutputTokens`, falling back to `defaults.max_tokens` in `serveChat` |
| Which buckets a request draws from, and their keys | `rateBuckets` |
| All-or-none bucket charge | `ratelimit.Limiter.Take` (`take.lua`) |
| `x-ratelimit-remaining-*` headers | `setRateLimitHeaders`, from the `Take` decision |
| TPM reconciliation | `refundTokens` → `ratelimit.Limiter.Adjust` (`adjust.lua`) |
| Worst-case cost to hold | `Gateway.estCostMicros` |
| Does the hold fit the budget? | `budget.Monthly.Reserve` |
| Release the hold and record spend | `budget.Monthly.Settle`, called only from `settle` |
| Release holds whose request never settled | `budget.Monthly.Sweep`, called only from `Gateway.SweepHolds` |
| Create next month's usage partition before it starts | `store.EnsurePartitions`: at startup in `cmd/gateway`, then hourly from `Gateway.MaintainPartitions` |
| Restore budget spend Redis lost (raise to the ledger sum, never lower) | `budget.Monthly.Reconcile`, called only from `Gateway.reconcileBudgets` |
| How long a hold lives (default and floor) | `config.Config.MaxRequestDuration` |
| Tokens and micro-dollars to charge | `result.tokens`, `pricing.Table.Micros` |
| What happens when Redis is down during admission | `redisDown` |
| Which target each attempt goes to (`priority`, `weighted`, `least_latency`) | `attemptPlan` |
| A target's recent latency, and when to measure it again | `router.Latency`, fed by `startAttempt` |
| Does this attempt spend a retry? (the first move to a different target is free) | `chargesRetryBudget` |
| May we retry at all? | `router.RetryBudget.TryRetry` |
| How long to wait before retrying the same target | `router.Backoff` |
| May this target take traffic now? | `router.Breaker.Allow` |
| Did the target fail? | `router.Breaker.Record` |
| Open a breaker because another replica's opened (`circuit_breaker.shared`) | `Gateway.publishTrip` → Redis pub/sub → `Gateway.ShareBreakers` → `router.Breaker.OpenFor` |
| Is an error retryable? | `classify`, on top of `providers.IsRetryable` and `providers.RetryableStatus` |
| When a stream commits to a target | `open` (first chunk received before `timeouts.first_token`), then `commitStream` |
| Whether to hedge, and which attempt wins | `forward` (first with output; `abandon` cancels and records the loser) |
| How long one write to the client may block | `deadlineWriter` (`timeouts.client_write`) |
| Client-facing error body | `openai.WriteError`; in-band after commit: `writeStreamError` |
| Upstream 4xx pass-through, adapter rejections | `writeUpstreamError` |
| Metrics, span attributes, access log for a request | `observe` |
| What a request's ledger row holds | `Gateway.recordUsage` |
| Queue or drop a ledger row; when to flush a batch | `usage.Writer.Record`, `usage.Writer.Run` |
| Attempt metrics and span | `startAttempt` |
| Is the gateway ready? | `serveReady` |
| Is the admin token right? | `admin.requireToken` |
| When an admin change reaches admission | `Authenticator.InvalidateTeam` / `Invalidate` on this replica; `postgres.key_cache_ttl` elsewhere |

## Redis keys

| Key | Written by | Notes |
|---|---|---|
| `rl:{<team>}:team:rpm`, `:team:tpm`, `:key:<key-id>:rpm`, `:key:<key-id>:tpm` | `take.lua`, `adjust.lua` | Hash `{tokens, ts}`. Only buckets with a limit above 0 exist. |
| `budget:{<team>}:<YYYY-MM>` | `reserveSrc`, `settleSrc`, `sweepSrc` in `budget.go` | Hash `{spent, reserved}` in micro-dollars. Month is UTC from the gateway clock. |
| `budget:{<team>}:<YYYY-MM>:holds` | same | Sorted set of unsettled holds: member = request ID, score = expiry in ms (Redis `TIME` + `budget.hold_ttl`). |
| `budget:{<team>}:<YYYY-MM>:hold_amounts` | same | Hash request ID → held micro-dollars, the amount `settleSrc` or `sweepSrc` releases. |

The `{<team>}` hash tag keeps every key a script touches on one Redis Cluster slot.

With `circuit_breaker.shared`, replicas also use the pub/sub channel `gateway:breaker:open` (JSON `{target, open_ms, replica}`, written by `publishTrip`, read by `ShareBreakers`). Nothing is stored.
