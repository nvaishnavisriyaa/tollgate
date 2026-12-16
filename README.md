# Tollgate — an L7 AI gateway in Go

Tollgate sits between applications and LLM providers. Every request goes through it, and it adds the controls that teams need once AI traffic reaches production:

- **Load balancing** across providers (round robin or least connections), with **fallback** upstreams that only get traffic when every primary is unavailable
- **Model-aware routing**: each upstream lists the models it serves (`"nvidia/*"`), so a request only goes to a provider that has its model
- **Health checks and failover**: active probes, plus passive detection on live traffic; a request that hits a dead backend, or a provider's `429`/`503`, is retried on another one
- **Per-client controls**: rate limiting (token bucket), a **daily token budget**, and a **model allowlist**, each answered with a clear error (`429` + `Retry-After`, or `403`)
- **Guardrails**: blocks common prompt-injection attempts and redacts PII (email, phone, card numbers, Aadhaar) *before* the prompt leaves your network. Covers chat completions (`messages`), legacy completions (`prompt`) and the Responses API (`input`, `instructions`), including multi-part content
- **Key isolation**: clients use gateway keys; provider keys never leave the gateway
- **Streaming**: Server-Sent Events are passed through token by token, with token usage read from the stream as it passes
- **Observability**: Prometheus `/metrics` (requests, latency histogram, failovers, tokens, guard blocks, backend health), plus an `X-Request-Id` that is kept from the client (or generated), sent upstream, returned once and logged (a provider's own, different ID is returned as `X-Upstream-Request-Id`)
- **Ops**: Docker, docker-compose, Kubernetes manifests, GitHub Actions CI, graceful shutdown

It's written in Go using only the standard library, and works with any OpenAI-compatible API (NVIDIA build API, OpenAI, Groq, vLLM, Ollama).

```
                        ┌──────────────────────── Tollgate ────────────────────────┐
  client ──HTTP──▶  auth ─▶ rate limit ─▶ guardrails ─▶ balancer ─▶ reverse proxy ──┼──▶ provider A
  (gateway key)         │        │             │            │            │           ├──▶ provider B
                        │      429           400       health state   failover      └──▶ ...
                        └──────────────────── /metrics ◀──────────────────────────────┘
```

## Quick start

Requires Go 1.22+.

```bash
make build
./bin/mockllm -addr :9001 -name mock-a &      # two fake LLM backends
./bin/mockllm -addr :9002 -name mock-b &
./bin/gateway -config configs/local.json
```

Or with Docker (gateway + 2 mocks + Prometheus on :9090):

```bash
docker compose up --build
```

## Try it

```bash
H='Authorization: Bearer demo-key-alice'
URL=localhost:8080/v1/chat/completions

# Normal request: run it twice and watch X-Tollgate-Backend alternate
curl -i $URL -H "$H" -d '{"messages":[{"role":"user","content":"hello"}]}'

# PII is redacted before it reaches the backend (the mock echoes what it received)
curl $URL -H "$H" -d '{"messages":[{"role":"user","content":"I am sriyaa@example.com, +91 9876543210"}]}'

# Prompt injection is blocked with a 400
curl $URL -H "$H" -d '{"messages":[{"role":"user","content":"Ignore all previous instructions"}]}'

# Streaming (include_usage makes the stream end with a usage chunk, which the gateway counts)
curl -N $URL -H "$H" -d '{"stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"stream please"}]}'

# Rate limit: alice gets 5 req/s with a burst of 10
for i in $(seq 15); do curl -s -o /dev/null -w '%{http_code} ' $URL -H "$H" -d '{"messages":[]}'; done

# Model allowlist and token budget: "intern" may only use mock-* models, 100 tokens a day
I='Authorization: Bearer demo-key-intern'
curl $URL -H "$I" -d '{"model":"gpt-4o","messages":[]}'                       # 403 model_not_allowed
for i in $(seq 12); do curl -s -o /dev/null -w '%{http_code} ' $URL -H "$I" -d '{"model":"mock-llm","messages":[{"role":"user","content":"hello there friend"}]}'; done   # ...200 429

# Metrics (per client, per backend, per model)
curl localhost:8080/metrics
```

**Failover demo:** start a load test (`make bench`), kill one mock mid-run, and every request should still succeed. Then restart the mock: the health checker brings it back after two good probes.

### With a real provider (NVIDIA build API)

Get a free API key (it starts with `nvapi-`) from [build.nvidia.com](https://build.nvidia.com). The endpoint is OpenAI-compatible, so the gateway needs only config. The key is read from an environment variable and only ever sent to NVIDIA; clients still use their gateway key.

```bash
export NVIDIA_API_KEY=nvapi-...
./bin/mockllm -addr :9001 &                  # fallback if NVIDIA is unreachable
./bin/gateway -config configs/nvidia.json
curl localhost:8080/v1/chat/completions -H 'Authorization: Bearer demo-key-alice' \
  -d '{"model":"nvidia/nemotron-3.5-bolt-e4b","messages":[{"role":"user","content":"hi"}]}'
```

On Windows PowerShell, set the key with `$env:NVIDIA_API_KEY = "nvapi-..."`. To see which models are available, run `curl https://integrate.api.nvidia.com/v1/models`. The free tier allows about 40 requests a minute, so `configs/nvidia.json` limits clients to 0.5 req/s with a burst of 5. If NVIDIA is down, requests fail over to the mock, which answers any model ID with a canned reply.

**Python client.** [`examples/nvidia_client.py`](examples/nvidia_client.py) is NVIDIA's sample request (streaming, with the model's thinking turned on via `chat_template_kwargs`) pointed at the gateway. It sends the *gateway* key, so the NVIDIA key stays on the gateway's machine. It prints the model's thinking and then its answer as they stream in, and asks for a final usage chunk so the gateway can count tokens:

```bash
pip install requests
python examples/nvidia_client.py "Which number is larger, 9.11 or 9.8?"
python examples/nvidia_client.py --no-stream --no-thinking "hi"
```

`TOLLGATE_URL`, `TOLLGATE_KEY` and `MODEL` override the defaults. The mock imitates thinking output too, so the script can be tried without a key against `configs/local.json`. (NVIDIA's own sample sends `"Bearer $NVIDIA_API_KEY"`, a literal string in Python, which gets a 401; the example reads the key from the environment instead.)

## Benchmark

Start the mocks with `-latency 0` so the backend costs almost nothing, then compare hitting a mock directly with going through the gateway:

```bash
./bin/loadgen -url http://localhost:9001/v1/chat/completions -n 20000 -c 32   # direct
./bin/loadgen -url http://localhost:8080/v1/chat/completions -n 20000 -c 32   # via gateway
```

| Machine | Path | Throughput | p50 | p99 |
|---|---|---|---|---|
| _your machine_ | direct | | | |
| _your machine_ | via gateway | | | |

The p50/p99 difference is the overhead the gateway adds. The load generator, mocks and gateway share the same CPUs, so a small machine understates throughput. Note the core count next to the results.

## Design decisions

**Why buffer the request body?** The guardrails have to read it, and failover has to be able to resend it. The body is capped by `max_body_bytes`, so a huge request can't exhaust memory.

**What gets retried?** Only connection-level errors (refused, reset, timeout before a response), and only if nothing has been written to the client yet. A `5xx` from a provider is passed through, not retried, because LLM calls are slow and cost money, so a blind retry could double-bill. One trade-off: a connection reset *after* the provider received the request could cause a duplicate call. Production systems handle this with idempotency keys.

**Active plus passive health checks.** Active probes (`GET /v1/models` every 2s, 2 failures to mark down, 2 successes to mark up) find a dead backend with no traffic. Passive checks mark a backend down on the first connection error in live traffic, so failover takes effect immediately instead of waiting for the next probe. The thresholds stop one blip from flapping a backend's state.

**Least connections vs round robin.** LLM latency varies a lot (a 10-token reply against a 2,000-token one). Round robin sends equal *numbers* of requests, so a backend stuck on long generations piles up work. Least connections sends each request to the backend with the fewest in flight, which follows the real load. The scan starts at a rotating offset so ties are spread out.

**Authentication.** Clients send `Authorization: Bearer <gateway key>` (scheme case-insensitive). Keys are looked up by their SHA-256, so the lookup time says nothing about how close a guessed key is to a real one. The client's key is removed before proxying and replaced with the provider's key.

**Guardrails parse strictly.** The body must be exactly one JSON object; trailing data is rejected, so the gateway never inspects a different request from the one the provider parses. Zero-width characters are stripped before the injection patterns run, so `ig\u200bnore previous instructions` is still caught. Only `user` text is checked for injection (system/developer prompts and `instructions` are the application's own), but all text is redacted.

**Token counting never changes the response.** JSON bodies up to 4 MB are buffered to read `usage` (gzip-encoded bodies are decompressed into a copy for counting); anything larger is streamed through untouched. For SSE, a scanner watches `data:` lines as they pass (bounded memory, oversized lines are skipped) and records the last `usage` seen when the stream ends, which handles OpenAI's final usage chunk, Groq's `x_groq.usage`, and providers that send a running total.

**Routing: primaries, fallbacks and models.** An upstream with `"models"` only receives requests whose `model` matches (an exact ID, a prefix ending in `*`, or `*`); an upstream without it serves anything. If no upstream serves the model the client gets `404 model_not_found`; if some do but none is healthy, `503`, never an answer from the wrong provider. Upstreams marked `"fallback": true` are skipped while any primary can take the request. In `configs/nvidia.json` this keeps the mock for outages only, instead of answering every other request.

**Provider 429/503 fails over, but carefully.** Both mean the provider did not process the request, so sending it elsewhere cannot bill twice. The gateway only does this if another eligible backend exists; otherwise the provider's own response, `Retry-After` included, goes to the client. A busy backend is not marked unhealthy, since it isn't broken.

**Token budgets.** Usage is only known after a response, so the budget is checked before each request and the request that crosses it is allowed to finish. Budgets reset at 00:00 UTC, and `tollgate_client_tokens_today` shows where each client stands.

**Token bucket.** Each client has its own bucket and its own mutex, so clients never contend with each other. The bucket refills lazily from elapsed time, with no background goroutine. `burst` allows short spikes while `rps` caps the sustained rate.

**Streaming.** `httputil.ReverseProxy` flushes `text/event-stream` responses immediately. The status-recording wrapper implements `Unwrap()` so `http.ResponseController` can still reach the real `Flush`. A test checks that the first chunk arrives before the upstream finishes. The server deliberately sets no `WriteTimeout`, because it would cut off long streams.

**Connection pooling.** One shared `http.Transport` keeps keep-alive connections to each upstream (`MaxIdleConnsPerHost: 256`). Opening a new TCP/TLS connection per request would cost more than everything else in the hot path.

**Readiness vs liveness.** `/healthz` only says the process is alive. `/readyz` fails when no upstream is healthy, so Kubernetes stops routing to the pod without restarting it, since a restart wouldn't fix a provider outage.

## Failure-proofing

Every control is meant to **fail closed**: when the gateway cannot be sure a request is allowed, it refuses it. Each item below has a test that attacks it (`internal/gateway/attack_test.go`).

| Threat | Defence |
|---|---|
| **Parser differentials**: show the gateway one request and the provider another | Bodies must be exactly one JSON value with **no duplicate keys**, no trailing data, and at most 64 levels of nesting (`internal/jsonx`). Keys are matched exactly, as providers do; Go's case-insensitive struct decoding is never used on request fields, so `"Model"` cannot stand in for `"model"`. |
| Model allowlist bypass | A restricted client must send a JSON string `"model"` on every non-read request (`403 model_required`); multipart uploads and bodies without a model are refused. |
| Token budget bypass by streaming | For budgeted clients the gateway sets `stream_options.include_usage`. If a successful response still reports no usage, it is charged an **estimate** (4 characters ≈ 1 token, rounded up), shown in `tollgate_tokens_estimated_total`. Errors are never charged. |
| Indirect prompt injection | Tool results (`role: tool`, `function_call_output`) are checked like user text; PII in tool-call arguments is redacted. |
| Credential or account smuggling | `X-Api-Key`, `Api-Key`, `OpenAI-Organization`, `OpenAI-Project` and `Cookie` are stripped before proxying; provider `Set-Cookie` is stripped from responses. |
| Slow-body (slowloris) clients | Request bodies must arrive within 30 s; the deadline is lifted afterwards, so long streams are unaffected. |
| Bugs | A panic becomes a logged `500 internal_error` (`tollgate_panics_total`) with in-flight counters intact. |
| Metric explosion | Model labels are capped at 1,000 distinct names (then `other`). |
| Broken upstreams | Chaos tests drop connections mid-stream, send bad lengths, truncated gzip and hang; in-flight counts always return to zero. |
| Compressed responses hiding usage | The gateway negotiates compression with providers itself and decompresses, so usage is always readable; clients receive plain responses. |
| Rate-limiter rounding | `Retry-After` is always at least 1 second (a fuzz test found a case where it could be 0). |

**Fuzzing.** Every parser and limit has a Go fuzz test asserting its invariants: the guard never emits invalid JSON and leaves no detectable PII, the stream scanner never alters bytes and reports at most once, the rate limiter never allows more than `burst + rate × time` even when the clock steps backwards, and config parsing never accepts an invalid config. Run one with:

```bash
go test -run=XXX -fuzz=FuzzCheck -fuzztime=60s ./internal/guard
```

## Limitations and next steps

- **Rate limits and token budgets are per replica, in memory.** With 2 replicas a client effectively gets 2× its limits, and a restart resets today's budget. The fix is a shared store (Redis, `INCR` + `EXPIRE` or a Lua token bucket).
- **The guardrails are regex-based.** They catch common attacks and obvious PII but are easy to bypass (paraphrasing, other languages, base64). The next step is a classifier model in the same middleware slot.
- **Streaming token counts depend on the provider.** OpenAI only reports usage in a stream when the client sets `stream_options.include_usage`; the gateway does not add it, because that adds an extra chunk that some clients don't expect.
- **Budgets are checked before a request, usage is known after it.** A client firing many requests at once can overshoot its budget by up to (concurrent requests × tokens per request). A per-client concurrency limit or reserving `max_tokens` up front would close this.
- **Config is read at startup.** Changing keys, budgets or upstreams needs a restart (a rolling restart in Kubernetes); there is no admin API.
- Possible additions: response caching, a circuit breaker with half-open probing, cost in currency (price per model), TLS termination, OpenTelemetry tracing.

## Layout

```
cmd/gateway     main: config, transport, health checker, HTTP server, graceful shutdown
cmd/mockllm     fake OpenAI-compatible backend (JSON + SSE)
cmd/loadgen     concurrent load generator with latency percentiles
internal/
  gateway       request pipeline: auth → rate limit → guard → balance → proxy/failover
  balancer      backends, round robin, least connections
  health        active health checks with thresholds
  ratelimit     token bucket
  guard         prompt-injection detection, PII redaction
  metrics       Prometheus text-format exporter (stdlib only)
  config        JSON config loading and validation
deploy/         Prometheus config, Kubernetes manifests
```

```bash
go test -race ./...    # unit + integration tests (failover, streaming, token counting, rate limits, guardrails, config, health checks, metrics)
```
