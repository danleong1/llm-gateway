// Package config loads the gateway's YAML configuration.
package config

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen    string                    `yaml:"listen"`
	Providers map[string]ProviderConfig `yaml:"providers"`
	Routes    map[string]Route          `yaml:"routes"`
	Defaults  Defaults                  `yaml:"defaults"`
	Timeouts  Timeouts                  `yaml:"timeouts"`
	Teams     []Team                    `yaml:"teams"`
}

// Team owns API keys and, later, shares limits and a budget across them.
type Team struct {
	ID   string `yaml:"id"`
	Keys []Key  `yaml:"keys"`
}

// Key is a virtual API key. Only its SHA-256 hash is stored.
type Key struct {
	ID     string   `yaml:"id"`
	Hash   string   `yaml:"hash"`
	Models []string `yaml:"models"` // allowlist of model names; empty = all
}

type ProviderConfig struct {
	// Type is "openai" (any OpenAI-compatible API, including Ollama) or "anthropic".
	Type      string `yaml:"type"`
	BaseURL   string `yaml:"base_url"`
	APIKeyEnv string `yaml:"api_key_env"`
}

// APIKey reads the provider's key from the environment variable named in config.
func (p ProviderConfig) APIKey() string {
	if p.APIKeyEnv == "" {
		return ""
	}
	return os.Getenv(p.APIKeyEnv)
}

// Route maps a logical model name ("smart", "fast") to an ordered list of
// "provider/model" targets.
type Route struct {
	Targets []string `yaml:"targets"`
}

type Defaults struct {
	MaxTokens int `yaml:"max_tokens"` // used when the client sets no output cap
}

type Timeouts struct {
	Connect    time.Duration `yaml:"connect"`
	FirstToken time.Duration `yaml:"first_token"`
	Total      time.Duration `yaml:"total"`
}

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(raw)
}

func Parse(raw []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	c.applyDefaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.Defaults.MaxTokens == 0 {
		c.Defaults.MaxTokens = 1024
	}
	if c.Timeouts.Connect == 0 {
		c.Timeouts.Connect = 2 * time.Second
	}
	if c.Timeouts.FirstToken == 0 {
		c.Timeouts.FirstToken = 30 * time.Second
	}
	if c.Timeouts.Total == 0 {
		c.Timeouts.Total = 120 * time.Second
	}
}

func (c *Config) validate() error {
	for name, p := range c.Providers {
		if p.Type != "openai" && p.Type != "anthropic" {
			return fmt.Errorf("provider %q: unknown type %q", name, p.Type)
		}
		if p.BaseURL == "" {
			return fmt.Errorf("provider %q: base_url is required", name)
		}
	}
	seen := map[string]bool{}
	for _, t := range c.Teams {
		if t.ID == "" {
			return fmt.Errorf("team with empty id")
		}
		if seen[t.ID] {
			return fmt.Errorf("duplicate team %q", t.ID)
		}
		seen[t.ID] = true
	}
	for name, r := range c.Routes {
		if len(r.Targets) == 0 {
			return fmt.Errorf("route %q: no targets", name)
		}
		for _, t := range r.Targets {
			if err := c.checkTarget(t); err != nil {
				return fmt.Errorf("route %q: %w", name, err)
			}
		}
	}
	return nil
}

func (c *Config) checkTarget(t string) error {
	prov, model, ok := SplitTarget(t)
	if !ok || model == "" {
		return fmt.Errorf("target %q must be provider/model", t)
	}
	if _, ok := c.Providers[prov]; !ok {
		return fmt.Errorf("target %q: unknown provider %q", t, prov)
	}
	return nil
}

// SplitTarget splits "provider/model" at the first slash.
func SplitTarget(t string) (provider, model string, ok bool) {
	return strings.Cut(t, "/")
}
