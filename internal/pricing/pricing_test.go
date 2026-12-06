package pricing

import "testing"

func TestMicros(t *testing.T) {
	for _, tc := range []struct {
		name    string
		price   Price
		in, out int
		want    int64
	}{
		{"whole micro-dollars", Price{Input: 3, Output: 15}, 1000, 100, 4500},
		{"fraction rounds up", Price{Input: 0.15, Output: 0.6}, 7, 0, 2},
		{"one token at a sub-micro price", Price{Input: 0.075}, 1, 0, 1},
		{"exact result is not rounded up", Price{Input: 1.1}, 100, 0, 110},
		{"exact sum of fractions", Price{Input: 0.25, Output: 0.75}, 2, 2, 2},
		{"no tokens", Price{Input: 3, Output: 15}, 0, 0, 0},
		{"free model", Price{}, 1000, 1000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.price.Micros(tc.in, tc.out); got != tc.want {
				t.Errorf("Micros(%d, %d) = %d, want %d", tc.in, tc.out, got, tc.want)
			}
		})
	}
}

func TestTableUnknownTargetIsFree(t *testing.T) {
	table := Table{"a/x": {Input: 1000, Output: 1000}}
	if got := table.Micros("a/x", 2, 3); got != 5000 {
		t.Errorf("known target = %d, want 5000", got)
	}
	if got := table.Micros("ollama/llama3.2", 1_000_000, 1_000_000); got != 0 {
		t.Errorf("unknown target = %d, want 0", got)
	}
}
