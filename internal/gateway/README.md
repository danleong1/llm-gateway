# gateway

The HTTP front door. It runs each chat request through authenticate → parse → allow → resolve → admit → forward → settle, with `observe` deferred. The step-by-step flow is in [docs/ARCHITECTURE.md](../../docs/ARCHITECTURE.md#request-flow).

## Files

| File | Holds |
|---|---|
| `gateway.go` | `New` (builds every allowed target with its breaker and latency average, and the authenticator: config map or cached store lookup), `Handler` (mounts `/admin/` when a store and admin token are set), `serveReady`, `authenticate`, `teamIDs`, `serveModels`, `resolve` (model name to `route`), `newBreaker` |
| `chat.go` | `serveChat`, the pipeline |
| `admission.go` | `admit`, `admitRate`, `holdBudget`, `rateBuckets`, `estCostMicros`, `settle`, `refundTokens`, `redisDown` |
| `forward.go` | `forward`, `attemptPlan` (with `weightedPick`, `fastestTarget`), `chargesRetryBudget`, `open`, `abandon`, `commit`, `commitStream`, `classify`, `startAttempt`, error writers, `deadlineWriter` |
| `observe.go` | `observe`, `statusRecorder`, request IDs |
| `holds.go` | `SweepHolds`, the periodic release of expired budget holds; `runEvery` |
| `ledger.go` | `recordUsage` (the request's ledger row, from `observe`), `WriteLedger`, `MaintainPartitions` |
| `reconcile.go` | `ReconcileBudgets`, `reconcileBudgets`: raise Redis budget spend to the ledger sum; the first complete pass makes `serveReady` report ready |
| `breakers.go` | `publishTrip`, `ShareBreakers`, `applyTrip`: breaker trips shared across replicas through Redis pub/sub (`circuit_breaker.shared`) |

## Admission invariants

1. **Rate limits first, then budget.** If `holdBudget` rejects after `admitRate` charged, `admit` refunds the full token estimate.
2. **One `Limiter.Take` per request** with every bucket from `rateBuckets` (RPM buckets, then TPM). Buckets with a limit of 0 are omitted.
3. **Rate-limit headers come from that `Take`.** `setRateLimitHeaders` sets `x-ratelimit-remaining-requests` and `x-ratelimit-remaining-tokens` to the least remaining across that dimension's buckets, on every admitted response. A 429 reports both as 0; it carries `Retry-After` only when waiting helps (not for `ErrExceedsCapacity`). A dimension with no limit gets no header.
4. **The hold is the worst case:** estimated tokens priced at the most expensive target in the chain (`estCostMicros`).
5. **`settle` runs after every admitted request,** on a context detached from the client, and settles the hold even when nothing was served (cost 0).
6. **Redis errors during admission go through `redisDown`.** `fail_open` lets the request through unmetered; `fail_closed` returns 503. Both count `gateway_redis_errors_total`. Errors during `settle` are logged and counted only; a hold that could not be settled is released by the sweeper once it expires.
7. Without Redis configured, `admit` is a no-op, no holds exist and `SweepHolds` returns at once.
8. **The hold ID is the request ID** (`admission.requestID`), so a hold in Redis can be matched to its access-log line.

## Forwarding invariants

1. **`attemptPlan` builds each request's attempt order.** The route's `strategy` picks the first target: `priority` the first in the chain, `weighted` one at random by `weights` (`weightedPick`, drawing from `Gateway.intN`), `least_latency` the lowest moving average of successful attempt latency (`fastestTarget`; streams and non-streaming calls are averaged apart, and a target with no sample for 30s is explored by one request). The other targets follow in configured order, and the plan wraps (`a, b, a, ...`) up to `retry.max_attempts`, so a single-target route still gets retries. A `provider/model` request is a one-target `priority` route. Every successful attempt feeds its target's average in `startAttempt`, whatever the route's strategy.
2. **The retry budget charges retries, not the first failover.** `chargesRetryBudget`: the second attempt is free when it goes to a different target than the first; a retry of the same target and every attempt after the second spend a retry.
3. **Only retryable errors move on.** 5xx, 408, 429, 529, transport errors and our own timeouts. A non-retryable upstream 4xx is passed through with its status by `writeUpstreamError` as `upstream_error`. A request the adapter rejects before calling upstream (a `*providers.Error` with `Type` set, such as an untranslatable Anthropic tool request) is returned with that type and the adapter's message alone, for example 400 `invalid_request_error`.
4. **Open breakers are skipped without an attempt.** If no attempt was made at all, the client gets 503 `no_healthy_providers` with `Retry-After`.
5. **A non-stream response commits when it is written.** Nothing is written to the client until an attempt succeeds.
6. **A stream commits on its first chunk.** `open` waits for the first chunk, bounded by `timeouts.first_token`. Until then it can fail over. After the first chunk is written, failures are reported in-band with `writeStreamError` (`stream_interrupted`) and `[DONE]` is not sent.
7. **A client disconnect is final.** The request context cancels the upstream call; `classify` returns `errClientGone`; no further attempts, and the breaker records success. A stream settles with the output produced so far (`result.tokens`).
8. **Each attempt is bounded by `timeouts.total`.** Attempt latency and outcome for streams are measured to the first token.
9. **Each write to the client is bounded by `timeouts.client_write`.** `serveChat` wraps the writer in `deadlineWriter`, which refreshes the connection's write deadline before every write and flush. A client that stays connected but stops reading fails a write, which cancels the request context: from there it is a client disconnect (7), so the request settles well before `budget.hold_ttl`. The bound is per write, so long streams to a reading client are unaffected.
10. **Hedging (`hedge_after` on a route).** Each attempt runs `open` in its own goroutine. If an attempt has no output (full response, or first chunk) after `hedge_after`, `forward` starts the next target in the plan alongside it, if that is a different target, the retry budget allows one more retry (hedges are always charged) and its breaker allows it; `gateway_hedges_total{target}` counts it. At most two attempts are in flight, and hedges use up plan entries, so a request still makes at most `retry.max_attempts` attempts. The first attempt with output is committed; `abandon` cancels the other with `errLostRace`. A cancelled loser records success in its breaker (it did not fail) and outcome `lost_race`; a loser whose stream opened in the same instant is closed and recorded by `abandon`. Each attempt that failed while the other was still running is a normal failure, and a non-retryable error is returned only once neither attempt can still answer.
11. **Only the winner is billed.** `settle` prices the winner's usage. A cancelled loser may still have cost prompt tokens upstream (providers can bill for a request cancelled after prefill started); the gateway cannot see that, so it is not charged to the team. It is a cost of hedging, bounded by the retry budget and visible as `gateway_hedges_total` times the prompt size.
12. **Shared breaker trips are optional and best effort (`circuit_breaker.shared`, needs Redis).** When a breaker opens on its own outcomes, `publishTrip` announces the target and `open_duration` (a duration, so clock skew does not matter) on `gateway:breaker:open`, in the background so a slow Redis never holds up a request. Every replica runs `ShareBreakers` (started in `cmd/gateway` next to `SweepHolds`), which opens its own breaker for that target with `Breaker.OpenFor` and ignores its own announcements. Only opening is shared: each replica half-opens and probes on its own. A failed publish counts `gateway_redis_errors_total{op="breaker"}`; trips announced while a replica is disconnected are missed, and it still trips on its own outcomes.

## Observability invariants

- Metric labels come from config or fixed sets: team, route or target name, status, outcome, direction. `rl.model` is set only after `resolve` succeeds.
- **`resolve` accepts only routes and `config.Targets`** (every route's targets plus each provider's `models`). Any other `provider/model` is 404 `model_not_found`, so a caller cannot mint new target or model labels or breakers. `New` builds every target and its breaker up front; `/v1/models` lists the same set, narrowed to what the caller's key allows (`Principal.Allows`), and returns 401 without a valid key.
- The access log records IDs, tokens and cost. Never prompt or completion text, never the bearer key.
- **With a store, `observe` queues one ledger row per authenticated request** through `recordUsage` → `usage.Writer.Record`, after `settle`, on every exit path (including 4xx and 5xx). It never blocks: a full queue drops and counts the row. See the [usage README](../usage/README.md).

## Tests

`gateway_test.go` builds a real `Gateway` with `newHarness`: YAML config, `httptest` upstreams (`okUpstream`, `failing`, `counting`) and `miniredis`.

- `TestRequiresAPIKey`, `TestRateLimitedPerKey`, `TestTPMReconciledWithActualUsage`, `TestBudgetHoldsAndSettles`, `TestMetricsExposed`
- `TestCountersExistBeforeFirstIncrement`: attempt, failover and hedge counters exist at 0 for every target before any request, so `rate()` counts an outage's first failures.
- `TestRateLimitHeadersReportTightestBucket`, `TestRateLimitHeadersOmitUnlimitedDimension`, `TestRequestAboveTokenCapacityHasNoRetryAfter`

`failover_test.go`:

- `TestFailsOverOnRetryableError`, `TestDoesNotFailOverOnClientError`
- `TestAdapterRejectionIsInvalidRequest`: an Anthropic translation failure is 400 `invalid_request_error`, never reaches the upstream.
- `TestStreamFailsOverBeforeFirstToken`, `TestMidStreamFailureIsReportedInBand`
- `TestCircuitOpensAndSkipsTarget`, `TestAllTargetsFail`
- `TestFailoverToHealthyTargetIsNotChargedToRetryBudget`: 30% primary errors, a nearly empty retry budget and a healthy fallback: every request succeeds.
- `TestRetryBudgetCapsSameTargetRetries` (single-target route), `TestRetryBudgetChargesAttemptsBeyondTheSecond`

`routing_test.go`:

- `TestWeightedRoutePicksFirstTargetByWeight`: draws from `[0, sum(weights))` via `Gateway.intN`.
- `TestWeightedRouteFallsBackToTheRestOfTheChain`: after the pick, the chain in configured order.
- `TestLeastLatencyRoutePrefersFastestTarget`: each unmeasured target is explored once, then the faster serves; streams are measured apart.

`hedge_test.go`:

- `TestHedgeWinsWhenPrimaryIsSlow` (non-streaming and streaming): the hedge to b answers; a is cancelled upstream, counted `lost_race`, not a breaker failure, not billed.
- `TestNoHedgeWhenPrimaryIsFast`
- `TestHedgeLoserIsRecordedOnceAsSuccess`: a half-open target that loses two hedges uses and then closes both probe slots (seen red with the loser recorded as a failure, and recorded twice).
- `TestAbandonClosesAndRecordsAStreamThatOpenedLate` (seen red without the `Record`).

`models_test.go`:

- `TestUnlistedConcreteModelIsNotFound`: route targets and provider `models` resolve; anything else is 404, never reaches an upstream and never becomes a label.
- `TestModelsListsRoutesAndAllowedTargets`
- `TestModelsRequiresKeyAndFollowsItsAllowlist`: no or wrong key is 401; a key with an allowlist sees only its resolvable models.

`breakers_test.go` (two gateways on one miniredis):

- `TestBreakerTripIsSharedWithOtherReplicas`: a trip on one replica opens the same target's breaker on the other, and only that one (seen red without the publish).
- `TestBreakerTripsStayLocalUnlessShared`: without `shared`, `ShareBreakers` returns at once and never subscribes.

`holds_test.go`:

- `TestSweeperReleasesOrphanedHold`: a hold nobody settles is released after its TTL, counted in `gateway_budget_holds_swept_total`, and `SweepHolds` stops with its context.

`disconnect_test.go`:

- `TestClientDisconnectCancelsUpstreamAndSettlesPartialOutput`: the client hangs up after the first chunk; the upstream sees its request cancelled and the hold settles at the estimated prompt plus the streamed output.
- `TestStreamOutlastingClientWriteTimeoutCompletes`: a stream longer than `timeouts.client_write` completes while the client reads.
- `TestClientThatStopsReadingIsCutOffAndSettles`: a connected client that stops reading is cut off after `timeouts.client_write`; the upstream is cancelled and the hold settles.

`store_test.go` (`newStoreHarness`: `store: postgres`, YAML teams seeded into a fresh Postgres from `storetest`; skipped without Docker):

- `TestKeysAndLimitsComeFromStore`: seeded and store-created keys authenticate; RPM and budget come from the store's team row.
- `TestStoreDownIsServiceUnavailable`: an unreachable store is 503 `service_unavailable`, never 401; counted in `gateway_store_errors_total{op="auth"}`; `/readyz` 503 `postgres unreachable`.
- `TestSweeperCoversStoreTeams`: holds of teams that exist only in Postgres are swept.
- `TestPartitionJobCountsStoreErrors`: a failed partition run is counted in `gateway_store_errors_total{op="partitions"}`; without a store the job returns at once.

`admin_test.go` (store harness, which sets an admin token):

- `TestAdminAPIOnlyWithStoreAndToken`: `/admin` is 404 with `store: config`.
- `TestAdminChangesApplyWithoutRestart`: a team and key made through `/admin` serve traffic; a PATCH to RPM or budget applies to the next request; a revoked key is 401 on the next request.

`ledger_test.go` (store harness):

- `TestLedgerRecordsEveryOutcome`: one row per authenticated request with its status, attempts, serving target, tokens, cost and TTFT, for success, stream, failover, all-failed, 429, 402 and 404; none for a 401.
- `TestFullLedgerQueueNeverDelaysResponses`: with the queue full and no writer, responses are unaffected and overflow is counted.

`reconcile_test.go` (store harness):

- `TestNotReadyUntilFirstReconcilePass`: `/readyz` is 503 before any pass and after a failed one (Redis down); the pass is retried, and the replica turns ready only once the ledger's spend is back in Redis.
- `TestReconcileRestoresSpendAndNeverLowersIt`: after Redis loses the month, a pass restores the ledger total (`gateway_budget_spend_restored_total`, negative drift) and the budget rejects again; once the ledger catches up the next pass raises to it; spend above the ledger is never lowered.

`redis_test.go` (miniredis closed mid-test):

- `TestRedisDownAtAdmissionFailOpenServesUnmetered`: 200, no rate-limit headers, one error each for `ratelimit` and `budget`.
- `TestRedisDownAtAdmissionFailClosedRejects`: 503 `service_unavailable`, upstream never called, `/readyz` 503.
- `TestRedisDownAtSettlementStillServes`: both modes serve the response and count the failed settle; once Redis is back, the sweeper releases the hold.
