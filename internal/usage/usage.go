// Package usage writes the usage ledger: one row per authenticated request,
// queued without blocking the request and inserted into Postgres in batches.
package usage

import (
	"context"
	"log/slog"
	"time"

	"github.com/danleong1/llm-gateway/internal/store"
	"github.com/danleong1/llm-gateway/internal/telemetry"
)

// flushTimeout bounds one batch insert, including the final one at shutdown.
const flushTimeout = 10 * time.Second

// Sink stores a batch of ledger rows. *store.Store is the real one.
type Sink interface {
	InsertUsage(ctx context.Context, rows []store.Usage) error
}

type Options struct {
	Queue         int           // rows waiting to be written; more are dropped
	Batch         int           // rows per insert
	FlushInterval time.Duration // longest a queued row waits for a partial batch
}

// Writer queues rows with Record and writes them from Run.
type Writer struct {
	sink     Sink
	rows     chan store.Usage
	batch    int
	interval time.Duration
	m        *telemetry.Metrics
	log      *slog.Logger
}

func NewWriter(sink Sink, opts Options, m *telemetry.Metrics, log *slog.Logger) *Writer {
	return &Writer{
		sink:     sink,
		rows:     make(chan store.Usage, opts.Queue),
		batch:    opts.Batch,
		interval: opts.FlushInterval,
		m:        m,
		log:      log,
	}
}

// Record queues a row and returns at once. When the queue is full the row is
// dropped and counted: the ledger never slows or fails a response.
func (w *Writer) Record(u store.Usage) {
	select {
	case w.rows <- u:
		w.m.LedgerQueueDepth.Set(float64(len(w.rows)))
	default:
		w.m.LedgerRowsDropped.WithLabelValues("queue_full").Inc()
	}
}

// Run writes queued rows in batches of up to Batch, flushing a partial batch
// every FlushInterval, until ctx is cancelled. It then writes everything still
// queued before returning, so stop it only after the last Record.
func (w *Writer) Run(ctx context.Context) {
	tick := time.NewTicker(w.interval)
	defer tick.Stop()
	batch := make([]store.Usage, 0, w.batch)
	add := func(u store.Usage) {
		batch = append(batch, u)
		if len(batch) >= w.batch {
			batch = w.flush(ctx, batch)
		}
	}
	for {
		select {
		case u := <-w.rows:
			add(u)
		case <-tick.C:
			batch = w.flush(ctx, batch)
		case <-ctx.Done():
			for {
				select {
				case u := <-w.rows:
					add(u)
				default:
					w.flush(ctx, batch)
					return
				}
			}
		}
	}
}

// flush inserts the batch and returns it emptied for reuse. A failed insert
// drops its rows (counted) rather than retrying, so a Postgres outage fills
// the queue and sheds rows instead of holding memory without bound. It runs
// detached from ctx so the shutdown flush is not cancelled with Run.
func (w *Writer) flush(ctx context.Context, batch []store.Usage) []store.Usage {
	if len(batch) == 0 {
		return batch
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
	defer cancel()
	err := w.sink.InsertUsage(ctx, batch)
	w.m.LedgerQueueDepth.Set(float64(len(w.rows)))
	if err != nil {
		w.m.LedgerFlushErrors.Inc()
		w.m.LedgerRowsDropped.WithLabelValues("flush_error").Add(float64(len(batch)))
		w.log.Error("usage ledger flush failed; rows dropped", "rows", len(batch), "err", err)
	} else {
		w.m.LedgerRowsWritten.Add(float64(len(batch)))
	}
	return batch[:0]
}
