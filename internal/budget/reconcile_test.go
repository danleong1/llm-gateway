package budget

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"
)

var reconcileMonth = time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)

func TestReconcileOnlyRaisesSpent(t *testing.T) {
	for _, tc := range []struct {
		name          string
		redisSpent    string // "" = the key is gone
		ledger        int64
		before, after int64
		key           bool
	}{
		{"redis lost the key", "", 500, 0, 500, true},
		{"redis behind the ledger", "300", 500, 300, 500, true},
		{"rows not yet in the ledger", "700", 500, 700, 700, true},
		{"in step", "500", 500, 500, 500, true},
		{"nothing spent anywhere", "", 0, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, mr := setup(t)
			if tc.redisSpent != "" {
				mr.HSet(month, "spent", tc.redisSpent)
				mr.HSet(month, "reserved", "40")
			}
			r, err := m.Reconcile(context.Background(), "search", reconcileMonth, tc.ledger)
			if err != nil {
				t.Fatal(err)
			}
			if r.Before != tc.before || r.After != tc.after {
				t.Errorf("Reconcile = %+v, want before %d after %d", r, tc.before, tc.after)
			}
			if !tc.key {
				if mr.Exists(month) {
					t.Error("reconciling nothing created the budget key")
				}
				return
			}
			if got := mr.HGet(month, "spent"); got != strconv.FormatInt(tc.after, 10) {
				t.Errorf("spent = %s, want %d", got, tc.after)
			}
			if tc.redisSpent != "" && mr.HGet(month, "reserved") != "40" {
				t.Errorf("reserved = %s; reconcile must leave holds alone", mr.HGet(month, "reserved"))
			}
			if tc.redisSpent == "" && mr.TTL(month) <= 0 {
				t.Error("a restored key has no TTL")
			}
		})
	}
}

// Reconciling races settles; since it only ever raises spent, no settle's cost
// is lost: spent ends at least at the sum of every settle.
func TestConcurrentSettlesAndReconcilesNeverLoseSpend(t *testing.T) {
	m, mr := setup(t)
	ctx := context.Background()
	const settles, cost = 200, 7
	holds := make([]*Reservation, settles)
	for i := range holds {
		r, _, err := m.Reserve(ctx, "search", "req-"+strconv.Itoa(i), 0, cost)
		if err != nil {
			t.Fatal(err)
		}
		holds[i] = r
	}

	var wg sync.WaitGroup
	for _, r := range holds {
		wg.Go(func() {
			if err := m.Settle(ctx, r, cost); err != nil {
				t.Error(err)
			}
		})
	}
	for range 4 {
		wg.Go(func() {
			for range 50 {
				// A ledger that has written only some of the settled rows.
				if _, err := m.Reconcile(ctx, "search", reconcileMonth, 100*cost); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if _, err := m.Reconcile(ctx, "search", reconcileMonth, 100*cost); err != nil {
		t.Fatal(err)
	}
	spent, _ := strconv.ParseInt(mr.HGet(month, "spent"), 10, 64)
	if spent < settles*cost {
		t.Errorf("spent = %d, below the %d settled: a reconcile lost spend", spent, settles*cost)
	}
}
