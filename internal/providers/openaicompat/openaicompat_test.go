package openaicompat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/danleong1/llm-gateway/internal/openai"
	"github.com/danleong1/llm-gateway/internal/providers"
)

func mustParse(t *testing.T, body string) *openai.Request {
	t.Helper()
	r, err := openai.ParseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestStreamRewritesModelAndRequestsUsage(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"Hel"}}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"lo"}}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`+"\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := New("test", srv.URL, "", srv.Client())
	body := mustParse(t, `{"model":"smart","stream":true,"seed":7,"messages":[{"role":"user","content":"hi"}]}`)
	st, err := p.Stream(context.Background(), &providers.Request{Model: "llama3.2", Body: body})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var text string
	var usage *openai.Usage
	for {
		c, err := st.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		text += c.Text
		if c.Usage != nil {
			usage = c.Usage
			if !c.UsageOnly {
				t.Error("usage chunk with empty choices should be UsageOnly")
			}
		}
	}
	if text != "Hello" {
		t.Errorf("text = %q", text)
	}
	if usage == nil || usage.TotalTokens != 5 {
		t.Errorf("usage = %+v", usage)
	}
	if got["model"] != "llama3.2" {
		t.Errorf("upstream model = %v", got["model"])
	}
	if got["seed"] != float64(7) {
		t.Errorf("unknown field seed not passed through: %v", got["seed"])
	}
	if so, _ := got["stream_options"].(map[string]any); so["include_usage"] != true {
		t.Errorf("stream_options = %v", got["stream_options"])
	}
}

// Tool-call argument fragments are output too: if the stream breaks before the
// usage chunk, they are what the gateway estimates completion tokens from.
func TestStreamCountsToolCallArgumentsAsText(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"On it."}}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":""}}]}}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":"}}]}}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"paris\"}"}}]}}]}`+"\n\n")
	}))
	defer srv.Close()

	p := New("test", srv.URL, "", srv.Client())
	st, err := p.Stream(context.Background(), &providers.Request{Model: "m", Body: mustParse(t, `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var text string
	for {
		c, err := st.Next()
		if err != nil {
			if !providers.IsRetryable(err) {
				t.Fatalf("want the retryable broken-stream error, got %v", err)
			}
			break
		}
		text += c.Text
	}
	if want := `On it.{"q":"paris"}`; text != want {
		t.Errorf("text = %q, want %q", text, want)
	}
}

func TestChatClassifiesErrors(t *testing.T) {
	for _, tc := range []struct {
		status    int
		retryable bool
	}{
		{http.StatusBadRequest, false},
		{http.StatusTooManyRequests, true},
		{http.StatusServiceUnavailable, true},
		{529, true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, `{"error":{"message":"nope"}}`)
		}))
		p := New("test", srv.URL, "", srv.Client())
		_, err := p.Chat(context.Background(), &providers.Request{Model: "m", Body: mustParse(t, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`)})
		srv.Close()

		var pe *providers.Error
		if err == nil || !errors.As(err, &pe) {
			t.Fatalf("status %d: want *providers.Error, got %v", tc.status, err)
		}
		if pe.Retryable != tc.retryable || pe.Message != "nope" {
			t.Errorf("status %d: retryable=%v msg=%q", tc.status, pe.Retryable, pe.Message)
		}
	}
}
