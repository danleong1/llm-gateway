package config

import (
	"slices"
	"strings"
	"testing"
)

func TestTargetsAreRouteTargetsPlusProviderModels(t *testing.T) {
	c, err := Parse([]byte(`
providers:
  a: {type: openai, base_url: "http://a", models: [direct, x]}
  b: {type: anthropic, base_url: "http://b"}
routes:
  m: {targets: [a/x, b/y]}
  n: {targets: [b/y]}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := c.Targets(), []string{"a/direct", "a/x", "b/y"}; !slices.Equal(got, want) {
		t.Errorf("Targets() = %v, want %v", got, want)
	}
}

func TestEmptyProviderModelIsRejected(t *testing.T) {
	_, err := Parse([]byte(`providers: {a: {type: openai, base_url: "http://a", models: [""]}}`))
	if err == nil || !strings.Contains(err.Error(), "empty model name") {
		t.Fatalf("err = %v, want an empty model name error", err)
	}
}
