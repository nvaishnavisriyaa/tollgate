package balancer

import (
	"net/url"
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
