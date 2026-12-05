// Package anthropic adapts the Anthropic Messages API to the OpenAI chat
// format the gateway speaks, in both directions, including streaming.
package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danleong1/llm-gateway/internal/openai"
	"github.com/danleong1/llm-gateway/internal/providers"
)

const apiVersion = "2023-06-01"

type Provider struct {
	name             string
	baseURL          string
	apiKey           string
	client           *http.Client
	defaultMaxTokens int // Anthropic requires max_tokens; OpenAI clients often omit it
}

func New(name, baseURL, apiKey string, client *http.Client, defaultMaxTokens int) *Provider {
	return &Provider{name: name, baseURL: strings.TrimSuffix(baseURL, "/"), apiKey: apiKey, client: client, defaultMaxTokens: defaultMaxTokens}
}

func (p *Provider) Name() string { return p.name }

// --- request translation ---

type message struct {
	Role    string         `json:"role"`
	Content []contentBlock `json:"content"`
}

// contentBlock is a text, tool_use or tool_result block, in requests and
// responses alike.
type contentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`          // tool_use
	Name      string          `json:"name,omitempty"`        // tool_use
	Input     json.RawMessage `json:"input,omitempty"`       // tool_use
	ToolUseID string          `json:"tool_use_id,omitempty"` // tool_result
	Content   string          `json:"content,omitempty"`     // tool_result
}

type tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type toolChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse bool   `json:"disable_parallel_tool_use,omitempty"`
}

type messagesRequest struct {
	Model         string      `json:"model"`
	MaxTokens     int         `json:"max_tokens"`
	System        string      `json:"system,omitempty"`
	Messages      []message   `json:"messages"`
	Tools         []tool      `json:"tools,omitempty"`
	ToolChoice    *toolChoice `json:"tool_choice,omitempty"`
	Temperature   *float64    `json:"temperature,omitempty"`
	TopP          *float64    `json:"top_p,omitempty"`
	StopSequences []string    `json:"stop_sequences,omitempty"`
	Stream        bool        `json:"stream,omitempty"`
}

func badRequest(format string, args ...any) *providers.Error {
	return &providers.Error{Status: http.StatusBadRequest, Type: "invalid_request_error", Message: fmt.Sprintf(format, args...)}
}

// translateRequest maps an OpenAI chat request to a Messages API request.
// System and developer messages move to the top-level system field, tool
// results become tool_result blocks in a user turn, and consecutive same-role
// messages are merged because Anthropic requires turns to alternate.
func translateRequest(r *openai.Request, model string, defaultMax int, stream bool) (*messagesRequest, error) {
	out := &messagesRequest{
		Model:         model,
		MaxTokens:     r.MaxOutputTokens(),
		Temperature:   r.Temperature,
		TopP:          r.TopP,
		StopSequences: r.StopSequences(),
		Stream:        stream,
	}
	if out.MaxTokens <= 0 {
		out.MaxTokens = defaultMax
	}
	var err error
	if out.Tools, out.ToolChoice, err = translateTools(r); err != nil {
		return nil, err
	}
	var system []string
	for _, m := range r.Messages {
		var blocks []contentBlock
		role := m.Role
		switch m.Role {
		case "system", "developer":
			system = append(system, m.Text())
			continue
		case "user":
			blocks = textBlocks(m.Text())
		case "assistant":
			blocks = textBlocks(m.Text())
			for _, call := range m.ToolCalls {
				block, err := toolUseBlock(call)
				if err != nil {
					return nil, err
				}
				blocks = append(blocks, block)
			}
		case "tool":
			role = "user"
			blocks = []contentBlock{{Type: "tool_result", ToolUseID: m.ToolCallID, Content: m.Text()}}
		default:
			return nil, badRequest("role %q is not supported by the anthropic adapter", m.Role)
		}
		out.Messages = appendTurn(out.Messages, role, blocks)
	}
	if len(out.Messages) == 0 {
		return nil, badRequest("at least one user message is required")
	}
	out.System = strings.Join(system, "\n\n")
	return out, nil
}

// appendTurn adds blocks as a new turn, or to the last turn when it has the
// same role. Adjacent text blocks are joined with a blank line, as before.
func appendTurn(turns []message, role string, blocks []contentBlock) []message {
	if len(blocks) == 0 {
		return turns
	}
	n := len(turns)
	if n == 0 || turns[n-1].Role != role {
		return append(turns, message{Role: role, Content: blocks})
	}
	last := &turns[n-1]
	if i := len(last.Content) - 1; last.Content[i].Type == "text" && blocks[0].Type == "text" {
		last.Content[i].Text += "\n\n" + blocks[0].Text
		blocks = blocks[1:]
	}
	last.Content = append(last.Content, blocks...)
	return turns
}

// textBlocks wraps text in a block, or returns none for empty text, which
// Anthropic rejects.
func textBlocks(text string) []contentBlock {
	if text == "" {
		return nil
	}
	return []contentBlock{{Type: "text", Text: text}}
}

func toolUseBlock(call openai.ToolCall) (contentBlock, error) {
	var input map[string]json.RawMessage
	if err := json.Unmarshal([]byte(call.Function.Arguments), &input); err != nil {
		return contentBlock{}, badRequest("tool call %q: arguments must be a JSON object: %v", call.ID, err)
	}
	return contentBlock{Type: "tool_use", ID: call.ID, Name: call.Function.Name, Input: json.RawMessage(call.Function.Arguments)}, nil
}

// translateTools maps tools and tool_choice. tool_choice "none" becomes
// {"type":"none"} rather than dropping tools, because a conversation that
// already holds tool_use blocks must still declare its tools.
func translateTools(r *openai.Request) ([]tool, *toolChoice, error) {
	choice, err := r.DecodeToolChoice()
	if err != nil {
		return nil, nil, badRequest("%v", err)
	}
	if len(r.Tools) == 0 {
		if choice.Mode != "" {
			return nil, nil, badRequest("tool_choice is only allowed when tools are specified")
		}
		return nil, nil, nil
	}
	tools := make([]tool, 0, len(r.Tools))
	for _, t := range r.Tools {
		if t.Type != "function" {
			return nil, nil, badRequest("tool type %q is not supported by the anthropic adapter", t.Type)
		}
		schema := t.Function.Parameters
		if len(schema) == 0 || string(schema) == "null" {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		tools = append(tools, tool{Name: t.Function.Name, Description: t.Function.Description, InputSchema: schema})
	}
	disableParallel := r.ParallelToolCalls != nil && !*r.ParallelToolCalls
	var tc *toolChoice
	switch choice.Mode {
	case "none":
		return tools, &toolChoice{Type: "none"}, nil
	case "":
		if disableParallel {
			tc = &toolChoice{Type: "auto"}
		}
	case "auto":
		tc = &toolChoice{Type: "auto"}
	case "required":
		tc = &toolChoice{Type: "any"}
	case "function":
		tc = &toolChoice{Type: "tool", Name: choice.FunctionName}
	}
	if tc != nil {
		tc.DisableParallelToolUse = disableParallel
	}
	return tools, tc, nil
}

// --- response translation ---

type messagesResponse struct {
	ID         string         `json:"id"`
	Model      string         `json:"model"`
	Content    []contentBlock `json:"content"`
	StopReason string         `json:"stop_reason"`
	Usage      usage          `json:"usage"`
}

type usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

func (u usage) openai() *openai.Usage {
	return &openai.Usage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens, TotalTokens: u.InputTokens + u.OutputTokens}
}

func finishReason(stop string) string {
	switch stop {
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	default: // end_turn, stop_sequence
		return "stop"
	}
}

func translateResponse(m *messagesResponse, created int64) (*openai.ChatCompletion, error) {
	var text strings.Builder
	msg := openai.AssistantMessage{Role: "assistant"}
	for _, c := range m.Content {
		switch c.Type {
		case "text":
			text.WriteString(c.Text)
		case "tool_use":
			var args bytes.Buffer
			if err := json.Compact(&args, c.Input); err != nil {
				return nil, fmt.Errorf("tool_use %q input: %w", c.ID, err)
			}
			msg.ToolCalls = append(msg.ToolCalls, openai.ToolCall{ID: c.ID, Type: "function", Function: openai.FunctionCall{Name: c.Name, Arguments: args.String()}})
		}
	}
	if text.Len() > 0 {
		content := text.String()
		msg.Content = &content
	}
	return &openai.ChatCompletion{
		ID:      m.ID,
		Object:  "chat.completion",
		Created: created,
		Model:   m.Model,
		Choices: []openai.CompletionChoice{{
			Message:      msg,
			FinishReason: finishReason(m.StopReason),
		}},
		Usage: m.Usage.openai(),
	}, nil
}

// --- transport ---

func (p *Provider) post(ctx context.Context, body any) (*http.Response, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/messages", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("x-api-key", p.apiKey)
	hreq.Header.Set("anthropic-version", apiVersion)
	resp, err := p.client.Do(hreq)
	if err != nil {
		return nil, providers.FromTransport(p.name, err)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, providers.FromResponse(p.name, resp)
	}
	return resp, nil
}

func (p *Provider) withName(err error) error {
	var pe *providers.Error
	if errors.As(err, &pe) && pe.Provider == "" {
		pe.Provider = p.name
	}
	return err
}

func (p *Provider) Chat(ctx context.Context, req *providers.Request) (*providers.Response, error) {
	mreq, err := translateRequest(req.Body, req.Model, p.defaultMaxTokens, false)
	if err != nil {
		return nil, p.withName(err)
	}
	resp, err := p.post(ctx, mreq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var mresp messagesResponse
	if err := json.NewDecoder(resp.Body).Decode(&mresp); err != nil {
		return nil, providers.FromTransport(p.name, err)
	}
	out, err := translateResponse(&mresp, time.Now().Unix())
	if err != nil {
		return nil, providers.FromTransport(p.name, err)
	}
	body, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return &providers.Response{Body: body, Usage: out.Usage}, nil
}

func (p *Provider) Stream(ctx context.Context, req *providers.Request) (providers.Stream, error) {
	mreq, err := translateRequest(req.Body, req.Model, p.defaultMaxTokens, true)
	if err != nil {
		return nil, p.withName(err)
	}
	resp, err := p.post(ctx, mreq)
	if err != nil {
		return nil, err
	}
	return &stream{name: p.name, body: resp.Body, sse: providers.NewSSEReader(resp.Body), created: time.Now().Unix()}, nil
}

// --- stream translation ---

// stream converts Anthropic's typed events (message_start, content_block_start,
// content_block_delta, message_delta, message_stop) into OpenAI
// chat.completion.chunk events.
type stream struct {
	name    string
	body    io.ReadCloser
	sse     *providers.SSEReader
	created int64
	id      string
	model   string
	usage   usage
	done    bool
	// toolBlocks holds each tool_use block seen so far; a block's position here
	// is its OpenAI tool_calls index.
	toolBlocks []toolBlock
}

type toolBlock struct {
	blockIndex    int // Anthropic content block index
	argumentsSent bool
}

// toolIndex returns the tool_calls index of an Anthropic block, or -1 when the
// block is not a tool_use block.
func (s *stream) toolIndex(blockIndex int) int {
	return slices.IndexFunc(s.toolBlocks, func(b toolBlock) bool { return b.blockIndex == blockIndex })
}

type streamEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage usage  `json:"usage"`
	} `json:"message"`
	ContentBlock contentBlock `json:"content_block"`
	Delta        struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *struct {
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func (s *stream) Next() (*providers.Chunk, error) {
	if s.done {
		return nil, io.EOF
	}
	for {
		_, data, err := s.sse.Next()
		if errors.Is(err, io.EOF) {
			return nil, &providers.Error{Provider: s.name, Message: "stream ended before message_stop", Retryable: true}
		}
		if err != nil {
			return nil, providers.FromTransport(s.name, err)
		}
		var ev streamEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			return nil, &providers.Error{Provider: s.name, Message: "invalid stream event: " + err.Error(), Retryable: true}
		}
		switch ev.Type {
		case "message_start":
			s.id, s.model, s.usage = ev.Message.ID, ev.Message.Model, ev.Message.Usage
			return s.chunk(openai.Delta{Role: "assistant"}, nil, ""), nil
		case "content_block_start":
			if ev.ContentBlock.Type == "tool_use" {
				s.toolBlocks = append(s.toolBlocks, toolBlock{blockIndex: ev.Index})
				call := openai.ToolCallDelta{Index: len(s.toolBlocks) - 1, ID: ev.ContentBlock.ID, Type: "function", Function: openai.FunctionCall{Name: ev.ContentBlock.Name}}
				return s.chunk(openai.Delta{ToolCalls: []openai.ToolCallDelta{call}}, nil, ""), nil
			}
		case "content_block_delta":
			if ev.Delta.Type == "text_delta" && ev.Delta.Text != "" {
				return s.chunk(openai.Delta{Content: ev.Delta.Text}, nil, ev.Delta.Text), nil
			}
			if ev.Delta.Type == "input_json_delta" && ev.Delta.PartialJSON != "" {
				toolIndex := s.toolIndex(ev.Index)
				if toolIndex < 0 {
					return nil, &providers.Error{Provider: s.name, Message: fmt.Sprintf("input_json_delta for block %d, which is not a tool_use block", ev.Index), Retryable: true}
				}
				s.toolBlocks[toolIndex].argumentsSent = true
				return s.toolArguments(toolIndex, ev.Delta.PartialJSON), nil
			}
		case "content_block_stop":
			// A tool without parameters streams no input JSON; OpenAI clients
			// parse the arguments, so they get "{}" as OpenAI itself sends.
			if toolIndex := s.toolIndex(ev.Index); toolIndex >= 0 && !s.toolBlocks[toolIndex].argumentsSent {
				return s.toolArguments(toolIndex, "{}"), nil
			}
		case "message_delta":
			if ev.Usage != nil {
				s.usage.OutputTokens = ev.Usage.OutputTokens
			}
			if ev.Delta.StopReason != "" {
				fr := finishReason(ev.Delta.StopReason)
				return s.chunk(openai.Delta{}, &fr, ""), nil
			}
		case "message_stop":
			s.done = true
			u := s.usage.openai()
			data, _ := json.Marshal(openai.ChatChunk{ID: s.id, Object: "chat.completion.chunk", Created: s.created, Model: s.model, Choices: []openai.ChunkChoice{}, Usage: u})
			return &providers.Chunk{Data: data, Usage: u, UsageOnly: true}, nil
		case "error":
			msg, typ := "unknown stream error", ""
			if ev.Error != nil {
				msg, typ = ev.Error.Message, ev.Error.Type
			}
			return nil, &providers.Error{Provider: s.name, Message: msg, Retryable: typ == "overloaded_error" || typ == "api_error"}
		}
		// ping, text block start and stop: nothing to emit
	}
}

func (s *stream) toolArguments(toolIndex int, arguments string) *providers.Chunk {
	call := openai.ToolCallDelta{Index: toolIndex, Function: openai.FunctionCall{Arguments: arguments}}
	return s.chunk(openai.Delta{ToolCalls: []openai.ToolCallDelta{call}}, nil, arguments)
}

func (s *stream) chunk(d openai.Delta, finish *string, text string) *providers.Chunk {
	data, _ := json.Marshal(openai.ChatChunk{
		ID: s.id, Object: "chat.completion.chunk", Created: s.created, Model: s.model,
		Choices: []openai.ChunkChoice{{Delta: d, FinishReason: finish}},
	})
	return &providers.Chunk{Data: data, Text: text}
}

func (s *stream) Close() error { return s.body.Close() }
