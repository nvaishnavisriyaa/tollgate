// Package gateway is the HTTP handler that ties everything together:
// auth -> rate limit -> guardrails -> load balancing -> proxy (with failover).
package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httputil"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nvaishnavisriyaa/tollgate/internal/balancer"
	"github.com/nvaishnavisriyaa/tollgate/internal/guard"
	"github.com/nvaishnavisriyaa/tollgate/internal/jsonx"
	"github.com/nvaishnavisriyaa/tollgate/internal/metrics"
	"github.com/nvaishnavisriyaa/tollgate/internal/ratelimit"
)

type ClientSpec struct {
	Name  string
	Key   string
	RPS   float64
	Burst int
	// Models limits which models the client may call (same patterns as
	// balancer.MatchModel); empty means any.
	Models []string
	// DailyTokenBudget caps the tokens the client may use per UTC day; 0 means unlimited.
	DailyTokenBudget float64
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
	budget *ratelimit.Budget
	models []string
}

type Gateway struct {
	pool      *balancer.Pool
	proxies   map[*balancer.Backend]*httputil.ReverseProxy
	clients   map[[32]byte]*client // keyed by SHA-256 of the API key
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
	estimated   *metrics.CounterVec
	panics      *metrics.CounterVec

	modelsMu sync.Mutex
	models   map[string]bool // model labels seen, capped at maxSeries
}

