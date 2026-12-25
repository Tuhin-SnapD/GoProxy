# GoProxy – reverse proxy with caching, rate limiting, and observability

[![CI](https://github.com/Tuhin-SnapD/GoProxy/actions/workflows/central-ci.yml/badge.svg)](https://github.com/Tuhin-SnapD/GoProxy/actions/workflows/central-ci.yml)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.21%2B-00ADD8.svg)](go.mod)

GoProxy is a zero-dependency Go reverse proxy with RFC-aware response caching, sliding-window per-IP rate limiting, Prometheus and JSON observability, structured logging (`log/slog`), request correlation IDs (`X-Request-Id`), an embedded dashboard UI, and automated unit/integration tests.

![GoProxy Dashboard](./landing.png)

> **Scope:** GoProxy is a single-process reverse proxy designed for learning, local development, internal services, and lightweight edge deployments. It serves plain HTTP (terminate TLS in front of it with Caddy, Nginx, or a load balancer), stores cache/rate-limit state in memory, and routes to a single upstream backend.

---

## Key Features

### Caching (`cache/`, `proxy/`)
- Caches `200 OK` responses to `GET` requests (configurable max TTL and entry cap).
- Honors upstream **`Cache-Control`** directives: `s-maxage` (takes precedence for shared caches), `max-age` (clamped to `-cache-ttl`), `no-store`, `no-cache`, `private`, and responses containing `Set-Cookie`.
- Respects request **`Authorization`** and **`Cache-Control: no-store` / `no-cache`** by bypassing cache.
- Full **`Vary`** header support (separate cache entries per canonicalized header combination; `Vary: *` is never cached).
- Conditional **`ETag` / `If-None-Match`** handling returning `304 Not Modified` on cache hits (including weak `W/` tags).
- Deep-copies cached headers and bodies to prevent concurrent mutation races.
- Strips RFC 9110 hop-by-hop headers when replaying cached responses.
- Bounds memory with **`-max-cache-entries`** (expired-first eviction) and **`-max-cache-body-bytes`** (streams oversized responses without buffering them).
- Emits **`X-Cache`** (`HIT`, `MISS`, or `BYPASS`) and **`Age`** headers.

### Protection & Security
- Sliding-window per-IP rate limiting with `Retry-After` headers on `429 Too Many Requests` and a bounded tracked-IP map (`DefaultMaxIPs = 50,000`, inactive-first eviction).
- Safe client IP extraction: ignores `X-Forwarded-For` and `X-Real-IP` unless **`-trust-proxy`** is explicitly enabled (prevents header-spoofing bypass).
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
- **JSON metrics** at `/metrics.json` and **recent request ring buffer** (last 200 requests) at `/requests.json`.
- **Health & readiness probes:** `/health` (returns `OK` or JSON with `Accept: application/json`) and `/ready` (TCP reachability probe to backend).
- **Multi-View Embedded Dashboard:** Dark/light theme toggle, clean server-backed SPA routes (`/`, `/dashboard/logs`, `/dashboard/metrics`, `/dashboard/health`), interactive per-request latency area chart with hover tooltips, traffic breakdown bars, searchable/filterable Request Logs Explorer with JSON export and copyable `Request ID`, structured Metrics Explorer (`Table` / `Prometheus` / `JSON` views), Health & Readiness Console with live RTT probes, and full HTML escaping to prevent XSS.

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

### Docker Compose (Full Stack + Prometheus)
```bash
docker compose up -d --build
```
Starts the test backend (`:8081`), GoProxy (`:8080`), and Prometheus (`:9090`, scraping `proxy:8080/metrics` every 5s via [prometheus.yml](prometheus.yml)).

Stop the stack:
```bash
docker compose down
```

### Build & Run Manually
```bash
go build -o goproxy .
go build -tags testserver -o test_server test_server.go

./test_server                                # terminal 1 (listens on :8081)
./goproxy -backend http://localhost:8081     # terminal 2 (serves on :8080)
```

---

## CLI Flags

| Flag | Type | Default | Description |
| --- | --- | --- | --- |
| `-port` | `string` | `"8080"` | Port for proxy traffic (and admin endpoints if `-admin-port` is unset) |
| `-admin-port` | `string` | `""` | Optional separate port for `/`, `/metrics`, `/metrics.json`, `/requests.json`, and `/ready` |
| `-backend` | `string` | `"http://localhost:8081"` | Backend base URL (must include scheme and host) |
| `-rate-limit` | `int` | `100` | Max requests per client IP per minute |
| `-cache-ttl` | `duration` | `5m` | Maximum TTL for cached `GET` responses |
| `-max-cache-entries` | `int` | `10000` | Maximum number of cached entries before eviction |
| `-max-cache-body-bytes` | `int` | `5242880` (5 MiB) | Maximum response body size buffered for caching |
| `-trust-proxy` | `bool` | `false` | Trust `X-Forwarded-For` / `X-Real-IP` headers for client IP |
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
| `/` | Proxy port | Admin port | Embedded Dashboard — Overview |
| `/dashboard/logs` (alias `/logs`) | Proxy port | Admin port | Embedded Dashboard — Request Logs Explorer |
| `/dashboard/metrics` | Proxy port | Admin port | Embedded Dashboard — Metrics Explorer (`Table` / `Prometheus` / `JSON`) |
| `/dashboard/health` | Proxy port | Admin port | Embedded Dashboard — Health & Readiness Console |
| `/metrics` | Proxy port | Admin port | Raw Prometheus text exposition format |
| `/metrics.json` | Proxy port | Admin port | Raw JSON metrics snapshot (incl. `p50`/`p95`/`p99`) |
| `/requests.json` | Proxy port | Admin port | Raw recent request ring buffer (last 200 entries) |
| `/favicon.ico` | Proxy port | Both ports | Returns `204 No Content` |

---

## Testing

### Automated Test Suite
GoProxy includes unit and integration tests across `cache`, `metrics`, `proxy`, and `ratelimit`:

```bash
make test         # runs go vet ./... && go test -v ./...
# or directly:
go vet ./...
go test -v ./...
```

On systems with CGO / GCC available, also run with the race detector:
```bash
go test -race ./...
```

The test suite covers:
- Cache TTL expiry, deep-copy isolation, `maxEntries` eviction, `Clear()` concurrency safety.
- Rate-limiter sliding window enforcement, `Retry-After`, concurrent first-access safety (`LoadOrStore`), `maxIPs` cap eviction, idempotent `Close()`.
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

---

## Project Structure
```text
.
├── main.go              # CLI flags, slog setup, split admin/proxy servers, SPA routes, graceful shutdown
├── cache/               # Thread-safe TTL cache with max-entry eviction & Vary index (+ tests)
├── metrics/             # Atomic counters, latency ring buffer, Prometheus & JSON handlers (+ tests)
├── proxy/               # Reverse proxy, Cache-Control/Vary/ETag, X-Request-Id, slog logging (+ tests)
├── ratelimit/           # Sliding-window per-IP rate limiter with max-IP cap (+ tests)
├── ui/index.html        # Multi-view XSS-safe observability dashboard
├── test_server.go       # Bundled test backend (-tags testserver)
├── Dockerfile           # Hardened non-root multi-stage proxy image
├── Dockerfile.backend   # Test backend container image
├── docker-compose.yml   # Local stack (backend + proxy + Prometheus)
├── prometheus.yml       # Prometheus scrape config targeting proxy:8080/metrics
├── Makefile             # build, vet, test, test-race, smoke, docker-up/down
├── example_config.json  # Reference config schema (runtime currently uses CLI flags)
└── run.bat / stop.bat / build.bat / test.bat
```

## License
[MIT](LICENSE)
