package gateway

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/danleong1/llm-gateway/internal/openai"
)

// A client that hangs up mid-stream must cancel the upstream request, so
// nobody pays for tokens no one reads, and the request settles with the
// tokens produced so far.
func TestClientDisconnectCancelsUpstreamAndSettlesPartialOutput(t *testing.T) {
	upstreamCancelled := make(chan struct{})
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"abcdefgh"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(upstreamCancelled)
		case <-time.After(5 * time.Second):
		}
	})
	h := newHarness(t, `
providers: {a: {type: openai, base_url: "{{upstream:a}}"}}
routes: {m: {targets: [a/x]}}
pricing: {a/x: {input: 1000, output: 1000}}
teams: [{id: t, keys: [{id: k, hash: "{{hash}}"}]}]
`, map[string]http.Handler{"a": upstream})

	const body = `{"model":"m","stream":true,"max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", h.srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || !strings.Contains(line, "abcdefgh") {
		t.Fatalf("first event = %q, %v", line, err)
	}
	cancel()

	select {
	case <-upstreamCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("the upstream request was not cancelled after the client disconnected")
	}

	// 8 streamed characters estimate 2 output tokens; the prompt is estimated
	// since no usage was reported.
	parsed, err := openai.ParseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	wantSpent := strconv.Itoa((parsed.EstimatePromptTokens() + 2) * 1000)
	month := "budget:{t}:" + time.Now().UTC().Format("2006-01")
	deadline := time.Now().Add(2 * time.Second)
	for h.mr.HGet(month, "spent") != wantSpent || h.mr.HGet(month, "reserved") != "0" {
		if time.Now().After(deadline) {
			t.Fatalf("spent = %s, reserved = %s; want spent %s for the partial output and the hold released",
				h.mr.HGet(month, "spent"), h.mr.HGet(month, "reserved"), wantSpent)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if want := `gateway_tokens_total{direction="output",target="a/x",team="t"} 2`; !strings.Contains(h.metrics(), want) {
		t.Errorf("metrics missing %s", want)
	}
}
