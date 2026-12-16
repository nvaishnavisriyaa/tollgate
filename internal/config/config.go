// Package config loads the gateway's JSON config file.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"
)

type Upstream struct {
	Name      string   `json:"name"`
	URL       string   `json:"url"`
	APIKeyEnv string   `json:"api_key_env,omitempty"` // env var holding the provider key
	Models    []string `json:"models,omitempty"`      // model IDs served ("nvidia/*" for a prefix); empty = any
	Fallback  bool     `json:"fallback,omitempty"`    // only used when no primary upstream can take a request
}

type HealthCheck struct {
	Path               string `json:"path"`
	IntervalMs         int    `json:"interval_ms"`
	TimeoutMs          int    `json:"timeout_ms"`
	UnhealthyThreshold int    `json:"unhealthy_threshold"`
	HealthyThreshold   int    `json:"healthy_threshold"`
}

type Client struct {
	Name   string  `json:"name"`
	Key    string  `json:"key,omitempty"`
	KeyEnv string  `json:"key_env,omitempty"` // prefer this outside local demos
	RPS    float64 `json:"rps,omitempty"`     // overrides the default rate limit
	Burst  int     `json:"burst,omitempty"`
	// Models limits which models the client may call ("nvidia/*" for a prefix); empty = any.
	Models []string `json:"models,omitempty"`
	// DailyTokenBudget caps tokens per UTC day (per gateway replica); 0 = unlimited.
	DailyTokenBudget int64 `json:"daily_token_budget,omitempty"`
}

type Config struct {
	Listen       string      `json:"listen"`
	Strategy     string      `json:"strategy"`
	MaxBodyBytes int64       `json:"max_body_bytes"`
	AccessLog    bool        `json:"access_log"`
	Upstreams    []Upstream  `json:"upstreams"`
	HealthCheck  HealthCheck `json:"health_check"`
	RateLimit    struct {
		RPS   float64 `json:"rps"`
		Burst int     `json:"burst"`
	} `json:"rate_limit"`
	Clients []Client `json:"clients"`
	Guard   struct {
		BlockInjection bool `json:"block_injection"`
		RedactPII      bool `json:"redact_pii"`
	} `json:"guard"`
}

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c, err := Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Parse decodes, defaults and validates a config document.
func Parse(raw []byte) (*Config, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields() // a typo in the config should fail loudly
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if dec.More() {
		return nil, fmt.Errorf("parse: unexpected data after the config object")
	}
	c.defaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) defaults() {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.MaxBodyBytes == 0 {
		c.MaxBodyBytes = 1 << 20
	}
	h := &c.HealthCheck
	if h.Path == "" {
		h.Path = "/v1/models"
	}
	if h.IntervalMs == 0 {
		h.IntervalMs = 2000
	}
	if h.TimeoutMs == 0 {
		h.TimeoutMs = 1000
	}
	if h.UnhealthyThreshold == 0 {
		h.UnhealthyThreshold = 2
	}
	if h.HealthyThreshold == 0 {
		h.HealthyThreshold = 2
	}
	for i := range c.Clients {
		cl := &c.Clients[i]
		if cl.KeyEnv != "" {
			cl.Key = os.Getenv(cl.KeyEnv)
		}
		if cl.RPS == 0 {
			cl.RPS = c.RateLimit.RPS
		}
		if cl.Burst == 0 {
			cl.Burst = c.RateLimit.Burst
		}
	}
}

func (c *Config) validate() error {
	if len(c.Upstreams) == 0 {
		return fmt.Errorf("at least one upstream is required")
	}
	names := map[string]bool{}
	for i, u := range c.Upstreams {
		if u.Name == "" {
			return fmt.Errorf("upstream #%d has no name", i+1)
		}
		if names[u.Name] {
			return fmt.Errorf("duplicate upstream name %q", u.Name)
		}
		names[u.Name] = true
		if err := checkPatterns(u.Models); err != nil {
			return fmt.Errorf("upstream %q: %w", u.Name, err)
		}
		p, err := url.Parse(u.URL)
		if err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
			return fmt.Errorf("upstream %q: url %q must be an absolute http(s) URL", u.Name, u.URL)
		}
	}
	switch c.Strategy {
	case "", "round_robin", "least_conn":
	default:
		return fmt.Errorf("unknown strategy %q (use round_robin or least_conn)", c.Strategy)
	}
	if c.MaxBodyBytes < 0 {
		return fmt.Errorf("max_body_bytes must be positive")
	}
	h := c.HealthCheck
	if !strings.HasPrefix(h.Path, "/") {
		return fmt.Errorf("health_check.path must start with /")
	}
	if h.IntervalMs < 0 || h.TimeoutMs < 0 || h.UnhealthyThreshold < 0 || h.HealthyThreshold < 0 {
		return fmt.Errorf("health_check values must be positive")
	}
	if h.IntervalMs < 100 {
		return fmt.Errorf("health_check.interval_ms must be at least 100 (probing faster would hammer the providers)")
	}
	if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		return fmt.Errorf("listen %q: %v (use a form like :8080)", c.Listen, err)
	}
	if c.RateLimit.RPS < 0 || c.RateLimit.Burst < 0 {
		return fmt.Errorf("rate_limit values must not be negative")
	}
	seen, clientNames := map[string]bool{}, map[string]bool{}
	for _, cl := range c.Clients {
		if cl.Name == "" {
			return fmt.Errorf("every client needs a name")
		}
		if clientNames[cl.Name] {
			return fmt.Errorf("duplicate client name %q (names label metrics and logs)", cl.Name)
		}
		clientNames[cl.Name] = true
		if cl.Key == "" {
			return fmt.Errorf("client %q has no key (set key or key_env)", cl.Name)
		}
		if strings.ContainsFunc(cl.Key, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
			return fmt.Errorf("client %q: key contains spaces or control characters, so no request could ever match it", cl.Name)
		}
		if seen[cl.Key] {
			return fmt.Errorf("duplicate key for client %q", cl.Name)
		}
		seen[cl.Key] = true
		if cl.RPS < 0 || cl.Burst < 0 || cl.DailyTokenBudget < 0 {
			return fmt.Errorf("client %q: rps, burst and daily_token_budget must not be negative", cl.Name)
		}
		if err := checkPatterns(cl.Models); err != nil {
			return fmt.Errorf("client %q: %w", cl.Name, err)
		}
	}
	if len(c.Clients) == 0 {
		return fmt.Errorf("at least one client is required (nobody could call the gateway)")
	}
	return nil
}

// checkPatterns rejects model patterns with a "*" anywhere but the end,
// which would silently never match.
func checkPatterns(ps []string) error {
	for _, p := range ps {
		if p == "" || strings.Contains(strings.TrimSuffix(p, "*"), "*") {
			return fmt.Errorf("bad model pattern %q (use an exact ID, a prefix ending in *, or *)", p)
		}
	}
	return nil
}

func (h HealthCheck) Interval() time.Duration { return time.Duration(h.IntervalMs) * time.Millisecond }
func (h HealthCheck) Timeout() time.Duration  { return time.Duration(h.TimeoutMs) * time.Millisecond }
