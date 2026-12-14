// Package balancer holds the upstream backends and the strategies that pick one per request.
package balancer

import (
	"fmt"
	"net/url"
	"sync/atomic"
)

// Backend is one upstream LLM endpoint (a provider or a mock).
type Backend struct {
	Name   string
	URL    *url.URL
	APIKey string // injected as the upstream Authorization header; never sent to clients

	healthy atomic.Bool
	active  atomic.Int64 // in-flight requests, used by least-connections
}

func NewBackend(name string, u *url.URL, apiKey string) *Backend {
	b := &Backend{Name: name, URL: u, APIKey: apiKey}
	b.healthy.Store(true) // optimistic start; the health checker corrects this within one interval
	return b
}

func (b *Backend) Healthy() bool { return b.healthy.Load() }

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

func (p *Pool) Pick(skip func(*Backend) bool) *Backend { return p.Strategy.Pick(p.Backends, skip) }

func (p *Pool) AnyHealthy() bool {
	for _, b := range p.Backends {
		if b.Healthy() {
			return true
		}
	}
	return false
}
