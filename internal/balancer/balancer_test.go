package balancer

import (
	"net/url"
	"strings"
	"testing"
)

func backends(names ...string) []*Backend {
	var out []*Backend
	for _, n := range names {
		u, _ := url.Parse("http://" + n)
		out = append(out, NewBackend(n, u, ""))
	}
	return out
}

func TestRoundRobinDistributesEvenly(t *testing.T) {
	bs := backends("a", "b", "c")
	rr := &RoundRobin{}
	counts := map[string]int{}
	for i := 0; i < 300; i++ {
		counts[rr.Pick(bs, nil).Name]++
	}
	for _, b := range bs {
		if counts[b.Name] != 100 {
			t.Fatalf("expected 100 picks for %s, got %d", b.Name, counts[b.Name])
		}
	}
}

func TestRoundRobinSkipsUnhealthy(t *testing.T) {
	bs := backends("a", "b")
	bs[0].SetHealthy(false)
	rr := &RoundRobin{}
	for i := 0; i < 10; i++ {
		if got := rr.Pick(bs, nil).Name; got != "b" {
			t.Fatalf("picked unhealthy backend %s", got)
		}
	}
	bs[1].SetHealthy(false)
	if rr.Pick(bs, nil) != nil {
		t.Fatal("expected nil when no backend is healthy")
	}
}

func TestLeastConnPicksFewestInFlight(t *testing.T) {
	bs := backends("a", "b", "c")
	bs[0].Acquire()
	bs[0].Acquire()
	bs[2].Acquire()
	lc := &LeastConn{}
	for i := 0; i < 5; i++ {
		if got := lc.Pick(bs, nil).Name; got != "b" {
			t.Fatalf("expected b (0 in flight), got %s", got)
		}
	}
}

func TestSkipExcludesTriedBackends(t *testing.T) {
	bs := backends("a", "b")
	lc := &LeastConn{}
	got := lc.Pick(bs, func(b *Backend) bool { return b.Name == "a" })
	if got.Name != "b" {
		t.Fatalf("expected b, got %s", got.Name)
	}
}

func TestFallbackOnlyWhenNoPrimary(t *testing.T) {
	bs := backends("primary", "backup")
	bs[1].Fallback = true
	p := &Pool{Backends: bs, Strategy: &RoundRobin{}}
	for i := 0; i < 6; i++ {
		if got := p.Pick(nil).Name; got != "primary" {
			t.Fatalf("pick %d went to %s while the primary is healthy", i, got)
		}
	}
	bs[0].SetHealthy(false)
	if got := p.Pick(nil); got == nil || got.Name != "backup" {
		t.Fatalf("expected the fallback when the primary is down, got %v", got)
	}
	bs[0].SetHealthy(true)
	if got := p.Pick(func(b *Backend) bool { return b.Name == "primary" }); got == nil || got.Name != "backup" {
		t.Fatalf("expected the fallback when the primary is skipped, got %v", got)
	}
}

func TestModelRouting(t *testing.T) {
	bs := backends("nv", "oa", "any")
	bs[0].Models = []string{"nvidia/*", "meta/llama-3.1-8b-instruct"}
	bs[1].Models = []string{"gpt-4o"}
	cases := map[string][]string{
		"nvidia/nemotron-3.5-bolt-e4b": {"nv", "any"},
		"meta/llama-3.1-8b-instruct":   {"nv", "any"},
		"meta/llama-3.1-70b-instruct":  {"any"},
		"gpt-4o":                       {"oa", "any"},
		"gpt-4o-mini":                  {"any"}, // exact IDs do not match by prefix
		"":                             {"nv", "oa", "any"},
	}
	for model, want := range cases {
		var got []string
		for _, b := range bs {
			if b.Serves(model) {
				got = append(got, b.Name)
			}
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%q served by %v, want %v", model, got, want)
		}
	}
	p := &Pool{Backends: bs[:2], Strategy: &RoundRobin{}}
	if p.Serves("claude") || !p.Serves("gpt-4o") {
		t.Fatal("Pool.Serves is wrong")
	}
	if !MatchModel([]string{"*"}, "anything") {
		t.Fatal(`"*" should match every model`)
	}
}

func TestAvailableDoesNotAdvance(t *testing.T) {
	bs := backends("a", "b")
	p := &Pool{Backends: bs, Strategy: &RoundRobin{}}
	first := p.Pick(nil).Name
	p.Available(nil)
	p.Available(nil)
	if second := p.Pick(nil).Name; second == first {
		t.Fatal("Available must not move the round-robin position")
	}
	bs[0].SetHealthy(false)
	if p.Available(func(b *Backend) bool { return b.Name == "b" }) {
		t.Fatal("no healthy, unskipped backend is left")
	}
}
