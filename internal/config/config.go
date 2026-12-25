// Package config reads gateway.yaml and refuses it when something is missing.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/kasidit-wansudon/llm-gateway/internal/usd"
)

type Config struct {
	Server struct {
		Host       string `yaml:"host"`
		Port       int    `yaml:"port"`
		AdminToken string `yaml:"admin_token"`
	} `yaml:"server"`
	Database struct {
		Path string `yaml:"path"`
	} `yaml:"database"`
	Providers map[string]Provider `yaml:"providers"`
	Routing   []Route             `yaml:"routing"`
	Cache     struct {
		Enabled bool `yaml:"enabled"`
		TTL     int  `yaml:"ttl"` // seconds
		Entries int  `yaml:"entries"`
	} `yaml:"cache"`
}

type Provider struct {
	Type              string        `yaml:"type"` // openai, anthropic or fake
	APIKey            string        `yaml:"api_key"`
	BaseURL           string        `yaml:"base_url"`
	MaxTokensParam    string        `yaml:"max_tokens_param"`
	Timeout           time.Duration `yaml:"timeout"`             // whole answer, not streamed
	StreamIdleTimeout time.Duration `yaml:"stream_idle_timeout"` // silence within a stream
}

type Route struct {
	Model            string     `yaml:"model"`    // the name clients use
	Provider         string     `yaml:"provider"` // key of providers
	UpstreamModel    string     `yaml:"upstream_model"`
	DefaultMaxTokens int        `yaml:"default_max_tokens"`
	Price            *usd.Price `yaml:"price"` // USD per million tokens; nil: unknown
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := Parse(data, os.LookupEnv)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Parse also fills in defaults. env looks up the ${NAME} placeholders.
func Parse(data []byte, env func(string) (string, bool)) (*Config, error) {
	var c Config
	c.Server.Host, c.Server.Port = "127.0.0.1", 4141
	c.Database.Path = "gateway.db"
	c.Cache.TTL, c.Cache.Entries = 3600, 1000

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true) // a misspelt "price" must not become "no price"
	if err := dec.Decode(&c); err != nil {
		return nil, err
	}

	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	expand := func(field, s string) string {
		s, missing := expandEnv(s, env)
		for _, name := range missing {
			fail("%s: environment variable %s is not set", field, name)
		}
		return s
	}

	c.Server.AdminToken = expand("server.admin_token", c.Server.AdminToken)
	if len(c.Server.AdminToken) < 16 {
		fail("server.admin_token must have at least 16 characters")
	}
	if c.Cache.Enabled && (c.Cache.TTL <= 0 || c.Cache.Entries <= 0) {
		fail("cache.ttl and cache.entries must be positive")
	}
	for name, p := range c.Providers {
		at := "providers." + name
		p.APIKey, p.BaseURL = expand(at+".api_key", p.APIKey), expand(at+".base_url", p.BaseURL)
		if p.Timeout <= 0 {
			p.Timeout = 10 * time.Minute
		}
		if p.StreamIdleTimeout <= 0 {
			p.StreamIdleTimeout = 5 * time.Minute
		}
		switch p.Type {
		case "openai":
			if p.BaseURL == "" {
				p.BaseURL = "https://api.openai.com/v1"
			}
			switch p.MaxTokensParam {
			case "":
				p.MaxTokensParam = "max_completion_tokens"
			case "max_tokens", "max_completion_tokens":
			default:
				fail("%s.max_tokens_param: %q is neither max_tokens nor max_completion_tokens", at, p.MaxTokensParam)
			}
		case "anthropic":
			if p.BaseURL == "" {
				p.BaseURL = "https://api.anthropic.com"
			}
		case "fake":
		default:
			fail("%s.type: %q is not openai, anthropic or fake", at, p.Type)
		}
		c.Providers[name] = p
	}
	if len(c.Routing) == 0 {
		fail("routing is empty")
	}
	seen := map[string]bool{}
	for i := range c.Routing {
		r := &c.Routing[i]
		at := fmt.Sprintf("routing[%d]", i)
		if r.Model == "" || seen[r.Model] {
			fail("%s: model %q is empty or listed twice", at, r.Model)
		}
		seen[r.Model] = true
		if _, ok := c.Providers[r.Provider]; !ok {
			fail("%s: provider %q is not defined", at, r.Provider)
		}
		if r.UpstreamModel == "" {
			r.UpstreamModel = r.Model
		}
		if r.DefaultMaxTokens < 0 {
			fail("%s: default_max_tokens is negative", at)
		} else if r.DefaultMaxTokens == 0 {
			r.DefaultMaxTokens = 4096
		}
	}
	return &c, errors.Join(errs...)
}

var placeholder = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

func expandEnv(s string, env func(string) (string, bool)) (out string, missing []string) {
	out = placeholder.ReplaceAllStringFunc(s, func(m string) string {
		name := m[2 : len(m)-1]
		v, ok := env(name)
		if !ok || v == "" {
			missing = append(missing, name)
		}
		return v
	})
	return out, missing
}