// attempt carries per-try state from the ReverseProxy callbacks back to ServeHTTP.
type attempt struct {
	client   *client
	model    string
	prompt   float64 // estimated prompt tokens, for providers that report no usage
	canRetry bool    // another backend could take the request if this one declines
	declined int     // status of a 429/503 the gateway retried elsewhere instead of returning
	err      error   // set by ErrorHandler; nil means the response went to the client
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
		clients:   map[[32]byte]*client{},
		guard:     o.Guard,
		maxBody:   o.MaxBodyBytes,
		log:       o.Logger,
		accessLog: o.AccessLog,
		reg:       &metrics.Registry{},
		models:    map[string]bool{},
	}
	now := time.Now()
	for _, c := range o.Clients {
		g.clients[sha256.Sum256([]byte(c.Key))] = &client{
			name:   c.Name,
			bucket: ratelimit.NewBucket(c.RPS, c.Burst, now),
			budget: ratelimit.NewBudget(c.DailyTokenBudget),
			models: c.Models,
		}
	}

	g.requests = g.reg.NewCounterVec("tollgate_requests_total", "Requests handled, by client, backend and status code.", "client", "backend", "code")
	g.latency = g.reg.NewHistogram("tollgate_request_duration_seconds", "End-to-end request latency through the gateway.",
		[]float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30})
	g.upstreamErr = g.reg.NewCounterVec("tollgate_upstream_errors_total", "Connection-level errors talking to a backend.", "backend")
	g.failovers = g.reg.NewCounterVec("tollgate_failovers_total", "Requests retried on another backend after a connection error or a 429/503.", "from_backend")
	g.limited = g.reg.NewCounterVec("tollgate_ratelimited_total", "Requests rejected with 429, by client and reason (rate or token budget).", "client", "reason")
	g.blocked = g.reg.NewCounterVec("tollgate_guard_blocked_total", "Requests blocked by guardrails.", "reason")
	g.redactions = g.reg.NewCounterVec("tollgate_pii_redactions_total", "PII values redacted before reaching a backend.", "type")
	g.tokens = g.reg.NewCounterVec("tollgate_tokens_total", "LLM tokens reported by backends (JSON and streaming responses).", "client", "backend", "model")
	g.estimated = g.reg.NewCounterVec("tollgate_tokens_estimated_total", "Tokens charged to budgets by estimate, for successful responses that reported no usage.", "client")
	g.panics = g.reg.NewCounterVec("tollgate_panics_total", "Requests that hit an internal error and got a 500.")
	g.reg.NewGaugeFunc("tollgate_client_tokens_today", "Tokens each client has used since UTC midnight (counted against daily_token_budget).", []string{"client"}, func() []metrics.Sample {
		now := time.Now()
		var s []metrics.Sample
		for _, c := range g.clients {
			s = append(s, metrics.Sample{LabelValues: []string{c.name}, Value: c.budget.Used(now)})
		}
		sort.Slice(s, func(i, j int) bool { return s[i].LabelValues[0] < s[j].LabelValues[0] })
		return s
	})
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
			// Swap the client's gateway key for the provider's key, and drop
			// anything a client could use to pass its own credentials or pick
			// the provider account's organization or project.
			for _, h := range clientOnlyHeaders {
				pr.Out.Header.Del(h)
			}
			if b.APIKey != "" {
				pr.Out.Header.Set("Authorization", "Bearer "+b.APIKey)
			}
		},
		// FlushInterval stays 0: ReverseProxy already flushes immediately for
		// text/event-stream and unknown-length bodies, which covers streaming.
		ModifyResponse: func(res *http.Response) error {
			res.Header.Set("X-Tollgate-Backend", b.Name)
			// The gateway already set X-Request-Id on the response; ReverseProxy
			// adds upstream headers, so an echoed ID would appear twice. Keep a
			// provider's own, different ID under its own name.
			if up := res.Header.Get("X-Request-Id"); up != "" && up != res.Request.Header.Get("X-Request-Id") {
				res.Header.Set("X-Upstream-Request-Id", up)
			}
			res.Header.Del("X-Request-Id")
			res.Header.Del("Set-Cookie") // provider cookies would be scoped to the gateway's domain
			st, _ := res.Request.Context().Value(attemptKey{}).(*attempt)
			if st == nil {
				return nil
			}
			// A 429 or 503 means the provider did not process the request, so
			// it is safe to send it elsewhere (no double billing). Returning an
			// error hands the request back to ServeHTTP without writing anything.
			if st.canRetry && (res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusServiceUnavailable) {
				st.declined = res.StatusCode
				return fmt.Errorf("upstream returned %d", res.StatusCode)
			}
			record := func(n float64, estimated bool) { g.recordTokens(st, b.Name, n, estimated) }
			// Estimate usage only for successful model calls: errors and
			// listings carry no usage and cost nothing.
			estimate := st.model != "" && res.StatusCode >= 200 && res.StatusCode < 300
			ct := res.Header.Get("Content-Type")
			switch {
			case strings.HasPrefix(ct, "application/json"):
				g.countTokens(res, st.prompt, estimate, record)
			case strings.HasPrefix(ct, "text/event-stream"):
				sc := newUsageScanner(res.Body, record)
				if estimate {
					sc.withEstimate(st.prompt)
				}
				res.Body = sc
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

// recordTokens adds a response's token usage to the client's daily budget and
// the metrics. Estimates go to their own metric, never to tokens_total.
func (g *Gateway) recordTokens(st *attempt, backend string, n float64, estimated bool) {
	st.client.budget.Add(n, time.Now())
	if estimated {
		g.estimated.Add(n, st.client.name)
		return
	}
	g.tokens.Add(n, st.client.name, backend, g.modelLabel(st.model))
}

// modelLabel bounds the model label's cardinality: model names come from
// clients, so past maxSeries distinct names (or for odd names) it is "other".
func (g *Gateway) modelLabel(m string) string {
	if m == "" {
		return "unknown"
	}
	if len(m) > 128 || strings.ContainsFunc(m, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "other"
	}
	g.modelsMu.Lock()
	defer g.modelsMu.Unlock()
	if g.models[m] {
		return m
	}
	if len(g.models) >= maxSeries {
		return "other"
	}
	g.models[m] = true
	return m
}

// countTokens reads usage.total_tokens from a JSON response and puts the body back.
// Bodies over the limit, or that fail to read, are passed through untouched.
func (g *Gateway) countTokens(res *http.Response, prompt float64, estimate bool, record func(float64, bool)) {
	const limit = 4 << 20
	charge := func(chars int) { // fallback when the provider reports no usage
		if estimate {
			record(prompt+estimateTokens(chars), true)
		}
	}
	if res.ContentLength > limit {
		charge(int(res.ContentLength))
		return
	}
	orig := res.Body
	body, err := io.ReadAll(io.LimitReader(orig, limit+1))
	if err != nil || len(body) > limit {
		// Replay what was read, then the rest (or the same read error), so the
		// client gets exactly what the upstream sent.
		res.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), orig), orig}
		if err == nil {
			charge(len(body)) // over 4 MB: charge for at least what was seen
		}
		return
	}
	orig.Close()
	res.Body = io.NopCloser(bytes.NewReader(body))
	res.ContentLength = int64(len(body))
	res.Header.Set("Content-Length", strconv.Itoa(len(body)))

	// The client's Accept-Encoding is forwarded, so the upstream may compress.
	// Decompress a copy for counting; the client still gets the original bytes.
	if res.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return
		}
		if body, err = io.ReadAll(io.LimitReader(zr, limit)); err != nil {
			return
		}
	}
	if n := usageTokens(body); n > 0 {
		record(n, false)
	} else {
		charge(len(body))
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
		g.requests.Inc(clientName, backendName, strconv.Itoa(code))
		g.latency.Observe(dur.Seconds())
		if g.accessLog {
			g.log.Info("request", "id", r.Header.Get("X-Request-Id"), "method", r.Method, "path", r.URL.Path, "client", clientName,
				"backend", backendName, "status", code, "duration_ms", dur.Milliseconds())
		}
	}()
	// Contain bugs: a panic becomes a logged 500 instead of a dropped connection.
	// http.ErrAbortHandler is how the proxy aborts a broken stream, so it is re-raised.
	defer func() {
		if p := recover(); p != nil {
			if p == http.ErrAbortHandler {
				panic(p)
			}
			g.panics.Inc()
			g.log.Error("panic serving request", "id", r.Header.Get("X-Request-Id"), "panic", p, "stack", string(debug.Stack()))
			if !rec.wrote {
				writeError(rec, http.StatusInternalServerError, "internal_error", "internal gateway error")
			}
		}
	}()

	// 0. Correlate logs across client, gateway and upstream.
	reqID := requestID(r.Header.Get("X-Request-Id"))
	r.Header.Set("X-Request-Id", reqID)
	rec.Header().Set("X-Request-Id", reqID)

	// 1. Authenticate with a gateway-issued key (never the provider's key).
	// Keys are looked up by hash so lookup time does not depend on how much
	// of a guessed key matches a real one.
	key := bearerToken(r.Header.Get("Authorization"))
	c, ok := g.clients[sha256.Sum256([]byte(key))]
	if key == "" || !ok {
		writeError(rec, http.StatusUnauthorized, "invalid_api_key", "missing or unknown gateway API key")
		return
	}
	clientName = c.name

	// 2. Rate limit per client.
	if allowed, wait := c.bucket.Allow(time.Now()); !allowed {
		g.limited.Inc(c.name, "rate")
		rec.Header().Set("Retry-After", retryAfter(wait))
		writeError(rec, http.StatusTooManyRequests, "rate_limited", "rate limit exceeded for client "+c.name)
		return
	}
	if over, wait := c.budget.Exceeded(time.Now()); over {
		g.limited.Inc(c.name, "token_budget")
		rec.Header().Set("Retry-After", retryAfter(wait))
		writeError(rec, http.StatusTooManyRequests, "token_budget_exceeded", "daily token budget used up for client "+c.name+"; it resets at 00:00 UTC")
		return
	}

	// 3. Buffer the body (bounded in size and time) so guardrails can inspect it
	// and so it can be replayed on failover. The deadline stops a client from
	// holding a connection open by sending its body very slowly; it is lifted
	// afterwards so long streaming responses are unaffected.
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Now().Add(bodyReadTimeout)) // not supported by every writer (tests); best effort
	body, err := io.ReadAll(http.MaxBytesReader(rec, r.Body, g.maxBody))
	rc.SetReadDeadline(time.Time{})
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(rec, http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds limit")
		} else {
			writeError(rec, http.StatusBadRequest, "bad_body", "could not read request body")
		}
		return
	}

	// 3b. JSON must parse the same way for the gateway and the provider:
	// no duplicate keys, no trailing data, bounded nesting.
	isJSON := len(body) > 0 && jsonx.LooksLikeJSON(r.Header.Get("Content-Type"), body)
	if isJSON {
		if err := jsonx.Strict(body); err != nil {
			writeError(rec, http.StatusBadRequest, "invalid_json", "request body is not valid JSON: "+err.Error())
			return
		}
	}

	// 4. Guardrails on prompt-carrying requests (chat, legacy completions, responses).
	if guarded(r) {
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

	// 5. Model policy: is the client allowed this model, and does any backend serve it?
	var model string
	if isJSON {
		if model, err = requestModel(body); err != nil {
			writeError(rec, http.StatusBadRequest, "invalid_model", err.Error())
			return
		}
	}
	if len(c.models) > 0 {
		// Fail closed: a restricted client must name an allowed model on any
		// request that could run one. Only reads (GET/HEAD) may omit it.
		if model == "" && r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeError(rec, http.StatusForbidden, "model_required", "client "+c.name+" may only call specific models, so requests need a JSON \"model\" field")
			return
		}
		if model != "" && !balancer.MatchModel(c.models, model) {
			writeError(rec, http.StatusForbidden, "model_not_allowed", "client "+c.name+" may not use model "+model)
			return
		}
	}
	if !g.pool.Serves(model) {
		writeError(rec, http.StatusNotFound, "model_not_found", "no upstream serves model "+model)
		return
	}

	// 5b. A budget is only as good as its usage data: ask the provider to
	// report usage on streams, which OpenAI-style APIs omit unless asked.
	if c.budget.Limited() && isJSON && guarded(r) {
		if body, err = requireStreamUsage(body); err != nil {
			writeError(rec, http.StatusBadRequest, "invalid_json", err.Error())
			return
		}
	}

	// 6. Pick a backend and proxy. On a connection error, mark it down and try the
	// next; on a 429/503, try the next without marking it down.
	tried := map[*balancer.Backend]bool{}
	unusable := func(b *balancer.Backend) bool { return tried[b] || !b.Serves(model) }
	if !g.pool.Available(unusable) {
		writeError(rec, http.StatusServiceUnavailable, "no_healthy_upstream", "no healthy backend serves this request")
		return
	}
	var lastErr error
	var failed *balancer.Backend
	for range g.pool.Backends {
		b := g.pool.Pick(unusable)
		if b == nil {
			break
		}
		if failed != nil {
			g.failovers.Inc(failed.Name) // counted only when there is somewhere to fail over to
		}
		tried[b] = true
		backendName = b.Name

		st := &attempt{client: c, model: model, prompt: estimateTokens(len(body)), canRetry: g.pool.Available(unusable)}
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
		lastErr, failed = st.err, b
		if st.declined != 0 {
			// Busy or overloaded, not broken: try elsewhere but keep it in rotation.
			g.log.Warn("backend declined request, failing over", "backend", b.Name, "status", st.declined)
			continue
		}
		g.upstreamErr.Inc(b.Name)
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

// retryAfter formats a wait as a Retry-After value in whole seconds, rounded
// up and at least 1, so a client is never told to retry immediately.
func retryAfter(wait time.Duration) string {
	return strconv.Itoa(max(1, int(math.Ceil(wait.Seconds()))))
}

// requestModel returns the "model" field of a JSON request body ("" if the
// body is not an object or has no model). Keys are matched exactly, as
// providers do; Go's struct decoding would also accept "Model" or "MODEL".
func requestModel(body []byte) (string, error) {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return "", nil // valid JSON (checked earlier) but not an object
	}
	raw, ok := top["model"]
	if !ok {
		return "", nil
	}
	var model string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &model) != nil {
		return "", errors.New(`"model" must be a string`)
	}
	return model, nil
}

