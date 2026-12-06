package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Error is an upstream failure, classified so the router knows whether trying
// again (on the same or another target) can help.
type Error struct {
	Provider   string
	Status     int // upstream HTTP status; 0 for transport errors
	Message    string
	Type       string // OpenAI error type, set only when the adapter rejected the request itself
	RetryAfter time.Duration
	Retryable  bool
}

func (e *Error) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("%s: upstream status %d: %s", e.Provider, e.Status, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Provider, e.Message)
}

// RetryableStatus reports whether an upstream status is worth retrying.
// 4xx client errors are not: the same request will fail the same way anywhere.
// 429 and 529 (Anthropic "overloaded") are retryable on another target.
func RetryableStatus(code int) bool {
	switch code {
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout, 529:
		return true
	}
	return false
}

// FromResponse builds an Error from a non-2xx upstream response.
func FromResponse(provider string, resp *http.Response) *Error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	e := &Error{
		Provider:  provider,
		Status:    resp.StatusCode,
		Message:   errorMessage(body),
		Retryable: RetryableStatus(resp.StatusCode),
	}
	if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
		e.RetryAfter = time.Duration(secs) * time.Second
	}
	return e
}

// FromTransport wraps a network-level failure. These are always worth another
// try; the caller checks its own context first to tell a client disconnect apart.
func FromTransport(provider string, err error) *Error {
	return &Error{Provider: provider, Message: err.Error(), Retryable: true}
}

func IsRetryable(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Retryable
}

// errorMessage pulls error.message out of an OpenAI- or Anthropic-style error body.
func errorMessage(body []byte) string {
	var b struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &b) == nil && b.Error.Message != "" {
		return b.Error.Message
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
