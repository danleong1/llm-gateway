// Package providers defines the interface every upstream LLM adapter implements,
// plus the shared error classification and SSE parsing they use.
package providers

import (
	"context"

	"github.com/danleong1/llm-gateway/internal/openai"
)

// Request is a client request bound to one upstream model.
type Request struct {
	Model string // upstream model name, e.g. "llama3.2"
	Body  *openai.Request
}

// Response is a non-streaming result, already in OpenAI chat.completion shape.
type Response struct {
	Body  []byte
	Usage *openai.Usage
}

// Chunk is one streaming event, already in OpenAI chat.completion.chunk shape.
type Chunk struct {
	Data      []byte
	Text      string        // content and tool-call argument text in this chunk, for usage estimates
	Usage     *openai.Usage // set on the chunk that reports final usage
	UsageOnly bool          // the chunk has no choices, only usage
}

// Stream yields chunks until it returns io.EOF.
type Stream interface {
	Next() (*Chunk, error)
	Close() error
}

type Provider interface {
	Name() string
	Chat(ctx context.Context, req *Request) (*Response, error)
	Stream(ctx context.Context, req *Request) (Stream, error)
}
