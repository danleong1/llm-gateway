# ratelimit

Requests-per-minute and tokens-per-minute limits shared by every gateway replica, kept as token buckets in Redis.

## What it decides

- Whether a request may proceed now, given every bucket it draws from (`Limiter.Take`).
- How long the caller should wait when it may not (`Decision.RetryAfter`).
- Whether a request can never fit, because its cost exceeds a bucket's capacity (`ErrExceedsCapacity`).
- How a bucket changes once real usage is known (`Limiter.Adjust`).

Which buckets a request draws from is decided outside this package, by `rateBuckets` in `internal/gateway/admission.go`.

## Invariants

1. **All or none.** `take.lua` reads and refills every bucket, then charges all of them only if each can afford its cost. A refused request changes nothing.
2. **One script call per request.** The gateway calls `Take` once with every bucket (team RPM, team TPM, key RPM, key TPM). Two separate `Take` calls would let two replicas each pass one check and both spend the last slot.
3. **Redis server time only.** `take.lua` reads `redis.call('TIME')`. No gateway clock is passed in, so replica clock skew does not matter.
4. **Keys share the team hash tag.** Every key is `rl:{<team>}:...`, so a multi-key script runs on one Cluster slot.
5. **Refill is lazy.** The level is recomputed from elapsed time on each call; there is no background refiller. Keys expire once they would be full again, plus 60s.
6. **Adjust can go negative.** A negative delta charges an under-estimate and may push the level below zero, which delays the team's next request. Positive deltas are capped at capacity.
7. **Adjust never creates a bucket.** If the key is gone (expired), `adjust.lua` does nothing.

## Owners

| Decision | Owner |
|---|---|
| Bucket math, atomic charge | `take.lua` via `Limiter.Take` |
| Reconciliation | `adjust.lua` via `Limiter.Adjust` |
| Refill rate | `Bucket.refillPerMs` (capacity per minute) |
| Bucket list and key names | `rateBuckets` (gateway) |
| `x-ratelimit-remaining-*` headers from `Decision.Remaining` | `setRateLimitHeaders` (gateway) |
| TPM refund after a response | `refundTokens` (gateway) |

## Changing this package

- New limit kinds are new buckets in the same `Take` call. Do not add a second script call on the request path.
- Keep the script's return shape (`{1, remaining...}` or `{0, retry_after_ms}`) in step with `Take`.
- If you change how cost or refill is computed, change it in the Lua script, not in Go before the call.

## Tests

`ratelimit_test.go`, against `miniredis` with `mr.SetTime` controlling the time the script reads:

- `TestTakeUntilEmptyThenRefill`: drain, `RetryAfter`, refill after time moves.
- `TestAllOrNothing`: a refused TPM charge leaves RPM untouched.
- `TestAdjustRefundsAndCharges`: refunds make room; debt refuses the next request.
- `TestCostAboveCapacity`: `ErrExceedsCapacity`.
- `TestConcurrentTakersNeverOverAdmit`: 200 goroutines race for 50 slots; exactly 50 win.

Gateway-level coverage: `TestRateLimitedPerKey` and `TestTPMReconciledWithActualUsage` in `internal/gateway/gateway_test.go`.
