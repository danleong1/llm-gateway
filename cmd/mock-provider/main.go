// Command mock-provider is a fake OpenAI-compatible LLM with fault injection.
// It makes failover, circuit-breaker and load tests repeatable without spending
// money on real providers.
//
// Faults are changed at runtime:
//
//	curl -X POST localhost:9000/admin/faults -d '{"error_rate":1,"error_status":503}'
//	curl localhost:9000/admin/faults
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Faults controls how the mock misbehaves.
type Faults struct {
	ErrorRate       float64 `json:"error_rate"`        // 0..1 chance a request fails before any output
	ErrorStatus     int     `json:"error_status"`      // status used for injected failures (default 503)
	LatencyMS       int     `json:"latency_ms"`        // delay before response headers
	TTFTMS          int     `json:"ttft_ms"`           // extra delay before the first streamed token
	TokensPerSec    int     `json:"tokens_per_sec"`    // stream pacing; 0 = as fast as possible
	FailAfterTokens int     `json:"fail_after_tokens"` // drop the stream after N tokens; 0 = never
}

type server struct {
	mu     sync.RWMutex
	faults Faults
}

func main() {
	addr := flag.String("addr", ":9000", "listen address")
	flag.Parse()

	s := &server{faults: Faults{ErrorStatus: 503, TokensPerSec: 200}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.chat)
	mux.HandleFunc("GET /admin/faults", s.getFaults)
	mux.HandleFunc("POST /admin/faults", s.setFaults)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	log.Printf("mock provider listening on %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}

func (s *server) getFaults(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_ = json.NewEncoder(w).Encode(s.faults)
}

func (s *server) setFaults(w http.ResponseWriter, r *http.Request) {
	var f Faults
	if err := json.NewDecoder(r.Body).Decode(&f); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if f.ErrorStatus == 0 {
		f.ErrorStatus = 503
	}
	s.mu.Lock()
	s.faults = f
	s.mu.Unlock()
	log.Printf("faults set: %+v", f)
	_ = json.NewEncoder(w).Encode(f)
}

var words = strings.Fields("the gateway routes every request through a single front door so teams share limits budgets and failover without writing that logic themselves")

func (s *server) chat(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	f := s.faults
	s.mu.RUnlock()

	var req struct {
		Model     string `json:"model"`
		Stream    bool   `json:"stream"`
		MaxTokens int    `json:"max_tokens"`
		Messages  []struct {
			Content any `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "invalid json")
		return
	}

	sleep(r, f.LatencyMS)
	if f.ErrorRate > 0 && rand.Float64() < f.ErrorRate {
		writeErr(w, f.ErrorStatus, "injected failure")
		return
	}

	n := 40
	if req.MaxTokens > 0 && req.MaxTokens < n {
		n = req.MaxTokens
	}
	promptChars := 0
	for _, m := range req.Messages {
		promptChars += len(fmt.Sprint(m.Content))
	}
	usage := map[string]int{"prompt_tokens": promptChars/4 + 1, "completion_tokens": n, "total_tokens": promptChars/4 + 1 + n}
	id := fmt.Sprintf("mock-%d", time.Now().UnixNano())

	if !req.Stream {
		text := make([]string, n)
		for i := range text {
			text[i] = words[i%len(words)]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": id, "object": "chat.completion", "created": time.Now().Unix(), "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "message": map[string]string{"role": "assistant", "content": strings.Join(text, " ")}, "finish_reason": "stop"}},
			"usage":   usage,
		})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		if fl != nil {
			fl.Flush()
		}
	}
	chunk := func(delta map[string]string, finish any) map[string]any {
		return map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	}

	w.WriteHeader(200)
	sleep(r, f.TTFTMS)
	send(chunk(map[string]string{"role": "assistant"}, nil))
	var gap time.Duration
	if f.TokensPerSec > 0 {
		gap = time.Second / time.Duration(f.TokensPerSec)
	}
	for i := 0; i < n; i++ {
		if f.FailAfterTokens > 0 && i == f.FailAfterTokens {
			// Simulate a dropped connection mid-stream.
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		if r.Context().Err() != nil {
			return
		}
		sep := " "
		if i == 0 {
			sep = ""
		}
		send(chunk(map[string]string{"content": sep + words[i%len(words)]}, nil))
		time.Sleep(gap)
	}
	send(chunk(map[string]string{}, "stop"))
	send(map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": req.Model, "choices": []any{}, "usage": usage})
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
}

func sleep(r *http.Request, ms int) {
	if ms <= 0 {
		return
	}
	select {
	case <-time.After(time.Duration(ms) * time.Millisecond):
	case <-r.Context().Done():
	}
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"type": "mock_error", "message": msg}})
}
