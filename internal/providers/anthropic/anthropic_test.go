package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/danleong1/llm-gateway/internal/openai"
	"github.com/danleong1/llm-gateway/internal/providers"
)

func parse(t *testing.T, body string) *openai.Request {
	t.Helper()
	r, err := openai.ParseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestTranslateRequest(t *testing.T) {
	r := parse(t, `{
		"model": "smart",
		"stop": "END",
		"temperature": 0.2,
		"messages": [
			{"role": "system", "content": "Be brief."},
			{"role": "user", "content": "Hi"},
			{"role": "user", "content": [{"type": "text", "text": "there"}]},
			{"role": "assistant", "content": "Hello!"},
			{"role": "developer", "content": "No emoji."},
			{"role": "user", "content": "Bye"}
		]}`)

	got, err := translateRequest(r, "claude-haiku-5-5", 512, true)
	if err != nil {
		t.Fatal(err)
	}
	if got.System != "Be brief.\n\nNo emoji." {
		t.Errorf("system = %q", got.System)
	}
	want := []message{
		{"user", []contentBlock{{Type: "text", Text: "Hi\n\nthere"}}},
		{"assistant", []contentBlock{{Type: "text", Text: "Hello!"}}},
		{"user", []contentBlock{{Type: "text", Text: "Bye"}}},
	}
	if !reflect.DeepEqual(got.Messages, want) {
		t.Errorf("messages = %+v", got.Messages)
	}
	if got.MaxTokens != 512 || !got.Stream || got.Model != "claude-haiku-5-5" {
		t.Errorf("max_tokens=%d stream=%v model=%q", got.MaxTokens, got.Stream, got.Model)
	}
	if !reflect.DeepEqual(got.StopSequences, []string{"END"}) || *got.Temperature != 0.2 {
		t.Errorf("stop=%v temperature=%v", got.StopSequences, *got.Temperature)
	}
}

func TestTranslateRequestRejectsUnknownRole(t *testing.T) {
	r := parse(t, `{"model":"m","messages":[{"role":"user","content":"x"},{"role":"function","name":"f","content":"y"}]}`)
	_, err := translateRequest(r, "m", 100, false)
	var pe *providers.Error
	if !errors.As(err, &pe) || pe.Status != 400 || pe.Retryable {
		t.Fatalf("want non-retryable 400, got %v", err)
	}
}

func TestChat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "k" || r.Header.Get("anthropic-version") == "" {
			t.Errorf("missing auth headers")
		}
		_, _ = io.WriteString(w, `{"id":"msg_1","model":"claude-x","content":[{"type":"text","text":"Hi!"}],
			"stop_reason":"max_tokens","usage":{"input_tokens":10,"output_tokens":3}}`)
	}))
	defer srv.Close()

	p := New("anthropic", srv.URL, "k", srv.Client(), 256)
	resp, err := p.Chat(context.Background(), &providers.Request{Model: "claude-x", Body: parse(t, `{"model":"m","messages":[{"role":"user","content":"hey"}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	var cc openai.ChatCompletion
	if err := json.Unmarshal(resp.Body, &cc); err != nil {
		t.Fatal(err)
	}
	if c := cc.Choices[0].Message.Content; c == nil || *c != "Hi!" || cc.Choices[0].FinishReason != "length" {
		t.Errorf("choice = %+v", cc.Choices[0])
	}
	if resp.Usage.PromptTokens != 10 || resp.Usage.CompletionTokens != 3 || resp.Usage.TotalTokens != 13 {
		t.Errorf("usage = %+v", resp.Usage)
	}
}

const streamBody = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","model":"claude-x","usage":{"input_tokens":12,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: ping
data: {"type":"ping"}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" world"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}

event: message_stop
data: {"type":"message_stop"}

`

func TestStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, streamBody)
	}))
	defer srv.Close()

	p := New("anthropic", srv.URL, "k", srv.Client(), 256)
	st, err := p.Stream(context.Background(), &providers.Request{Model: "claude-x", Body: parse(t, `{"model":"m","stream":true,"messages":[{"role":"user","content":"hey"}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var chunks []openai.ChatChunk
	var text strings.Builder
	var usage *openai.Usage
	for {
		c, err := st.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		text.WriteString(c.Text)
		if c.Usage != nil {
			usage = c.Usage
		}
		var cc openai.ChatChunk
		if err := json.Unmarshal(c.Data, &cc); err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, cc)
	}

	// role, "Hello", " world", finish, usage
	if len(chunks) != 5 {
		t.Fatalf("got %d chunks: %+v", len(chunks), chunks)
	}
	if chunks[0].Choices[0].Delta.Role != "assistant" {
		t.Errorf("first chunk should carry the role")
	}
	if fr := chunks[3].Choices[0].FinishReason; fr == nil || *fr != "stop" {
		t.Errorf("finish chunk = %+v", chunks[3])
	}
	if text.String() != "Hello world" {
		t.Errorf("text = %q", text.String())
	}
	if usage == nil || usage.PromptTokens != 12 || usage.CompletionTokens != 4 {
		t.Errorf("usage = %+v", usage)
	}
	if chunks[1].ID != "msg_1" || chunks[1].Object != "chat.completion.chunk" {
		t.Errorf("chunk ids not carried: %+v", chunks[1])
	}
}

func TestStreamErrorEvent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n")
	}))
	defer srv.Close()

	p := New("anthropic", srv.URL, "k", srv.Client(), 256)
	st, err := p.Stream(context.Background(), &providers.Request{Model: "m", Body: parse(t, `{"model":"m","messages":[{"role":"user","content":"x"}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.Next()
	if !providers.IsRetryable(err) {
		t.Fatalf("overloaded_error should be retryable, got %v", err)
	}
}

func TestTranslateRequestDropsEmptyTurns(t *testing.T) {
	r := parse(t, `{"model":"m","messages":[{"role":"user","content":"a"},{"role":"assistant","content":""},{"role":"user","content":"b"}]}`)
	got, err := translateRequest(r, "m", 100, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []message{{"user", []contentBlock{{Type: "text", Text: "a\n\nb"}}}}
	if !reflect.DeepEqual(got.Messages, want) {
		t.Errorf("messages = %+v", got.Messages)
	}
}

func TestChatRejectsInvalidToolArgumentsBeforeCallingUpstream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("upstream must not be called")
	}))
	defer srv.Close()

	p := New("anthropic", srv.URL, "k", srv.Client(), 256)
	body := parse(t, `{"model":"m","tools":[{"type":"function","function":{"name":"f"}}],"messages":[
		{"role":"user","content":"x"},
		{"role":"assistant","tool_calls":[{"id":"t1","type":"function","function":{"name":"f","arguments":"not json"}}]}]}`)
	_, err := p.Chat(context.Background(), &providers.Request{Model: "m", Body: body})
	var pe *providers.Error
	if !errors.As(err, &pe) || pe.Status != http.StatusBadRequest || pe.Retryable || pe.Provider != "anthropic" {
		t.Fatalf("want non-retryable 400 from anthropic, got %v", err)
	}
}

// Chunk.Text feeds the gateway's output estimate when a stream breaks before
// usage arrives, so it counts tool-call arguments as well as content.
func TestStreamTextCountsToolArguments(t *testing.T) {
	var text strings.Builder
	for _, c := range replayStream(t, "testdata/streams/text_then_tool_use.anthropic.sse") {
		text.WriteString(c.Text)
	}
	if want := `Let me check the weather.{"city": "Paris"}`; text.String() != want {
		t.Errorf("text = %q, want %q", text.String(), want)
	}
}

func TestStreamRejectsInputDeltaForNonToolBlock(t *testing.T) {
	body := io.NopCloser(strings.NewReader(`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}

`))
	st := &stream{name: "anthropic", body: body, sse: providers.NewSSEReader(body)}
	_, err := st.Next()
	if !providers.IsRetryable(err) || !strings.Contains(err.Error(), "not a tool_use block") {
		t.Fatalf("want retryable protocol error, got %v", err)
	}
}
