// Package openaicompat is the adapter for any upstream that already speaks the
// OpenAI chat-completions API: OpenAI itself, Ollama, vLLM, the mock provider.
// Requests pass through almost untouched; only the model name is rewritten.
package openaicompat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/danleong1/llm-gateway/internal/openai"
	"github.com/danleong1/llm-gateway/internal/providers"
)

type Provider struct {
	name    string
	baseURL string // including /v1
	apiKey  string
	client  *http.Client
}

func New(name, baseURL, apiKey string, client *http.Client) *Provider {
	return &Provider{name: name, baseURL: baseURL, apiKey: apiKey, client: client}
}

func (p *Provider) Name() string { return p.name }

func (p *Provider) Chat(ctx context.Context, req *providers.Request) (*providers.Response, error) {
	body, err := buildBody(req, false)
	if err != nil {
		return nil, err
	}
	resp, err := p.post(ctx, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, providers.FromTransport(p.name, err)
	}
	var u struct {
		Usage *openai.Usage `json:"usage"`
	}
	_ = json.Unmarshal(data, &u)
	return &providers.Response{Body: data, Usage: u.Usage}, nil
}

func (p *Provider) Stream(ctx context.Context, req *providers.Request) (providers.Stream, error) {
	body, err := buildBody(req, true)
	if err != nil {
		return nil, err
	}
	resp, err := p.post(ctx, body)
	if err != nil {
		return nil, err
	}
	return &stream{name: p.name, body: resp.Body, sse: providers.NewSSEReader(resp.Body)}, nil
}

func (p *Provider) post(ctx context.Context, body []byte) (*http.Response, error) {
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		hreq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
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

// buildBody copies the client's raw body, swaps in the upstream model name and,
// when streaming, always asks for the final usage chunk so spend can be settled.
func buildBody(req *providers.Request, stream bool) ([]byte, error) {
	body := make(map[string]json.RawMessage, len(req.Body.Raw)+2)
	for k, v := range req.Body.Raw {
		body[k] = v
	}
	model, err := json.Marshal(req.Model)
	if err != nil {
		return nil, err
	}
	body["model"] = model
	if stream {
		body["stream"] = json.RawMessage(`true`)
		body["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	} else {
		delete(body, "stream")
		delete(body, "stream_options")
	}
	return json.Marshal(body)
}

type stream struct {
	name string
	body io.ReadCloser
	sse  *providers.SSEReader
}

func (s *stream) Next() (*providers.Chunk, error) {
	_, data, err := s.sse.Next()
	if errors.Is(err, io.EOF) {
		// OpenAI-compatible streams always end with [DONE]; ending without it
		// means the connection dropped mid-response.
		return nil, &providers.Error{Provider: s.name, Message: "stream ended without [DONE]", Retryable: true}
	}
	if err != nil {
		return nil, providers.FromTransport(s.name, err)
	}
	if bytes.Equal(data, []byte("[DONE]")) {
		return nil, io.EOF
	}
	var c struct {
		Choices []struct {
			Delta struct {
				Content   string                 `json:"content"`
				ToolCalls []openai.ToolCallDelta `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
		Usage *openai.Usage `json:"usage"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, &providers.Error{Provider: s.name, Message: "invalid stream chunk: " + err.Error(), Retryable: true}
	}
	if c.Error != nil {
		return nil, &providers.Error{Provider: s.name, Message: c.Error.Message, Retryable: true}
	}
	chunk := &providers.Chunk{Data: data, Usage: c.Usage, UsageOnly: len(c.Choices) == 0 && c.Usage != nil}
	for _, ch := range c.Choices {
		chunk.Text += ch.Delta.Content
		for _, call := range ch.Delta.ToolCalls {
			chunk.Text += call.Function.Arguments
		}
	}
	return chunk, nil
}

func (s *stream) Close() error { return s.body.Close() }
