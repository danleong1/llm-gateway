# usage

Read README.md in this directory before changing this package. Fix it in the same change if the code it names has moved.

- `Writer.Record` never blocks: a full queue drops and counts the row. Nothing on the request path may wait for Postgres.
- Every row that is not written is counted in `gateway_ledger_rows_dropped_total` with a fixed `reason`.

@README.md
