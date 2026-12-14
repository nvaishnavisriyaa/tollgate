// Package config loads the gateway's JSON config file.
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

type Upstream struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	APIKeyEnv string `json:"api_key_env,omitempty"` // env var holding the provider key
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
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields() // a typo in the config should fail loudly
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	c.defaults()
	return &c, c.validate()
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
	seen := map[string]bool{}
	for _, cl := range c.Clients {
		if cl.Key == "" {
			return fmt.Errorf("client %q has no key (set key or key_env)", cl.Name)
		}
		if seen[cl.Key] {
			return fmt.Errorf("duplicate key for client %q", cl.Name)
		}
		seen[cl.Key] = true
	}
	return nil
}

func (h HealthCheck) Interval() time.Duration { return time.Duration(h.IntervalMs) * time.Millisecond }
func (h HealthCheck) Timeout() time.Duration  { return time.Duration(h.TimeoutMs) * time.Millisecond }
