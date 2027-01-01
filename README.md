# GoProxy – reverse proxy with caching, rate limiting, and observability

[![CI](https://github.com/Tuhin-SnapD/GoProxy/actions/workflows/central-ci.yml/badge.svg)](https://github.com/Tuhin-SnapD/GoProxy/actions/workflows/central-ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.21%2B-00ADD8.svg)](go.mod)

GoProxy is a zero-dependency Go reverse proxy with RFC-aware response caching, sliding-window per-IP rate limiting, Prometheus and JSON observability, structured logging (`log/slog`), request correlation IDs (`X-Request-Id`), an embedded dashboard UI, and automated unit/integration tests.

![GoProxy Dashboard](./landing.png)

> **Scope:** GoProxy is a single-process reverse proxy designed for learning, local development, internal services, and lightweight edge deployments. It serves plain HTTP (terminate TLS in front of it with Caddy, Nginx, or a load balancer), stores cache/rate-limit state in memory, and routes to a single upstream backend.

---

## The short version

**Problem.** A local or internal service needs caching, per-IP rate limiting and metrics in front of it. Standing up nginx or Traefik for that means a config file, a reload, and a separate place to read the numbers.

**Number.** One binary, no third-party modules. In the benchmark in `proxy/bench_test.go`, a GET answered from the cache costs **14.6 µs and 42 allocations**, against **67.7 µs** for the same request going through to a local test backend, and it never touches the upstream. Reproduce:

```bash
go test -bench . -benchmem -run '^$' ./proxy
```

**For.** Anyone who wants a cache, a limiter and a dashboard in front of a service without adopting a proxy platform: local development, internal tools, a small edge deployment behind TLS termination.

**Demo.** `docker-compose up -d`, then open `http://localhost:8080/` for the dashboard, `/metrics` for Prometheus, `/requests.json` for the last 200 requests. The screenshot at the top of this page is that dashboard.

### Instead of

| Instead of | Use it when | This is for |
|---|---|---|
| nginx or Caddy | You need TLS, multiple upstreams, rewrites, or a battle-tested edge config | A single upstream, a cache that honours `Cache-Control` and `Vary`, and metrics you can read without a second tool |
| Traefik or Envoy | You are routing across containers with dynamic service discovery | One process, one flag set, no control plane |
| Hand-written middleware | The caching rules you need are trivial | The RFC parts you would otherwise get wrong: `s-maxage`, `Vary: *`, `Set-Cookie`, `ETag`/`304`, hop-by-hop headers, `X-Forwarded-*` spoofing |


## Key Features

### Caching (`cache/`, `proxy/`)
- Caches `200 OK` responses to `GET` requests (configurable max TTL and entry cap).
- Honors upstream **`Cache-Control`** directives: `s-maxage` (takes precedence for shared caches), `max-age` (clamped to `-cache-ttl`), `no-store`, `no-cache`, `private`, and responses containing `Set-Cookie`.
- Requests with an **`Upgrade`** header (e.g. WebSocket) bypass the cache and are tunnelled to the backend.
- Respects request **`Authorization`** and **`Cache-Control: no-store` / `no-cache`** by bypassing cache.
- A request with a **`Cookie`** header is answered from the cache, and its response stored, only when the response has `Cache-Control: public` or `s-maxage`.
- Full **`Vary`** header support (separate cache entries per canonicalized header combination; `Vary: *` is never cached).
- Conditional **`ETag` / `If-None-Match`** handling returning `304 Not Modified` on cache hits (including weak `W/` tags).
- Deep-copies responses into immutable `cache.Response` entries on cache write and serves them via read-only accessors on cache hits without copying the body.
- Strips RFC 9110 hop-by-hop headers when replaying cached responses.
- Bounds memory with **`-max-cache-entries`** (expired-first eviction) and **`-max-cache-body-bytes`** (streams oversized responses without buffering them).
- Emits **`X-Cache`** (`HIT`, `MISS`, or `BYPASS`) and **`Age`** headers.

### Protection & Security
- Sliding-window per-IP rate limiting with `Retry-After` headers on `429 Too Many Requests`.
- Safe client IP extraction: with `-trust-proxy` off (default), client-supplied `X-Forwarded-For`, `X-Real-IP`, and `Forwarded` headers are stripped before forwarding, `X-Real-IP` is set to the peer address, and the backend sees the peer as the sole `X-Forwarded-For` entry. With `-trust-proxy` on, forwarding headers are preserved (and the leftmost `X-Forwarded-For` entry is used for client-IP extraction), so only enable it behind a trusted proxy that sanitizes those headers.
- Fixes `X-Forwarded-Host` (reads `req.Host`) and sets `X-Forwarded-Proto`.
- Slowloris/header limits (`ReadHeaderTimeout: 10s`, `MaxHeaderBytes: 1 MiB`) and graceful shutdown via `server.Shutdown`.
- Distinguishes upstream errors cleanly (`502 Bad Gateway`, `504 Gateway Timeout`) without leaking internal error details.
- Security response headers (`X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy`, and strict `CSP` on UI).
- Optional **`-admin-port`** separates public proxy traffic from the dashboard UI, `/metrics`, `/metrics.json`, `/requests.json`, and `/ready`.

### Observability & UI (`metrics/`, `ui/`)
- **Structured logs (`log/slog`)** in JSON (default) or text format (`-log-format`).
- **`X-Request-Id`** correlation IDs (validates/preserves safe incoming IDs up to 64 chars or generates a random 32-hex-char ID), echoed on responses, forwarded upstream, logged, and shown in the dashboard.
- **Prometheus metrics** at `/metrics` (`text/plain; version=0.0.4`):
  - `goproxy_total_requests`, `goproxy_cache_hits`, `goproxy_cache_misses`, `goproxy_cache_bypasses`
  - `goproxy_blocked_requests`, `goproxy_error_requests`, `goproxy_cache_entries`, `goproxy_cache_hit_rate`
  - `goproxy_average_response_time`, `goproxy_response_time_p50_ms`, `goproxy_response_time_p95_ms`, `goproxy_response_time_p99_ms`
  - `goproxy_response_time_samples`, `goproxy_uptime_seconds` (`gauge`)
  - `goproxy_rate_limit_per_min`, `goproxy_cache_ttl_seconds`, `goproxy_backend_info` (gauges, with the backend URL on the `backend` label)
  - `goproxy_rate_limit_tracked_ips` and `goproxy_rate_limit_max_ips` (gauges for the current count and configured cap)
- **JSON metrics** at `/metrics.json` and **recent request ring buffer** (last 200 requests) at `/requests.json`.
- **Health & readiness probes:** `/health` (returns `OK` or JSON with `Accept: application/json`) and `/ready` (TCP reachability probe to backend).
- **Embedded Dashboard (`/`):** Dark/light theme toggle, balanced KPI cards, live health indicator, per-request latency area chart with hover tooltips, traffic breakdown bars, searchable/filterable request table (`All`, `HIT`, `MISS`, `Bypass`, `429`, `5xx`), expandable row details (including `Request ID`), and full HTML escaping to prevent XSS.

---

## Requirements
- Go **1.21+** (uses stdlib `log/slog`; no external Go module dependencies)
- Windows, macOS, or Linux
- Optional: Docker + Docker Compose

---

## Quick Start

### Windows (one-click)
```bat
run.bat         # builds both binaries, starts test backend on :8081 and proxy on :8080
stop.bat        # stops both processes
```

Override the proxy port:
```bat
run.bat 9090
```

### Docker Compose
```bash
docker-compose up -d
```
Starts the test backend (`:8081`), GoProxy (`:8080`), and optional Prometheus (`:9090`).

### Build & Run Manually
```bash
go build -o goproxy ./cmd/goproxy
go build -tags testserver -o test_server ./cmd/goproxy/test_server.go

./test_server                                # terminal 1 (listens on :8081)
./goproxy -backend http://localhost:8081     # terminal 2 (serves on :8080)
```

---

## CLI Flags

| Flag | Type | Default | Description |
| --- | --- | --- | --- |
| `-config` | `string` | `""` | Path to a JSON config file (see `example_config.json`); CLI flags override file values, and unknown keys are rejected |
| `-port` | `string` | `"8080"` | Port for proxy traffic (and admin endpoints if `-admin-port` is unset) |
| `-admin-port` | `string` | `""` | Optional separate port for `/`, `/metrics`, `/metrics.json`, `/requests.json`, and `/ready` |
| `-backend` | `string` | `"http://localhost:8081"` | Backend base URL (must include scheme and host) |
| `-rate-limit` | `int` | `100` | Max requests per client IP per minute |
| `-max-rate-limit-ips` | `int` | `50000` | Maximum number of distinct client IPs the rate limiter tracks (at least 1) |
| `-cache-ttl` | `duration` | `5m` | Maximum TTL for cached `GET` responses |
| `-max-cache-entries` | `int` | `10000` | Maximum number of cached entries before eviction |
| `-max-cache-body-bytes` | `int` | `5242880` (5 MiB) | Maximum response body size buffered for caching |
| `-trust-proxy` | `bool` | `false` | Trust `X-Forwarded-For` / `X-Real-IP` headers for client IP |
| `-read-timeout` | `duration` | `30s` | Time limit for reading the entire request; `0` disables it. Header reading remains limited to 10s |
| `-write-timeout` | `duration` | `30s` | Time limit for writing a response; `0` disables it for streaming |
| `-idle-timeout` | `duration` | `60s` | Time limit for idle keep-alive connections; `0` uses the read timeout |
| `-upstream-timeout` | `duration` | `30s` | Timeout waiting for backend response headers |
| `-log-format` | `string` | `"json"` | Structured log format (`json` or `text`) |

### Recommended Production Invocation
Expose only proxy traffic (and `/health`) publicly, keep observability on an internal interface/port, and enable `-trust-proxy` only when sitting behind a trusted TLS-terminating reverse proxy or load balancer:

```bash
./goproxy \
  -port 8080 \
  -admin-port 9091 \
  -backend http://upstream.internal:3000 \
  -rate-limit 200 \
  -cache-ttl 5m \
  -max-cache-entries 20000 \
  -upstream-timeout 15s \
  -trust-proxy \
  -log-format json
```

---

## Endpoints

| Path | Single-port mode | Split-port mode (`-admin-port`) | Purpose |
| --- | --- | --- | --- |
| `/proxy/` | Proxy port | Proxy port | Reverse proxy to backend (prefix stripped) |
| `/proxy` | Proxy port | Proxy port | `307` redirect to `/proxy/` |
| `/health` | Proxy port | Both ports | Liveness probe (`OK` or JSON when `Accept: application/json`) |
| `/ready` | Proxy port | Admin port | Readiness probe (backend TCP dial, `200` / `503`) |
| `/` | Proxy port | Admin port | Embedded GoProxy Dashboard UI |
| `/metrics` | Proxy port | Admin port | Prometheus text exposition format |
| `/metrics.json` | Proxy port | Admin port | JSON metrics snapshot (incl. `p50`/`p95`/`p99`) |
| `/requests.json` | Proxy port | Admin port | Recent request ring buffer (last 200 entries) |
| `/favicon.ico` | Proxy port | Both ports | Returns `204 No Content` |

---

## Testing

### Automated Test Suite
GoProxy includes unit and integration tests across `cache`, `metrics`, `proxy`, and `ratelimit`:

```bash
go vet ./...
go test -v ./...
```

On systems with CGO / GCC available, also run with the race detector:
```bash
go test -race ./...
```

The test suite covers:
- Cache TTL expiry, deep-copy isolation, `maxEntries` eviction, `Clear()` concurrency safety.
- Rate-limiter sliding window enforcement, `Retry-After`, concurrent first-access safety (`LoadOrStore`), idempotent `Close()`.
- Metrics counters, percentile calculations (`p50`/`p95`/`p99`), Prometheus output types, and ring-buffer wrap-around.
- Proxy `X-Cache` (`HIT`/`MISS`/`BYPASS`), `Age`, `X-Forwarded-Host`, `Authorization` bypass, `Cache-Control` (`no-store`, `s-maxage`, `max-age`, `max-age=0`), `Vary` headers (incl. `Vary: *`), `ETag` / `If-None-Match` (`304 Not Modified`), oversized body streaming without caching, `X-Request-Id` generation & sanitization, `slog` JSON output, `-trust-proxy` IP-spoofing protection, `5xx` error counting, and backend-down `502 Bad Gateway`.

### Quick Manual Verification
```bash
curl -i http://localhost:8080/health
curl -i http://localhost:8080/ready
curl -i http://localhost:8080/proxy/           # X-Cache: MISS
curl -i http://localhost:8080/proxy/           # X-Cache: HIT, Age: ...
curl -i -X POST http://localhost:8080/proxy/api/data  # X-Cache: BYPASS
curl -s http://localhost:8080/metrics.json
```

---

## Known Limitations
- **No TLS listener:** terminate HTTPS at a reverse proxy (Caddy/Nginx/ALB) in front of GoProxy.
- **In-memory single-process state:** cache, rate-limit counters, and metrics are not persisted across restarts or shared across replicas.
- **Single upstream backend:** no routing rules, load balancing, or circuit breaker.
- **Rate-limiter IP cap:** At `-max-rate-limit-ips`, the limiter evicts inactive IPs first, then the least recently active IP if needed. Eviction resets that IP's counter. Compare `rate_limit_tracked_ips` with `rate_limit_max_ips` in `/metrics.json` to see how close the limiter is to the cap.
- **Cache key is the URL plus `Vary` only:** `Range` requests are answered from the cached full body (issue #9).
- Streaming responses that may last longer than 30s need a larger `-write-timeout` or `-write-timeout=0`. The write timeout is an overall deadline, not a period of inactivity; flushing does not reset it. The setting applies to both proxy and admin listeners.
- **Entry-count cache limit:** memory is bounded by `-max-cache-entries`, not by bytes (issue #13).

---

## Project Structure
```text
.
├── main.go              # CLI flags, slog setup, split admin/proxy servers, graceful shutdown
├── cache/               # Thread-safe TTL cache with max-entry eviction & Vary index
├── metrics/             # Atomic counters, latency ring buffer, Prometheus & JSON handlers
├── proxy/               # Reverse proxy, Cache-Control/Vary/ETag, X-Request-Id, slog logging
├── ratelimit/           # Sliding-window per-IP rate limiter
├── ui/index.html        # Embedded XSS-safe observability dashboard
├── test_server.go       # Bundled test backend (-tags testserver)
├── Dockerfile           # Proxy container image
├── Dockerfile.backend   # Test backend container image
├── docker-compose.yml   # Local stack (backend + proxy + optional Prometheus)
├── prometheus.yml       # Sample Prometheus scrape config
└── run.bat / stop.bat / build.bat / test.bat
```

## Contributing

Contributions are welcome, including small ones.

- Start from the issues labelled [`good first issue`](https://github.com/Tuhin-SnapD/GoProxy/labels/good%20first%20issue). Each one names the file and function to change, why it matters, and the test that proves the fix. [`help wanted`](https://github.com/Tuhin-SnapD/GoProxy/labels/help%20wanted) issues need a design call as well as code.
- Comment on the issue before opening a PR, so two people do not solve the same thing.
- [CONTRIBUTING.md](CONTRIBUTING.md) has the dev setup, the conventions (standard library only, table tests, one issue per PR) and what CI runs.
- Found a security problem? Use the private reporting link in [SECURITY.md](SECURITY.md), not a public issue.

Roughly in order of size:

| Issue | Change | Size |
| --- | --- | --- |
| [#3](https://github.com/Tuhin-SnapD/GoProxy/issues/3) | Honour the response `Expires` header in `resolveCacheTTL` | small |
| [#4](https://github.com/Tuhin-SnapD/GoProxy/issues/4) | Add `rate_limit_per_min` and `cache_ttl_seconds` to `/metrics` | small |
| [#5](https://github.com/Tuhin-SnapD/GoProxy/issues/5) | `example_config.json` describes options the binary never reads | small |
| [#6](https://github.com/Tuhin-SnapD/GoProxy/issues/6) | Reject invalid flag values instead of silently coercing them | small |
| [#7](https://github.com/Tuhin-SnapD/GoProxy/issues/7) | Make Upgrade/WebSocket requests work through the proxy | medium |
| [#8](https://github.com/Tuhin-SnapD/GoProxy/issues/8) | Stop caching responses to requests that carry a `Cookie` | medium |
| [#11](https://github.com/Tuhin-SnapD/GoProxy/issues/11) | Keep the `Vary` index in step with cache eviction | medium |
| [#15](https://github.com/Tuhin-SnapD/GoProxy/issues/15) | Wire the rate-limit IP cap to a flag and to `/metrics` | small |

## Releasing

Go has no package registry: `pkg.go.dev` serves whatever a version tag points at, and
`go get github.com/Tuhin-SnapD/GoProxy@vX.Y.Z` resolves the same tag. A release is therefore a
tag, and the tag has to be right the first time, because a wrong one becomes the version people
download.

The convention is `vMAJOR.MINOR.PATCH`, tagged on `main`:

```sh
git tag v1.0.1
git push origin v1.0.1
```

Pushing the tag runs `.github/workflows/release.yml`, which:

1. checks the tag against the module path in `go.mod` — a `v2` or later tag must have a matching
   `/vN` suffix on the module path, and a `v0`/`v1` tag must not have one, so `v2.0.0` on
   `github.com/Tuhin-SnapD/GoProxy` fails instead of becoming a version `pkg.go.dev` will not serve;
2. builds, vets and tests the tree;
3. fetches the module from the tag in a throwaway module, which is the same path a consumer takes;
4. creates the GitHub release from the tag.

A push to `main` never releases. A tag that fails any of those steps creates no release, so the
version stays unpublished until a correct tag is pushed.

## License
[MIT](LICENSE)
