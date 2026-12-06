# router

The resilience and routing primitives `forward` uses: a circuit breaker and a latency average per target, one retry budget shared by all requests on a replica, and full-jitter backoff. All state is in memory and per replica; with `circuit_breaker.shared`, replicas also open each other's breakers through Redis pub/sub (`ShareBreakers` in the gateway).

## What it decides

- Whether a target may take traffic now (`Breaker.Allow`) and how its state changes after an outcome (`Breaker.Record`).
- Whether a request may make another attempt at all (`RetryBudget.TryRetry`).
- How long to wait before retrying the same target (`Backoff`).
- How fast a target has been lately, and whether it is due a fresh measurement (`Latency.Average`, `Latency.Explore`), for `least_latency` routes.

Which target each attempt goes to is decided by `attemptPlan` in `internal/gateway/forward.go`. Whether an error is retryable is decided by `classify` there and `providers.IsRetryable`.

## Breaker

States: `Closed` → `Open` → `HalfOpen` → `Closed` (or back to `Open`).

- **Closed → Open** when either:
  - over the last `window`, at least `min_requests` outcomes were recorded and the failure share reaches `failure_rate`. The window is a ring of 10 buckets of `window/10` each and slides one bucket at a time, so outcomes age out continuously and the share never restarts from a handful of samples at a window boundary; or
  - the last `consecutive_failures` outcomes (default 20) all failed. A share over 30s lags a step change: after 20s at 30% errors a hard-down target needs ~8s of failures to pull the share to 50%. A run of failures catches that within milliseconds at load, and at a 30% error rate a run of 20 has odds of about 1 in 10¹⁰ per outcome.
- **Closing clears the window.** Old failures from before the trip would otherwise reopen it.
- **Open → HalfOpen** on the first `Allow` after `open_duration`.
- **HalfOpen** lets `half_open_probes` requests through. All succeed → `Closed`. Any failure → `Open` again.
- A `Record` that arrives while `Open` (a slow request started before the trip) is ignored.
- State changes call `onChange`, which the gateway uses to set `gateway_circuit_state` and log. A trip on the breaker's own outcomes also calls `onTrip`, which the gateway uses to announce it to other replicas when `circuit_breaker.shared` is set.
- **`OpenFor(d)`** opens the breaker for `d` because another replica's breaker for the same target opened. It does not call `onTrip` (no echo), and never shortens an open period already longer than `d`.

## Invariants

1. **Every `Allow` that returns true gets exactly one `Record`.** Half-open probe slots are counted in `Allow`; a missing `Record` leaves a slot used forever. `forward` records `true` when it abandons an attempt during backoff, because that is not the target's fault.
2. **`Record(ok)` means "the target did not fail".** Client errors (4xx that are not retryable), client disconnects and attempts cancelled because a hedge answered first record `true`.
3. **A retry is spent before the attempt and refunded if not sent.** `forward` calls `TryRetry` for every attempt that `chargesRetryBudget` charges, and `Refund` when the target's breaker then refuses it. The first move from a failed target to a different target is free; a retry of the same target and every attempt after the second are charged. So a healthy fallback serves everything the primary fails, upstream load is at most 2x before a breaker opens, and the budget bounds the rest.
4. **`OnRequest` runs once per incoming request.** It deposits `budget_ratio` tokens, capped at `budget_burst`.
5. **Backoff only when retrying the same target.** Moving to a different target is immediate. `Backoff(n, base, max)` returns a uniform random duration in `[0, min(max, base·2^(n-1))]`.
6. **Breakers and latency averages are keyed by `provider/model` target name**, one per entry in `config.Targets`, created once in `gateway.New` (the breaker by `Gateway.newBreaker`), and shared by every route that uses the target.
7. **`Latency` averages successful attempts only**, as `startAttempt` measures them: to the first token for streams, to the full response otherwise, in two separate averages. Each new sample moves the average a fifth of the way. A target with no sample, or none for 30s, is due an exploration; `Explore` hands it to one request and restarts the 30s, so a target that was slow once is measured again instead of being avoided forever.

## Owners

| Decision | Owner |
|---|---|
| Breaker state machine | `Breaker.Allow`, `Breaker.Record`, `Breaker.OpenFor` |
| Sharing trips across replicas | `Gateway.publishTrip`, `Gateway.ShareBreakers` (gateway) |
| Retry admission | `RetryBudget.TryRetry`, `RetryBudget.Refund`, `RetryBudget.OnRequest` |
| Which attempts spend a retry | `chargesRetryBudget` (gateway) |
| Backoff delay | `Backoff` |
| Attempt order, routing strategy | `attemptPlan` (gateway) |
| Recent latency, exploration | `Latency.Observe`, `Latency.Average`, `Latency.Explore` |
| Retryable or not | `classify` (gateway), `providers.IsRetryable` |

## Tests

`router_test.go`, with a fake clock assigned to `Breaker.now` and `Latency.now`:

- `TestBreakerOpensOnFailureRate`: stays closed below `min_requests`, opens at the threshold, allows exactly `half_open_probes`, closes on success, reports `Open, HalfOpen, Closed`.
- `TestBreakerFailedProbeReopens`
- `TestBreakerOldFailuresAgeOut`, `TestBreakerWindowSlidesBucketByBucket`
- `TestBreakerOpensOnConsecutiveFailures`: a success resets the run.
- `TestBreakerOpenForAnotherReplica`: opens for the given time, not `open_duration`; a shorter `OpenFor` is ignored; `onTrip` fires only for the breaker's own trips.
- `TestBreakerTripsSoonAfterMidWindowOutage`: with default config, a target that hard-fails after 20s at 30% errors opens within 20 failures (the tumbling window needed 160).
- `TestBreakerNoFalseTripAtSteadyErrorRate`: 30% errors in runs of 6 for 2 minutes never open the breaker (the tumbling window tripped on the first 10 outcomes after its reset).
- `TestRetryBudget`
- `TestLatencyMovingAverage`, `TestLatencyExploresUnmeasuredAndStaleTargetsOnce`
- `TestBackoffBounds`

Gateway-level coverage in `internal/gateway/failover_test.go`: `TestCircuitOpensAndSkipsTarget`, `TestAllTargetsFail` (attempt plan `a, b, a`).
