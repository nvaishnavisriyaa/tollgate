// Package health runs active health checks against each backend.
package health

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/nvaishnavisriyaa/tollgate/internal/balancer"
)

type Checker struct {
	Backends           []*balancer.Backend
	Path               string
	Interval           time.Duration
	Timeout            time.Duration
	UnhealthyThreshold int // consecutive failures before marking down
	HealthyThreshold   int // consecutive successes before marking up
	Client             *http.Client
	Log                *slog.Logger
}

// Run starts one watcher goroutine per backend; they stop when ctx is cancelled.
func (c *Checker) Run(ctx context.Context) {
	for _, b := range c.Backends {
		go c.watch(ctx, b)
	}
}

func (c *Checker) watch(ctx context.Context, b *balancer.Backend) {
	var fails, oks int
	last := b.Healthy()
	t := time.NewTicker(c.Interval)
	defer t.Stop()
	for {
		// The proxy can mark a backend down on its own (passive check).
		// If the state changed under us, restart the streak counters.
		if cur := b.Healthy(); cur != last {
			fails, oks, last = 0, 0, cur
		}
		if c.probe(ctx, b) {
			oks, fails = oks+1, 0
			if !b.Healthy() && oks >= c.HealthyThreshold && b.SetHealthy(true) {
				c.Log.Info("backend up", "backend", b.Name)
			}
		} else {
			fails, oks = fails+1, 0
			if b.Healthy() && fails >= c.UnhealthyThreshold && b.SetHealthy(false) {
				c.Log.Warn("backend down", "backend", b.Name, "reason", "health check failed")
			}
		}
		last = b.Healthy()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (c *Checker) probe(ctx context.Context, b *balancer.Backend) bool {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	u := *b.URL
	u.Path = strings.TrimRight(u.Path, "/") + c.Path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return false
	}
	if b.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+b.APIKey)
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return false
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // drain so the connection is reused
	resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}
