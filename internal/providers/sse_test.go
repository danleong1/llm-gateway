package providers

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestSSEReader(t *testing.T) {
	in := ": keep-alive\n\n" +
		"event: message_start\ndata: {\"a\":1}\n\n" +
		"data: line1\ndata: line2\n\n" +
		"data: [DONE]" // no trailing blank line
	r := NewSSEReader(strings.NewReader(in))

	want := []struct{ event, data string }{
		{"message_start", `{"a":1}`},
		{"", "line1\nline2"},
		{"", "[DONE]"},
	}
	for i, w := range want {
		ev, data, err := r.Next()
		if err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
		if ev != w.event || string(data) != w.data {
			t.Fatalf("event %d = (%q, %q), want (%q, %q)", i, ev, data, w.event, w.data)
		}
	}
	if _, _, err := r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("want io.EOF, got %v", err)
	}
}
