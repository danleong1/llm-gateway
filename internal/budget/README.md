# budget

Monthly spend limits per team, enforced across replicas with reserve-then-settle accounting in Redis.

## What it decides

- Whether a request's worst-case cost fits under the team's monthly limit (`Monthly.Reserve`).
- The team's month-to-date position (`State`: spent, reserved, limit) and the share used (`State.Used`).
- How a finished request's hold turns into recorded spend (`Monthly.Settle`).

The estimate to hold is decided outside this package, by `estCostMicros` in `internal/gateway/admission.go`: estimated tokens priced at the most expensive target in the chain.

## Invariants

1. **Money is `int64` micro-dollars** (1 USD = 1,000,000). Never floats. The only float conversions are `Team.BudgetMicros` at config load and the `gateway_cost_usd_total` metric.
2. **Admit only if `spent + reserved + estimate <= limit`.** The check and the increment of `reserved` happen in one Lua script (`reserveSrc`), so concurrent requests cannot collectively overspend.
3. **A limit of 0 means unlimited.** The hold is still taken and spend is still tracked.
4. **Every `Reservation` is settled exactly once.** `settle` in the gateway is the only caller of `Monthly.Settle`, and it runs on every path after a hold succeeds, including client disconnects and failed forwards (cost 0).
5. **Settle releases the original estimate.** `settleSrc` subtracts `Reservation.Estimate` from `reserved` and adds the actual cost to `spent`. Never settle with a recomputed estimate.
6. **The month is fixed at reserve time.** The key `budget:{<team>}:<YYYY-MM>` (UTC, from `Monthly.now`) is stored in the `Reservation`, so a request that spans midnight on the last day settles against the month it reserved in.
7. **Keys share the team hash tag** and expire 40 days after the last reserve.

## Known gap

A replica that crashes between `Reserve` and `Settle` leaves its hold in `reserved` until the key expires. Releasing orphaned holds is on the README roadmap.

## Owners

| Decision | Owner |
|---|---|
| Fit check and hold | `reserveSrc` via `Monthly.Reserve` |
| Release and record | `settleSrc` via `Monthly.Settle` |
| Key and month | `Monthly.key` |
| Estimate to hold | `estCostMicros` (gateway) |
| Price per token | `pricing.Price.Micros` (rounds up) |
| When to settle | `settle` (gateway) |

## Tests

`budget_test.go`, against `miniredis` with `Monthly.now` fixed:

- `TestReserveSettle`: a second hold that would overcommit returns `ErrExceeded`; settling releases the hold, records only the actual cost, and makes room again.
- `TestUnlimitedStillTracksSpend`: limit 0 admits and records spend.
- `TestConcurrentReservationsNeverOvercommit`: 100 concurrent holds of 30 against 1000; exactly 33 admitted.

Gateway-level coverage: `TestBudgetHoldsAndSettles` in `internal/gateway/gateway_test.go` (soft-limit warning header, 402 once spend plus the next hold exceeds the limit).
