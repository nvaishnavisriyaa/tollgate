package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/nvaishnavisriyaa/tollgate/internal/balancer"
)

// fixedUpstream answers every request with the given status and body.
func fixedUpstream(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "7")
		}
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(s.Close)
	return s
}

func backendFor(name string, s *httptest.Server, models ...string) *balancer.Backend {
	u, _ := url.Parse(s.URL)
	b := balancer.NewBackend(name, u, "")
	b.Models = models
	return b
}

func gatewayWith(bs []*balancer.Backend, c ClientSpec) *Gateway {
	c.Key = "k"
	if c.Name == "" {
		c.Name = "alice"
	}
	return New(Options{
		Pool:    &balancer.Pool{Backends: bs, Strategy: &balancer.RoundRobin{}},
		Clients: []ClientSpec{c},
	})
}

func chat(model string) string {
	return `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`
}

func TestModelAllowlist(t *testing.T) {
	s := fixedUpstream(t, 200, `{}`)
	gw := gatewayWith([]*balancer.Backend{backendFor("a", s)}, ClientSpec{Models: []string{"nvidia/*"}})
	if rr := do(gw, "k", chat("nvidia/nemotron-3.5-bolt-e4b")); rr.Code != 200 {
		t.Fatalf("allowed model: got %d", rr.Code)
	}
	rr := do(gw, "k", chat("gpt-4o"))
	if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "model_not_allowed") {
		t.Fatalf("disallowed model: got %d %s", rr.Code, rr.Body)
	}
}

func TestModelRoutingToTheRightProvider(t *testing.T) {
	nv, oa := fixedUpstream(t, 200, `{}`), fixedUpstream(t, 200, `{}`)
	gw := gatewayWith([]*balancer.Backend{backendFor("nvidia", nv, "nvidia/*"), backendFor("openai", oa, "gpt-*")}, ClientSpec{})
	for i := 0; i < 4; i++ { // round robin would alternate; model routing must not
		if got := do(gw, "k", chat("nvidia/x")).Header().Get("X-Tollgate-Backend"); got != "nvidia" {
			t.Fatalf("nvidia model went to %q", got)
		}
		if got := do(gw, "k", chat("gpt-4o")).Header().Get("X-Tollgate-Backend"); got != "openai" {
			t.Fatalf("openai model went to %q", got)
		}
	}
	rr := do(gw, "k", chat("claude-x"))
	if rr.Code != http.StatusNotFound || !strings.Contains(rr.Body.String(), "model_not_found") {
		t.Fatalf("unknown model: got %d %s", rr.Code, rr.Body)
	}
}

func TestNoHealthyBackendForModel(t *testing.T) {
	nv, oa := fixedUpstream(t, 200, `{}`), fixedUpstream(t, 200, `{}`)
	bs := []*balancer.Backend{backendFor("nvidia", nv, "nvidia/*"), backendFor("openai", oa, "gpt-*")}
	gw := gatewayWith(bs, ClientSpec{})
	bs[0].SetHealthy(false)
	if rr := do(gw, "k", chat("nvidia/x")); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("model's only backend is down: got %d, want 503 (not a reply from another provider)", rr.Code)
	}
}

func TestFallbackUsedOnlyWhenPrimaryFails(t *testing.T) {
	primary, backup := fixedUpstream(t, 200, `{}`), fixedUpstream(t, 200, `{}`)
	fb := backendFor("backup", backup)
	fb.Fallback = true
	gw := gatewayWith([]*balancer.Backend{backendFor("primary", primary), fb}, ClientSpec{})
	for i := 0; i < 4; i++ {
		if got := do(gw, "k", chat("m")).Header().Get("X-Tollgate-Backend"); got != "primary" {
			t.Fatalf("request %d went to %q while the primary is up", i, got)
		}
	}
	primary.Close()
	if rr := do(gw, "k", chat("m")); rr.Code != 200 || rr.Header().Get("X-Tollgate-Backend") != "backup" {
		t.Fatalf("primary down: got %d from %q, want 200 from backup", rr.Code, rr.Header().Get("X-Tollgate-Backend"))
	}
}

func TestFailoverOnProviderRateLimit(t *testing.T) {
	busy, ok := fixedUpstream(t, 429, `{"error":"slow down"}`), fixedUpstream(t, 200, `{"ok":true}`)
	bs := []*balancer.Backend{backendFor("busy", busy), backendFor("ok", ok)}
	gw := gatewayWith(bs, ClientSpec{})
	for i := 0; i < 4; i++ {
		rr := do(gw, "k", chat("m"))
		if rr.Code != 200 || rr.Header().Get("X-Tollgate-Backend") != "ok" {
			t.Fatalf("request %d: got %d from %q, want 200 from ok", i, rr.Code, rr.Header().Get("X-Tollgate-Backend"))
		}
	}
	if !bs[0].Healthy() {
		t.Fatal("a rate-limited backend is busy, not down: it must stay in rotation")
	}
	m := scrape(t, gw)
	// With two backends the in-request retry also advances round robin, so every
	// request starts at "busy": one failover per request.
	if !strings.Contains(m, `tollgate_failovers_total{from_backend="busy"} 4`) {
		t.Fatalf("failovers not counted:\n%s", m)
	}
	if strings.Contains(m, "tollgate_upstream_errors_total{") {
		t.Fatalf("a 429 is not a connection error:\n%s", m)
	}
}

// With nowhere else to go, the provider's own 429 (and Retry-After) reaches the client.
func TestProviderRateLimitPassedThroughWhenAlone(t *testing.T) {
	gw := gatewayWith([]*balancer.Backend{backendFor("busy", fixedUpstream(t, 429, `{"error":"slow down"}`))}, ClientSpec{})
	rr := do(gw, "k", chat("m"))
	if rr.Code != 429 || rr.Header().Get("Retry-After") != "7" || !strings.Contains(rr.Body.String(), "slow down") {
		t.Fatalf("got %d Retry-After=%q %s", rr.Code, rr.Header().Get("Retry-After"), rr.Body)
	}
}

func TestDailyTokenBudget(t *testing.T) {
	s := fixedUpstream(t, 200, `{"usage":{"total_tokens":7}}`)
	gw := gatewayWith([]*balancer.Backend{backendFor("a", s)}, ClientSpec{DailyTokenBudget: 10})
	for i := 0; i < 2; i++ { // 7 tokens, then 14: the request that crosses the limit finishes
		if rr := do(gw, "k", chat("m")); rr.Code != 200 {
			t.Fatalf("request %d: got %d", i, rr.Code)
		}
	}
	rr := do(gw, "k", chat("m"))
	if rr.Code != 429 || !strings.Contains(rr.Body.String(), "token_budget_exceeded") || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("over budget: got %d %s", rr.Code, rr.Body)
	}
	m := scrape(t, gw)
	for _, want := range []string{
		`tollgate_client_tokens_today{client="alice"} 14`,
		`tollgate_ratelimited_total{client="alice",reason="token_budget"} 1`,
		`tollgate_requests_total{client="alice",backend="a",code="200"} 2`,
		`tollgate_requests_total{client="alice",backend="none",code="429"} 1`,
		`tollgate_tokens_total{client="alice",backend="a",model="m"} 14`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("missing %s in:\n%s", want, m)
		}
	}
}