// requireStreamUsage sets stream_options.include_usage on a streaming request,
// so the provider reports the tokens used. Other requests are returned as is.
func requireStreamUsage(body []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber() // keep numbers exactly as sent
	var req map[string]any
	if dec.Decode(&req) != nil {
		return body, nil // not an object: nothing to change
	}
	if stream, _ := req["stream"].(bool); !stream {
		return body, nil
	}
	opts, ok := req["stream_options"].(map[string]any)
	if !ok {
		if req["stream_options"] != nil {
			return nil, errors.New(`"stream_options" must be an object`)
		}
		opts = map[string]any{}
	}
	if v, _ := opts["include_usage"].(bool); v {
		return body, nil
	}
	opts["include_usage"] = true
	req["stream_options"] = opts
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(req); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// guarded reports whether a request carries a prompt the guardrails must inspect.
// Matching on the suffix also covers trailing slashes and provider base paths.
func guarded(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	p := strings.TrimRight(r.URL.Path, "/")
	return strings.HasSuffix(p, "/completions") || strings.HasSuffix(p, "/responses") // includes /chat/completions
}

// bearerToken extracts the token from an "Authorization: Bearer <token>" header.
// The scheme is case-insensitive (RFC 7235); anything else yields "".
func bearerToken(h string) string {
	const scheme = "bearer "
	if len(h) <= len(scheme) || !strings.EqualFold(h[:len(scheme)], scheme) {
		return ""
	}
	return strings.TrimSpace(h[len(scheme):])
}

// requestID keeps a sane client-supplied ID, or makes a new random one.
func requestID(in string) string {
	if n := len(in); n > 0 && n <= 128 && !strings.ContainsFunc(in, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return in
	}
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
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
