// Package balancer holds the upstream backends and the strategies that pick one per request.
package balancer

import (
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
)

// Backend is one upstream LLM endpoint (a provider or a mock).
type Backend struct {
	Name   string
	URL    *url.URL
	APIKey string // injected as the upstream Authorization header; never sent to clients

	// Models lists the model IDs this backend serves; empty means any.
	// A pattern ending in "*" matches by prefix ("nvidia/*"), "*" matches all.
	Models []string
	// Fallback backends get traffic only when no primary backend can take it.
	Fallback bool

	healthy atomic.Bool
	active  atomic.Int64 // in-flight requests, used by least-connections
}

func NewBackend(name string, u *url.URL, apiKey string) *Backend {
	b := &Backend{Name: name, URL: u, APIKey: apiKey}
	b.healthy.Store(true) // optimistic start; the health checker corrects this within one interval
	return b
}

func (b *Backend) Healthy() bool { return b.healthy.Load() }

// Serves reports whether the backend serves model. A request with no model
// (such as GET /v1/models) can go to any backend.
func (b *Backend) Serves(model string) bool {
	return len(b.Models) == 0 || model == "" || MatchModel(b.Models, model)
}

// MatchModel reports whether model matches any of the patterns: an exact ID,
// a prefix ending in "*", or "*" for everything.
func MatchModel(patterns []string, model string) bool {
	for _, p := range patterns {
		if p == model || (strings.HasSuffix(p, "*") && strings.HasPrefix(model, p[:len(p)-1])) {
			return true
		}
	}
	return false
}

// SetHealthy updates the state and reports whether it changed.
func (b *Backend) SetHealthy(v bool) bool { return b.healthy.Swap(v) != v }

func (b *Backend) Active() int64 { return b.active.Load() }
func (b *Backend) Acquire()      { b.active.Add(1) }
func (b *Backend) Release()      { b.active.Add(-1) }

// Strategy picks a healthy backend. skip lets the caller exclude backends
// it has already tried for this request (used for failover).
type Strategy interface {
	Pick(backends []*Backend, skip func(*Backend) bool) *Backend
}

func eligible(b *Backend, skip func(*Backend) bool) bool {
	return b.Healthy() && (skip == nil || !skip(b))
}

// RoundRobin cycles through backends, skipping unhealthy ones.
type RoundRobin struct{ next atomic.Uint64 }

func (rr *RoundRobin) Pick(bs []*Backend, skip func(*Backend) bool) *Backend {
	n := uint64(len(bs))
	if n == 0 {
		return nil
	}
	start := rr.next.Add(1) - 1
	for i := uint64(0); i < n; i++ {
		if b := bs[(start+i)%n]; eligible(b, skip) {
			return b
		}
	}
	return nil
}

// LeastConn picks the backend with the fewest in-flight requests. The scan
// starts at a rotating offset so ties do not always go to the first backend.
type LeastConn struct{ next atomic.Uint64 }

func (lc *LeastConn) Pick(bs []*Backend, skip func(*Backend) bool) *Backend {
	n := uint64(len(bs))
	if n == 0 {
		return nil
	}
	start := lc.next.Add(1) - 1
	var best *Backend
	for i := uint64(0); i < n; i++ {
		b := bs[(start+i)%n]
		if eligible(b, skip) && (best == nil || b.Active() < best.Active()) {
			best = b
		}
	}
	return best
}

func NewStrategy(name string) (Strategy, error) {
	switch name {
	case "", "round_robin":
		return &RoundRobin{}, nil
	case "least_conn":
		return &LeastConn{}, nil
	default:
		return nil, fmt.Errorf("unknown strategy %q (use round_robin or least_conn)", name)
	}
}

// Pool is the set of backends plus the strategy used to choose among them.
type Pool struct {
	Backends []*Backend
	Strategy Strategy
}

// Pick chooses a backend, preferring primaries: fallback backends are used
// only when no primary backend is healthy and allowed by skip.
func (p *Pool) Pick(skip func(*Backend) bool) *Backend {
	skipped := func(b *Backend) bool { return skip != nil && skip(b) }
	if b := p.Strategy.Pick(p.Backends, func(b *Backend) bool { return b.Fallback || skipped(b) }); b != nil {
		return b
	}
	return p.Strategy.Pick(p.Backends, func(b *Backend) bool { return !b.Fallback || skipped(b) })
}

// Available reports whether any healthy backend is allowed by skip. Unlike
// Pick, it does not advance the strategy, so it is safe for lookahead.
func (p *Pool) Available(skip func(*Backend) bool) bool {
	for _, b := range p.Backends {
		if eligible(b, skip) {
			return true
		}
	}
	return false
}

// Serves reports whether any backend, healthy or not, serves model.
func (p *Pool) Serves(model string) bool {
	for _, b := range p.Backends {
		if b.Serves(model) {
			return true
		}
	}
	return false
}

func (p *Pool) AnyHealthy() bool {
	for _, b := range p.Backends {
		if b.Healthy() {
			return true
		}
	}
	return false
}
