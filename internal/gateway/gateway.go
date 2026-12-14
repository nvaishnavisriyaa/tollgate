// Package gateway is the HTTP handler that ties everything together:
// auth -> rate limit -> guardrails -> load balancing -> proxy (with failover).
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httputil"
	"strconv"
	"strings"
	"time"

	"github.com/nvaishnavisriyaa/tollgate/internal/balancer"
	"github.com/nvaishnavisriyaa/tollgate/internal/guard"
	"github.com/nvaishnavisriyaa/tollgate/internal/metrics"
	"github.com/nvaishnavisriyaa/tollgate/internal/ratelimit"
)

type ClientSpec struct {
	Name  string
	Key   string
	RPS   float64
	Burst int
}

type Options struct {
	Pool         *balancer.Pool
	Clients      []ClientSpec
	Guard        *guard.Guard
	MaxBodyBytes int64
	Transport    http.RoundTripper
	Logger       *slog.Logger
	AccessLog    bool
}

type client struct {
	name   string
	bucket *ratelimit.Bucket
}

type Gateway struct {
	pool      *balancer.Pool
	proxies   map[*balancer.Backend]*httputil.ReverseProxy
	clients   map[string]*client // keyed by API key
	guard     *guard.Guard
	maxBody   int64
	log       *slog.Logger
	accessLog bool

	reg         *metrics.Registry
	requests    *metrics.CounterVec
	latency     *metrics.Histogram
	upstreamErr *metrics.CounterVec
	failovers   *metrics.CounterVec
	limited     *metrics.CounterVec
	blocked     *metrics.CounterVec
	redactions  *metrics.CounterVec
	tokens      *metrics.CounterVec
}

// attempt carries per-try state from the ReverseProxy callbacks back to ServeHTTP.
type attempt struct {
	client string
	err    error
}

type attemptKey struct{}

func New(o Options) *Gateway {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Transport == nil {
		o.Transport = http.DefaultTransport
	}
	if o.Guard == nil {
		o.Guard = &guard.Guard{}
	}
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = 1 << 20
	}
	g := &Gateway{
		pool:      o.Pool,
		proxies:   map[*balancer.Backend]*httputil.ReverseProxy{},
		clients:   map[string]*client{},
		guard:     o.Guard,
		maxBody:   o.MaxBodyBytes,
		log:       o.Logger,
		accessLog: o.AccessLog,
		reg:       &metrics.Registry{},
	}
	now := time.Now()
	for _, c := range o.Clients {
		g.clients[c.Key] = &client{name: c.Name, bucket: ratelimit.NewBucket(c.RPS, c.Burst, now)}
	}

	g.requests = g.reg.NewCounterVec("tollgate_requests_total", "Requests handled, by backend and status code.", "backend", "code")
	g.latency = g.reg.NewHistogram("tollgate_request_duration_seconds", "End-to-end request latency through the gateway.",
		[]float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30})
	g.upstreamErr = g.reg.NewCounterVec("tollgate_upstream_errors_total", "Connection-level errors talking to a backend.", "backend")
	g.failovers = g.reg.NewCounterVec("tollgate_failovers_total", "Requests retried on another backend after an upstream error.", "from_backend")
	g.limited = g.reg.NewCounterVec("tollgate_ratelimited_total", "Requests rejected with 429.", "client")
	g.blocked = g.reg.NewCounterVec("tollgate_guard_blocked_total", "Requests blocked by guardrails.", "reason")
	g.redactions = g.reg.NewCounterVec("tollgate_pii_redactions_total", "PII values redacted before reaching a backend.", "type")
	g.tokens = g.reg.NewCounterVec("tollgate_tokens_total", "LLM tokens reported by backends (non-streaming responses).", "client", "backend")
	g.reg.NewGaugeFunc("tollgate_backend_healthy", "1 if the backend is healthy.", []string{"backend"}, func() []metrics.Sample {
		var s []metrics.Sample
		for _, b := range g.pool.Backends {
			v := 0.0
			if b.Healthy() {
				v = 1
			}
			s = append(s, metrics.Sample{LabelValues: []string{b.Name}, Value: v})
		}
		return s
	})
	g.reg.NewGaugeFunc("tollgate_backend_active_requests", "In-flight requests per backend.", []string{"backend"}, func() []metrics.Sample {
		var s []metrics.Sample
		for _, b := range g.pool.Backends {
			s = append(s, metrics.Sample{LabelValues: []string{b.Name}, Value: float64(b.Active())})
		}
		return s
	})

	for _, b := range o.Pool.Backends {
		g.proxies[b] = g.newProxy(b, o.Transport)
	}
	return g
}

func (g *Gateway) MetricsHandler() http.Handler { return g.reg.Handler() }

func (g *Gateway) newProxy(b *balancer.Backend, rt http.RoundTripper) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport: rt,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(b.URL) // joins base path, e.g. https://api.groq.com/openai + /v1/chat/completions
			pr.SetXForwarded()
			// Swap the client's gateway key for the provider's key.
			pr.Out.Header.Del("Authorization")
			if b.APIKey != "" {
				pr.Out.Header.Set("Authorization", "Bearer "+b.APIKey)
			}
		},
		// FlushInterval stays 0: ReverseProxy already flushes immediately for
		// text/event-stream and unknown-length bodies, which covers streaming.
		ModifyResponse: func(res *http.Response) error {
			res.Header.Set("X-Tollgate-Backend", b.Name)
			st, _ := res.Request.Context().Value(attemptKey{}).(*attempt)
			if st != nil && strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
				g.countTokens(res, st.client, b.Name)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// Record the error and write nothing, so ServeHTTP can retry
			// the request on another backend.
			if st, ok := r.Context().Value(attemptKey{}).(*attempt); ok {
				st.err = err
				return
			}
			http.Error(w, "bad gateway", http.StatusBadGateway)
		},
	}
}

