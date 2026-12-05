# budget

Monthly spend limits per team, enforced across replicas with reserve-then-settle accounting in Redis.

## What it decides

- Whether a request's worst-case cost fits under the team's monthly limit (`Monthly.Reserve`).
- The team's month-to-date position (`State`: spent, reserved, limit) and the share used (`State.Used`).
- How a finished request's hold turns into recorded spend (`Monthly.Settle`).
- Which holds outlived their TTL and are released without a settle (`Monthly.Sweep`).
- Whether Redis lost spend that the Postgres usage ledger kept, and restoring it (`Monthly.Reconcile`).

The estimate to hold is decided outside this package, by `estCostMicros` in `internal/gateway/admission.go`: estimated tokens priced at the most expensive target in the chain.

## Invariants

1. **Money is `int64` micro-dollars** (1 USD = 1,000,000). Never floats. The only float conversions are `monthly_budget_usd` → `Team.MonthlyBudgetMicros` in `config.Parse`, the USD metrics and the 402 message. Postgres stores `BIGINT` micro-dollars and the store sets `MonthlyBudgetMicros` directly.
2. **Admit only if `spent + reserved + estimate <= limit`.** The check and the increment of `reserved` happen in one Lua script (`reserveSrc`), so concurrent requests cannot collectively overspend.
3. **A limit of 0 means unlimited.** The hold is still taken and spend is still tracked.
4. **Every `Reservation` is settled exactly once.** `settle` in the gateway is the only caller of `Monthly.Settle`, and it runs on every path after a hold succeeds, including client disconnects and failed forwards (cost 0).
5. **Every hold is recorded and expires.** `reserveSrc` adds the hold to `<month>:holds` (member = request ID, score = expiry in ms from Redis `TIME` plus `budget.hold_ttl`) and its amount to `<month>:hold_amounts`, in the same script that increments `reserved`.
6. **A hold is released exactly once, by whichever comes first.** `settleSrc` releases the recorded amount only if its `ZREM` removed the hold; `sweepSrc` releases expired holds and removes their records in one script. A late `Settle` after a sweep still adds its cost to `spent` but leaves `reserved` alone, so `reserved` never goes negative.
7. **`budget.hold_ttl` exceeds the longest request.** The default is `Config.MaxRequestDuration` (`timeouts.total × retry.max_attempts` plus `backoff_max` between attempts, plus one `timeouts.client_write` for the last write to a client that stopped reading) plus one minute for admission and settlement; config validation rejects anything not above `MaxRequestDuration`. A shorter TTL would release holds of requests still running and let the team overspend.
8. **The month is fixed at reserve time.** The keys `budget:{<team>}:<YYYY-MM>` (UTC, from `Monthly.now`) are stored in the `Reservation`, so a request that spans midnight on the last day settles against the month it reserved in. `Sweep` covers the current and the previous month for the same reason.
9. **Keys share the team hash tag** and expire 40 days (`monthTTL`) after the last reserve or restore.
10. **Reconcile only raises `spent`.** See below.

## Orphaned holds

A replica that dies between `Reserve` and `Settle` (or whose `Settle` fails because Redis is down) leaves its hold recorded. Every replica runs `Gateway.SweepHolds`, which calls `Monthly.Sweep` for each configured team every `budget.sweep_interval` (default 30s). Sweeps are atomic and idempotent, so replicas sweeping at once do not conflict. One sweep releases at most `sweepBatch` (1000) holds per month key; the rest go on the next tick. Released holds are counted in `gateway_budget_holds_swept_total{team}`.

## Reconciliation with the ledger

With `store: postgres`, the usage ledger is the source of truth for spend and Redis is the fast, admission-time copy. Every replica runs `Gateway.ReconcileBudgets`: at startup, retried every second (`reconcileRetry`) until a pass reconciles every team, then every `postgres.reconcile_interval` (default 5m). `/readyz` is 503 until that first pass completes, so a new replica never admits requests against Redis spend the ledger has not restored yet. Each pass reads each team's `SUM(cost_micros)` for this month from the ledger (`store.MonthSpend`) and calls `Monthly.Reconcile`, whose script (`reconcileSrc`) sets `spent = max(spent, ledger)` in one step:

