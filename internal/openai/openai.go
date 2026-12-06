// Package openai holds the OpenAI chat-completions wire types that the gateway
// speaks to its clients. Every provider adapter translates to and from these.
package openai

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Message is one chat message. Content is kept raw because OpenAI allows either
// a string or an array of content parts, and null beside assistant tool calls.
type Message struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`   // assistant
	ToolCallID string          `json:"tool_call_id,omitempty"` // tool
}

// ToolCall is one function call made by an assistant message.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall names a function and carries its arguments as a JSON string.
type FunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments"`
}

// Tool is one entry of the request's tools list.
type Tool struct {
	Type     string             `json:"type"`
	Function FunctionDefinition `json:"function"`
}

type FunctionDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"` // JSON Schema
}

// ToolChoice is a decoded tool_choice. Mode is "none", "auto", "required" or
// "function" (with FunctionName set), and empty when the client sent none.
type ToolChoice struct {
	Mode         string
	FunctionName string
}

// Text returns the message content as plain text, keeping only text parts.
func (m Message) Text() string {
	if len(m.Content) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(m.Content, &s); err == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(m.Content, &parts); err != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		if p.Type == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// ChatRequest is the subset of the request body the gateway itself reads.
type ChatRequest struct {
	Model               string          `json:"model"`
	Messages            []Message       `json:"messages"`
	Stream              bool            `json:"stream,omitempty"`
	StreamOptions       *StreamOptions  `json:"stream_options,omitempty"`
	MaxTokens           *int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int            `json:"max_completion_tokens,omitempty"`
	Temperature         *float64        `json:"temperature,omitempty"`
	TopP                *float64        `json:"top_p,omitempty"`
	Stop                json.RawMessage `json:"stop,omitempty"`
	Tools               []Tool          `json:"tools,omitempty"`
	ToolChoice          json.RawMessage `json:"tool_choice,omitempty"`
	ParallelToolCalls   *bool           `json:"parallel_tool_calls,omitempty"`
}

// Request is a parsed client request. Raw keeps every top-level field of the
// original body so OpenAI-compatible upstreams also receive fields the gateway
// does not model (response_format, seed, ...).
type Request struct {
	ChatRequest
	Raw map[string]json.RawMessage
}

func ParseRequest(body []byte) (*Request, error) {
	var r Request
	if err := json.Unmarshal(body, &r.ChatRequest); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, &r.Raw); err != nil {
		return nil, err
	}
	if r.Model == "" {
		return nil, errors.New("model is required")
	}
	if len(r.Messages) == 0 {
		return nil, errors.New("messages must not be empty")
	}
	return &r, nil
}

// MaxOutputTokens returns the client's output cap, or 0 when unset.
func (r *Request) MaxOutputTokens() int {
	if r.MaxCompletionTokens != nil {
		return *r.MaxCompletionTokens
	}
	if r.MaxTokens != nil {
		return *r.MaxTokens
	}
	return 0
}

// EstimatePromptTokens approximates the prompt size before calling a provider,
// at roughly four characters per token plus per-message overhead, counting
// tool definitions and tool calls as well as text. Exact counts differ per
// tokenizer; the estimate is reconciled with real usage afterwards.
func (r *Request) EstimatePromptTokens() int {
	n := 3
	for _, m := range r.Messages {
		chars := len(m.Text()) + len(m.ToolCallID)
		for _, call := range m.ToolCalls {
			chars += len(call.ID) + len(call.Function.Name) + len(call.Function.Arguments)
		}
		n += 4 + chars/4
	}
	for _, t := range r.Tools {
		n += (len(t.Function.Name) + len(t.Function.Description) + len(t.Function.Parameters)) / 4
	}
	return n
}

// WantsUsage reports whether a streaming client asked for the final usage chunk.
func (r *Request) WantsUsage() bool {
	return r.StreamOptions != nil && r.StreamOptions.IncludeUsage
}

// StopSequences decodes stop, which may be a string or an array of strings.
func (r *Request) StopSequences() []string {
	if len(r.Stop) == 0 || string(r.Stop) == "null" {
		return nil
	}
	var one string
	if err := json.Unmarshal(r.Stop, &one); err == nil {
		return []string{one}
	}
	var many []string
	_ = json.Unmarshal(r.Stop, &many)
	return many
}

// DecodeToolChoice decodes tool_choice, which may be "none", "auto",
// "required" or {"type":"function","function":{"name":...}}.
func (r *Request) DecodeToolChoice() (ToolChoice, error) {
	if len(r.ToolChoice) == 0 || string(r.ToolChoice) == "null" {
		return ToolChoice{}, nil
	}
	var mode string
	if err := json.Unmarshal(r.ToolChoice, &mode); err == nil {
		switch mode {
		case "none", "auto", "required":
			return ToolChoice{Mode: mode}, nil
		}
		return ToolChoice{}, fmt.Errorf("tool_choice %q is not supported", mode)
	}
	var named struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(r.ToolChoice, &named); err != nil {
		return ToolChoice{}, fmt.Errorf("tool_choice: %w", err)
	}
	if named.Type != "function" || named.Function.Name == "" {
		return ToolChoice{}, errors.New(`tool_choice object must be {"type":"function","function":{"name":...}}`)
	}
	return ToolChoice{Mode: "function", FunctionName: named.Function.Name}, nil
}

type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ChatCompletion is a non-streaming response.
type ChatCompletion struct {
	ID      string             `json:"id"`
	Object  string             `json:"object"`
	Created int64              `json:"created"`
	Model   string             `json:"model"`
	Choices []CompletionChoice `json:"choices"`
	Usage   *Usage             `json:"usage,omitempty"`
}

type CompletionChoice struct {
	Index        int              `json:"index"`
	Message      AssistantMessage `json:"message"`
	FinishReason string           `json:"finish_reason"`
}

// AssistantMessage is a response message. Content is null when the model only
// called tools.
type AssistantMessage struct {
	Role      string     `json:"role"`
	Content   *string    `json:"content"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
}

// ChatChunk is one server-sent event of a streaming response.
type ChatChunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []ChunkChoice `json:"choices"`
	Usage   *Usage        `json:"usage,omitempty"`
}

type ChunkChoice struct {
	Index        int     `json:"index"`
	Delta        Delta   `json:"delta"`
	FinishReason *string `json:"finish_reason"`
}

type Delta struct {
	Role      string          `json:"role,omitempty"`
	Content   string          `json:"content,omitempty"`
	ToolCalls []ToolCallDelta `json:"tool_calls,omitempty"`
}

// ToolCallDelta is one fragment of a streamed tool call. Index identifies the
// call across chunks; ID, Type and the function name arrive only in its first
// fragment, and later fragments append to its arguments.
type ToolCallDelta struct {
	Index    int          `json:"index"`
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Function FunctionCall `json:"function"`
}

type ErrorDetail struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

// WriteError writes an OpenAI-shaped error response.
func WriteError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(ErrorBody{Error: ErrorDetail{Type: typ, Message: msg}})
}
