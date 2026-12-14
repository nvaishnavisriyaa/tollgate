// Package metrics is a tiny, dependency-free Prometheus text-format exporter.
// (The official client library would work too; writing it by hand keeps the
// gateway to the standard library and shows what /metrics actually contains.)
package metrics

import (
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
)

type collector interface{ write(w io.Writer) }

type Registry struct {
	mu   sync.Mutex
	cols []collector
}

func (r *Registry) add(c collector) {
	r.mu.Lock()
	r.cols = append(r.cols, c)
	r.mu.Unlock()
}

func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		r.mu.Lock()
		cols := append([]collector(nil), r.cols...)
		r.mu.Unlock()
		for _, c := range cols {
			c.write(w)
		}
	})
}

func escape(v string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v)
}

func labelString(names, values []string) string {
	if len(names) == 0 {
		return ""
	}
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = fmt.Sprintf(`%s="%s"`, n, escape(values[i]))
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// CounterVec is a counter partitioned by label values.
type CounterVec struct {
	name, help string
	labels     []string
	mu         sync.Mutex
	vals       map[string]float64
	keys       map[string][]string
}

func (r *Registry) NewCounterVec(name, help string, labels ...string) *CounterVec {
	c := &CounterVec{name: name, help: help, labels: labels, vals: map[string]float64{}, keys: map[string][]string{}}
	r.add(c)
	return c
}

func (c *CounterVec) Add(v float64, labelValues ...string) {
	k := strings.Join(labelValues, "\xff")
	c.mu.Lock()
	if _, ok := c.keys[k]; !ok {
		c.keys[k] = append([]string(nil), labelValues...)
	}
	c.vals[k] += v
	c.mu.Unlock()
}

func (c *CounterVec) Inc(labelValues ...string) { c.Add(1, labelValues...) }

func (c *CounterVec) write(w io.Writer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n", c.name, c.help, c.name)
	ks := make([]string, 0, len(c.vals))
	for k := range c.vals {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	for _, k := range ks {
		fmt.Fprintf(w, "%s%s %g\n", c.name, labelString(c.labels, c.keys[k]), c.vals[k])
	}
}

// Histogram tracks a distribution (request latency) in fixed buckets.
type Histogram struct {
	name, help string
	bounds     []float64
	mu         sync.Mutex
	counts     []uint64
	sum        float64
	count      uint64
}

func (r *Registry) NewHistogram(name, help string, bounds []float64) *Histogram {
	h := &Histogram{name: name, help: help, bounds: bounds, counts: make([]uint64, len(bounds))}
	r.add(h)
	return h
}

func (h *Histogram) Observe(v float64) {
	h.mu.Lock()
	for i, b := range h.bounds {
		if v <= b {
			h.counts[i]++
		}
	}
	h.sum += v
	h.count++
	h.mu.Unlock()
}

func (h *Histogram) write(w io.Writer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", h.name, h.help, h.name)
	for i, b := range h.bounds {
		fmt.Fprintf(w, "%s_bucket{le=\"%g\"} %d\n", h.name, b, h.counts[i])
	}
	fmt.Fprintf(w, "%s_bucket{le=\"+Inf\"} %d\n%s_sum %g\n%s_count %d\n", h.name, h.count, h.name, h.sum, h.name, h.count)
}

// GaugeFunc computes its samples at scrape time (e.g. backend health).
type Sample struct {
	LabelValues []string
	Value       float64
}

type GaugeFunc struct {
	name, help string
	labels     []string
	fn         func() []Sample
}

func (r *Registry) NewGaugeFunc(name, help string, labels []string, fn func() []Sample) {
	r.add(&GaugeFunc{name: name, help: help, labels: labels, fn: fn})
}

func (g *GaugeFunc) write(w io.Writer) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n", g.name, g.help, g.name)
	for _, s := range g.fn() {
		fmt.Fprintf(w, "%s%s %g\n", g.name, labelString(g.labels, s.LabelValues), s.Value)
	}
}