- **Redis lost the month** (restart without persistence, flushed or expired key): `spent` is restored from the ledger and the key gets its 40-day TTL back. Counted in `gateway_budget_spend_restored_total{team}`.
- **Redis is ahead of the ledger:** normal. Settle adds to `spent` synchronously, but the ledger row is written later in a batch, so the ledger trails Redis by the rows still queued. Nothing changes.
- `gateway_budget_ledger_drift_usd{team}` is Redis `spent` minus the ledger sum before the pass: small and positive when healthy, negative when Redis lost spend.

**Why it only raises, never lowers.** Lowering `spent` to the ledger sum would erase the cost of every request that has settled but whose row is still queued (or was dropped), letting the team spend that money again: an undercount. The ledger only ever contains settled requests, so it never exceeds true spend; raising Redis to it cannot overcount. Raising also composes with settles racing the pass: `reconcileSrc` and `settleSrc` are each atomic, and a raise never removes an increment.

**What it does not cover.** If Redis loses data while replicas are running, admission sees too little spend until the next pass (up to one `reconcile_interval`); only startup is gated by readiness. And if a request settles after the loss and the pass runs before its row is flushed, `max` picks the ledger's older total, so that request's cost is missing until a pass after its row lands. Both gaps close by themselves and never lower `spent`. A row the ledger dropped (`gateway_ledger_rows_dropped_total`) is never restored; Redis still has its cost unless Redis is lost too.

## Owners

| Decision | Owner |
|---|---|
| Fit check and hold | `reserveSrc` via `Monthly.Reserve` |
| Release and record | `settleSrc` via `Monthly.Settle` |
| Release expired holds | `sweepSrc` via `Monthly.Sweep` |
| Restore spend from the ledger (raise only) | `reconcileSrc` via `Monthly.Reconcile` |
| When to reconcile, and the ledger sum | `Gateway.ReconcileBudgets` (gateway) with `store.MonthSpend` |
| When to sweep | `Gateway.SweepHolds` (gateway), started by `cmd/gateway` |
| Hold TTL default and floor | `Config.MaxRequestDuration` (config) |
| Keys and month | `keys` |
| Estimate to hold | `estCostMicros` (gateway) |
| Price per token | `pricing.Price.Micros` (rounds up) |
| When to settle | `settle` (gateway) |

## Tests

`budget_test.go`, against `miniredis` with `Monthly.now` fixed and `mr.SetTime` controlling the time the scripts read:

- `TestReserveSettle`: a second hold that would overcommit returns `ErrExceeded`; settling releases the hold, records only the actual cost, and makes room again.
- `TestUnlimitedStillTracksSpend`: limit 0 admits and records spend.
- `TestConcurrentReservationsNeverOvercommit`: 100 concurrent holds of 30 against 1000; exactly 33 admitted.
- `TestExpiredHoldIsReleasedBySweep`: nothing is swept before the TTL; after it the amount is released and the records are gone.
- `TestSettleBeforeExpiryRemovesHold`: a settled hold is never swept.
- `TestSettleAfterSweepDoesNotDoubleRelease`: a late settle records its cost once and leaves `reserved` alone.
- `TestSweepOnlyReleasesExpiredHolds`, `TestSweepCoversPreviousMonth`
- `TestConcurrentReservesAndSweepsNeverGoNegative`: 200 reserves (half settled, half orphaned) race four sweepers while Redis time moves; `reserved` never goes below 0 and ends at 0.

`reconcile_test.go`:

- `TestReconcileOnlyRaisesSpent`: a lost key is restored with a TTL; Redis behind the ledger is raised; Redis ahead (rows not yet written) is untouched; `reserved` is never touched; nothing spent creates no key.
- `TestConcurrentSettlesAndReconcilesNeverLoseSpend`: 200 settles race 200 reconciles against a lagging ledger; no settle's cost is lost.

Gateway-level coverage: `TestReconcileRestoresSpendAndNeverLowersIt` in `internal/gateway/reconcile_test.go` (real Postgres: after `FLUSHALL` the pass restores the ledger total and the next request is 402; Redis ahead of the ledger is never lowered), `TestBudgetHoldsAndSettles` in `internal/gateway/gateway_test.go` (soft-limit warning header, 402 once spend plus the next hold exceeds the limit) and `TestSweeperReleasesOrphanedHold` in `holds_test.go`.