// countTokens reads usage.total_tokens from a JSON response and puts the body back.
func (g *Gateway) countTokens(res *http.Response, clientName, backend string) {
	const limit = 4 << 20
	if res.ContentLength > limit {
		return
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, limit))
	res.Body.Close()
	res.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		return
	}
	res.ContentLength = int64(len(body))
	res.Header.Set("Content-Length", strconv.Itoa(len(body)))
	var u struct {
		Usage struct {
			TotalTokens float64 `json:"total_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &u) == nil && u.Usage.TotalTokens > 0 {
		g.tokens.Add(u.Usage.TotalTokens, clientName, backend)
	}
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &statusRecorder{ResponseWriter: w}
	backendName, clientName := "none", "anonymous"
	// Deferred so metrics are recorded even if the proxy aborts a broken stream.
	defer func() {
		code := rec.status
		if code == 0 {
			code = 499 // client went away before we responded
		}
		dur := time.Since(start)
		g.requests.Inc(backendName, strconv.Itoa(code))
		g.latency.Observe(dur.Seconds())
		if g.accessLog {
			g.log.Info("request", "method", r.Method, "path", r.URL.Path, "client", clientName,
				"backend", backendName, "status", code, "duration_ms", dur.Milliseconds())
		}
	}()

	// 1. Authenticate with a gateway-issued key (never the provider's key).
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	c, ok := g.clients[key]
	if key == "" || !ok {
		writeError(rec, http.StatusUnauthorized, "invalid_api_key", "missing or unknown gateway API key")
		return
	}
	clientName = c.name

	// 2. Rate limit per client.
	if allowed, wait := c.bucket.Allow(time.Now()); !allowed {
		g.limited.Inc(c.name)
		rec.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		writeError(rec, http.StatusTooManyRequests, "rate_limited", "rate limit exceeded for client "+c.name)
		return
	}

	// 3. Buffer the body (bounded) so guardrails can inspect it and so it can be replayed on failover.
	body, err := io.ReadAll(http.MaxBytesReader(rec, r.Body, g.maxBody))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(rec, http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds limit")
		} else {
			writeError(rec, http.StatusBadRequest, "bad_body", "could not read request body")
		}
		return
	}

	// 4. Guardrails on chat requests.
	if r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions" {
		res, err := g.guard.Check(body)
		if err != nil {
			writeError(rec, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
		if res.Blocked {
			g.blocked.Inc(res.Reason)
			g.log.Warn("guard blocked request", "client", c.name, "reason", res.Reason, "matched", res.Matched)
			writeError(rec, http.StatusBadRequest, res.Reason+"_blocked", "request blocked by gateway guardrails")
			return
		}
		for typ, n := range res.Redactions {
			g.redactions.Add(float64(n), typ)
		}
		body = res.Body
	}

	// 5. Pick a backend and proxy; on a connection-level error, mark it down and try the next.
	if !g.pool.AnyHealthy() {
		writeError(rec, http.StatusServiceUnavailable, "no_healthy_upstream", "all backends are unhealthy")
		return
	}
	tried := map[*balancer.Backend]bool{}
	var lastErr error
	for range g.pool.Backends {
		b := g.pool.Pick(func(b *balancer.Backend) bool { return tried[b] })
		if b == nil {
			break
		}
		tried[b] = true
		backendName = b.Name

		st := &attempt{client: c.name}
		out := r.WithContext(context.WithValue(r.Context(), attemptKey{}, st))
		out.Body = io.NopCloser(bytes.NewReader(body))
		out.ContentLength = int64(len(body))
		out.Header = r.Header.Clone()
		out.Header.Del("Content-Length")

		g.forward(b, rec, out)

		if st.err == nil || rec.wrote {
			return // success, or the upstream already started responding
		}
		if r.Context().Err() != nil {
			return // the client disconnected; not the backend's fault
		}
		lastErr = st.err
		g.upstreamErr.Inc(b.Name)
		g.failovers.Inc(b.Name)
		if b.SetHealthy(false) { // passive health check: stop sending traffic now
			g.log.Warn("backend down", "backend", b.Name, "reason", "upstream error", "err", st.err)
		}
	}
	backendName = "none"
	msg := "all backends failed"
	if lastErr != nil {
		msg += ": " + lastErr.Error()
	}
	writeError(rec, http.StatusBadGateway, "upstream_unavailable", msg)
}

// forward runs one proxy attempt; the deferred Release keeps the in-flight
// count right even if a broken stream makes the proxy panic(http.ErrAbortHandler).
func (g *Gateway) forward(b *balancer.Backend, w http.ResponseWriter, r *http.Request) {
	b.Acquire()
	defer b.Release()
	g.proxies[b].ServeHTTP(w, r)
}

func writeError(w http.ResponseWriter, code int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"type": typ, "message": msg}})
}

// statusRecorder remembers the status code and whether anything was written.
// Unwrap lets http.ResponseController reach the real writer's Flush for streaming.
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if code >= 200 && !s.wrote {
		s.status, s.wrote = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if !s.wrote {
		s.WriteHeader(http.StatusOK)
	}
	return s.ResponseWriter.Write(p)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }
