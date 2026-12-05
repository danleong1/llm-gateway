package usage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/danleong1/llm-gateway/internal/store"
	"github.com/danleong1/llm-gateway/internal/store/storetest"
	"github.com/danleong1/llm-gateway/internal/telemetry"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestMain(m *testing.M) { storetest.Main(m) }

// recordingSink captures batches. While block is open-ended, inserts wait on it.
type recordingSink struct {
	mu      sync.Mutex
	batches [][]store.Usage
	err     error
	block   chan struct{}
	flushed chan int
}

func newRecordingSink() *recordingSink { return &recordingSink{flushed: make(chan int, 100)} }

func (s *recordingSink) InsertUsage(_ context.Context, rows []store.Usage) error {
	if s.block != nil {
		<-s.block
	}
	s.mu.Lock()
	err := s.err
	if err == nil {
		s.batches = append(s.batches, append([]store.Usage(nil), rows...))
	}
	s.mu.Unlock()
	s.flushed <- len(rows)
	return err
}

func (s *recordingSink) waitFlush(t *testing.T) int {
	t.Helper()
	select {
	case n := <-s.flushed:
		return n
	case <-time.After(5 * time.Second):
		t.Fatal("no flush within 5s")
		return 0
	}
}

func newTestWriter(sink Sink, opts Options) (*Writer, *telemetry.Metrics) {
	m := telemetry.NewMetrics()
	return NewWriter(sink, opts, m, slog.New(slog.NewTextHandler(io.Discard, nil))), m
}

func row(i int) store.Usage {
	return store.Usage{RequestID: fmt.Sprintf("r%02d", i), TeamID: "t", KeyID: "k", LogicalModel: "m", Status: 200, CreatedAt: time.Now()}
}

// run starts w.Run and returns a function that stops it and waits.
func run(w *Writer) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
	}
}

func TestFullQueueDropsWithoutBlocking(t *testing.T) {
	w, m := newTestWriter(newRecordingSink(), Options{Queue: 2, Batch: 2, FlushInterval: time.Hour})
	start := time.Now()
	for i := range 5 {
		w.Record(row(i))
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Record blocked for %s with no writer running", elapsed)
	}
	if got := testutil.ToFloat64(m.LedgerRowsDropped.WithLabelValues("queue_full")); got != 3 {
		t.Errorf("dropped = %v, want 3", got)
	}
	if got := testutil.ToFloat64(m.LedgerQueueDepth); got != 2 {
		t.Errorf("queue depth = %v, want 2", got)
	}
}

// While an insert is stuck, Record keeps returning at once and sheds rows.
func TestStuckInsertNeverBlocksRecord(t *testing.T) {
	sink := newRecordingSink()
	sink.block = make(chan struct{})
	w, m := newTestWriter(sink, Options{Queue: 4, Batch: 1, FlushInterval: time.Hour})
	stop := run(w)

	start := time.Now()
	for i := range 50 {
		w.Record(row(i))
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Record blocked for %s behind a stuck insert", elapsed)
	}
	if got := testutil.ToFloat64(m.LedgerRowsDropped.WithLabelValues("queue_full")); got < 40 {
		t.Errorf("dropped = %v, want most of the 50 rows", got)
	}
	close(sink.block)
	stop()
}

func TestFlushesOnBatchSizeThenOnShutdown(t *testing.T) {
	sink := newRecordingSink()
	w, m := newTestWriter(sink, Options{Queue: 100, Batch: 3, FlushInterval: time.Hour})
	stop := run(w)
	for i := range 7 {
		w.Record(row(i))
	}
	if a, b := sink.waitFlush(t), sink.waitFlush(t); a != 3 || b != 3 {
		t.Fatalf("batches of %d and %d, want 3 and 3 on size alone", a, b)
	}
	stop()
	if n := sink.waitFlush(t); n != 1 {
		t.Fatalf("shutdown flush of %d rows, want the 1 left", n)
	}
	if got := testutil.ToFloat64(m.LedgerRowsWritten); got != 7 {
		t.Errorf("written = %v, want 7", got)
	}
	if got := testutil.ToFloat64(m.LedgerQueueDepth); got != 0 {
		t.Errorf("queue depth = %v after shutdown, want 0", got)
	}
}

func TestFlushesPartialBatchOnInterval(t *testing.T) {
	sink := newRecordingSink()
	w, _ := newTestWriter(sink, Options{Queue: 100, Batch: 100, FlushInterval: 10 * time.Millisecond})
	stop := run(w)
	defer stop()
	w.Record(row(1))
	if n := sink.waitFlush(t); n != 1 {
		t.Errorf("interval flush of %d rows, want 1", n)
	}
}

func TestFailedFlushIsCountedAndWriterContinues(t *testing.T) {
	sink := newRecordingSink()
	sink.err = errors.New("connection refused")
	w, m := newTestWriter(sink, Options{Queue: 100, Batch: 2, FlushInterval: time.Hour})
	stop := run(w)
	w.Record(row(1))
	w.Record(row(2))
	sink.waitFlush(t)
	if got := testutil.ToFloat64(m.LedgerFlushErrors); got != 1 {
		t.Errorf("flush errors = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.LedgerRowsDropped.WithLabelValues("flush_error")); got != 2 {
		t.Errorf("dropped by flush error = %v, want 2", got)
	}

	sink.mu.Lock()
	sink.err = nil
	sink.mu.Unlock()
	w.Record(row(3))
	w.Record(row(4))
	sink.waitFlush(t)
	stop()
	if got := testutil.ToFloat64(m.LedgerRowsWritten); got != 2 {
		t.Errorf("written = %v after recovery, want 2", got)
	}
}

// Rows queued before shutdown all reach Postgres, with every field intact.
func TestShutdownFlushesQueuedRowsToPostgres(t *testing.T) {
	st := storetest.New(t)
	w, _ := newTestWriter(st, Options{Queue: 100, Batch: 1000, FlushInterval: time.Hour})
	at := time.Now().UTC().Truncate(time.Microsecond)
	ttft := int64(42)
	want := store.Usage{
		RequestID: "r00", TeamID: "t", KeyID: "k", LogicalModel: "smart", Provider: "mock", Model: "large",
		PromptTokens: 11, CompletionTokens: 7, CostMicros: 1234, Status: 502, Attempts: 3,
		TTFTMillis: &ttft, LatencyMillis: 900, CreatedAt: at,
	}
	w.Record(want)
	for i := 1; i < 25; i++ {
		u := row(i)
		u.CreatedAt = at
		w.Record(u)
	}

	stop := run(w)
	stop()

	rows := storetest.UsageRows(t, st)
	if len(rows) != 25 {
		t.Fatalf("%d rows in Postgres after shutdown, want 25", len(rows))
	}
	got := rows[0]
	if got.TTFTMillis == nil || *got.TTFTMillis != 42 || !got.CreatedAt.Equal(at) {
		t.Fatalf("row 0 = %+v", got)
	}
	got.TTFTMillis, want.TTFTMillis = nil, nil
	got.CreatedAt, want.CreatedAt = time.Time{}, time.Time{}
	if got != want {
		t.Errorf("row 0 = %+v, want %+v", got, want)
	}
	if rows[1].TTFTMillis != nil {
		t.Errorf("a row without ttft stored %d, want NULL", *rows[1].TTFTMillis)
	}
}
