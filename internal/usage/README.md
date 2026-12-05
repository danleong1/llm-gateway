# usage

The usage ledger writer: one row per authenticated request, written to Postgres in batches off the request path. The rows are `store.Usage`; the table is in [store](../store/README.md).

## How a row gets written

1. `observe` (gateway) runs after `settle` on every exit path and calls `Gateway.recordUsage`, which builds the row (status, attempts, `ttft_ms`, `latency_ms`, logical model, serving provider and model, tokens, `cost_micros`, `created_at` = request arrival) and calls `Writer.Record`. Requests that never authenticated (401) have no team and are not recorded.
2. `Writer.Record` puts the row on a bounded channel (`postgres.ledger_queue`, default 10,000) without blocking. If the channel is full the row is dropped and counted.
3. `Writer.Run`, one goroutine per replica started by `cmd/gateway` through `Gateway.WriteLedger`, collects rows into a batch and inserts it with one `COPY` (`store.InsertUsage`) when it reaches `postgres.ledger_batch` (default 500) rows or every `postgres.ledger_flush_interval` (default 1s), whichever comes first.
4. On shutdown (its context cancelled) `Run` drains the channel and writes the rest before returning.

## Invariants

1. **The ledger never blocks or fails a response.** `Record` is a non-blocking send; nothing on the request path waits for Postgres.
2. **Drops are counted, never silent.** `gateway_ledger_rows_dropped_total{reason}`: `queue_full` when `Record` found no room, `flush_error` when a batch insert failed. A failed batch is not retried: during an outage the queue fills and sheds rows rather than growing without bound. `gateway_ledger_flush_errors_total` counts failed inserts.
3. **Each insert is bounded by `flushTimeout` (10s)** and runs detached from `Run`'s context, so the final flush at shutdown is not cancelled with it.
4. **Stop the writer only after the HTTP server has drained**, so no request records into a writer that has stopped, and before the Postgres pool closes. `cmd/gateway` does both.
5. Metric labels are fixed: `reason` is `queue_full` or `flush_error`. `gateway_ledger_queue_depth` and `gateway_ledger_rows_written_total` have none.

The ledger can therefore lag Redis (rows still queued) or miss rows (dropped). Budget reconciliation is built for both: it only ever raises Redis `spent` to the ledger sum. See the [budget README](../budget/README.md#reconciliation-with-the-ledger).

## Tests

`usage_test.go`:

- `TestFullQueueDropsWithoutBlocking`, `TestStuckInsertNeverBlocksRecord`: `Record` returns at once with no writer or a stuck insert; overflow is counted as `queue_full`.
- `TestFlushesOnBatchSizeThenOnShutdown`, `TestFlushesPartialBatchOnInterval`
- `TestFailedFlushIsCountedAndWriterContinues`
- `TestShutdownFlushesQueuedRowsToPostgres`: real Postgres; every field round-trips, `ttft_ms` is NULL when absent.

Gateway level, real Postgres (`internal/gateway/ledger_test.go`):

- `TestLedgerRecordsEveryOutcome`: success, stream (TTFT set), failover (2 attempts, the serving target), all failed (502), 429, 402 and 404 rows with their status, attempts, tokens and cost; no row for a 401.
- `TestFullLedgerQueueNeverDelaysResponses`
