# Traffic-Lens

[![CI](https://github.com/Aanish0826/traffic-lens/actions/workflows/ci.yml/badge.svg)](https://github.com/Aanish0826/traffic-lens/actions/workflows/ci.yml)

**An L7 HTTP reverse proxy and load balancer in Go paired with a real-time React telemetry dashboard.**

Traffic-Lens routes HTTP traffic across upstream backends using runtime-switchable balancing strategies (round-robin, smooth weighted round-robin, atomic least-connections, and virtual-node consistent hashing), protects backends with active and passive health checks plus safe idempotent retries, enforces per-client token-bucket rate limits, and streams live request and health telemetry over a bounded WebSocket hub to an animated React dashboard.

---

## Live Dashboard Preview

> **To be added:** animated demo GIF (`docs/demo.gif`) and dashboard screenshot (`docs/dashboard.png`).

- Demo GIF placeholder: `![Traffic-Lens Live Routing Demo](docs/demo.gif)`
- Dashboard screenshot placeholder: `![Traffic-Lens Dashboard](docs/dashboard.png)`

---

## Architecture

```mermaid
flowchart LR
    C[HTTP Clients] -->|"Port 8080"| RL[Rate Limiter<br/>Token Bucket + LRU]
    RL -->|"429 + Retry-After"| C
    RL -->|"Allowed"| PX[Reverse Proxy<br/>httputil + Retries]
    PX -->|"Next(req)"| SW[Strategy Switcher<br/>RR / WRR / LC / CH]
    SW --> PL[(Backend Pool<br/>State, Conns, Latency, RPS)]
    PX --> B1[Backend 1]
    PX --> B2[Backend 2]
    PX --> B3[Backend 3]
    HC[Active & Passive<br/>Health Checkers] --> PL
    PX -->|"Non-blocking Publish"| EB[Bounded Event Bus]
    HC -->|"State Changes"| EB
    AD[Admin API :8081<br/>Bearer Auth + Async Drain] --> PL
    AD --> SW
    AD --> EB
    EB -->|"Drop on Slow Consumer"| WS[WebSocket Hub /ws]
    WS --> UI[React Dashboard<br/>Canvas Flow + Controls]
    PX --> MX[Prometheus /metrics]
```

See [docs/architecture.md](docs/architecture.md) for the request lifecycle, event bus backpressure, async drain-then-remove flow, and shutdown order.

---

## Quick Start

1. **Configure the admin key**:
   ```bash
   cp .env.example .env
   ```
   Edit `.env` and set a strong `TRAFFICLENS_ADMIN_KEY` (Docker Compose fails fast if it is unset).

2. **Start Traffic-Lens and 3 test backends**:
   ```bash
   docker compose --env-file .env -f deploy/docker-compose.yml up --build
   ```
   To include the internal `loadgen` demo traffic generator (no exposed ports):
   ```bash
   docker compose --env-file .env -f deploy/docker-compose.yml --profile demo up --build
   ```

3. **Access the endpoints**:
   - **Reverse Proxy**: `http://localhost:8080`
   - **Live Dashboard (View-Only by default; unlock with `TRAFFICLENS_ADMIN_KEY`)**: `http://127.0.0.1:8081`
   - **Prometheus Metrics**: `http://127.0.0.1:8081/metrics`

---

## Configuration Reference

All settings load from YAML (`--config` / `TRAFFICLENS_CONFIG`) with `TRAFFICLENS_*` environment overrides:

| YAML Key | Env Override | Default | Description |
|---|---|---|---|
| `listen_addr` | `TRAFFICLENS_LISTEN_ADDR` | `:8080` | Proxy HTTP listen address |
| `admin_addr` | `TRAFFICLENS_ADMIN_ADDR` | `127.0.0.1:8081` | Admin API, `/ws`, `/metrics`, and SPA address |
| `admin_key` | `TRAFFICLENS_ADMIN_KEY` | `""` | Required Bearer token for mutations (unless `--insecure-dev`) |
| `ws_allowed_origins` | `TRAFFICLENS_WS_ALLOWED_ORIGINS` | `[]` | Extra allowed WebSocket `Origin` values (comma-separated) |
| `algorithm` | `TRAFFICLENS_ALGORITHM` | `round_robin` | `round_robin`, `weighted_round_robin`, `least_connections`, `consistent_hash` |
| `log_level` | `TRAFFICLENS_LOG_LEVEL` | `info` | `slog` JSON level: `debug`, `info`, `warn`, `error` |
| `request_timeout` | `TRAFFICLENS_REQUEST_TIMEOUT` | `10s` | Per-request proxy deadline |
| `dial_timeout` | `TRAFFICLENS_DIAL_TIMEOUT` | `2s` | Upstream TCP dial timeout |
| `drain_timeout` | `TRAFFICLENS_DRAIN_TIMEOUT` | `30s` | Max wait before forced removal during `DELETE` |
| `consistent_hash.header` | `TRAFFICLENS_HASH_HEADER` | `""` | Header to hash on (empty falls back to client IP) |
| `consistent_hash.virtual_nodes` | — | `150` | Virtual nodes per backend on the hash ring |
| `health_check.active.enabled` | `TRAFFICLENS_ACTIVE_HEALTH_ENABLED` | `true` | Enable periodic HTTP probes (`path: /health`, `interval: 5s`, `timeout: 2s`, `unhealthy_threshold: 3`, `healthy_threshold: 2`) |
| `health_check.passive.enabled` | `TRAFFICLENS_PASSIVE_HEALTH_ENABLED` | `true` | Enable failure circuit ejection (`max_failures: 3`, `cooldown: 10s`) |
| `retry.max_retries` | `TRAFFICLENS_MAX_RETRIES` | `2` | Retries on another healthy backend (`retry_non_idempotent: false`) |
| `rate_limit.enabled` | `TRAFFICLENS_RATE_LIMIT_ENABLED` | `false` | Enable token bucket (`rate: 100`, `burst: 200`, `idle_ttl: 5m`, `max_buckets: 10000`, `trusted_proxies: []`) |
| `backends` | `TRAFFICLENS_BACKENDS` | `[]` | Backend list (`id=url@weight,...` in env) |

---

## Admin API Reference

| Method & Path | Auth | Behavior |
|---|---|---|
| `GET /api/state` | Public read-only | Snapshot of algorithm, dropped counters, auth flags, and backend stats (**backend URLs redacted without valid Bearer key**) |
| `GET /api/backends` | Public read-only | Backend list and stats (**backend URLs redacted without valid Bearer key**) |
| `GET /ws` | Public read-only | WebSocket event + snapshot stream (same-origin or allowlist `Origin`; **backend URLs always stripped**) |
| `GET /metrics` | Public read-only | Prometheus metrics (`backend` and `status` labels only) |
| `POST /api/backends` | `Authorization: Bearer <key>` | Add backend (`{id, url, weight}`) |
| `DELETE /api/backends/{id}` | `Authorization: Bearer <key>` | Returns `202 Accepted`; asynchronously drains (`draining -> drained -> removed`) up to `drain_timeout` |
| `POST\|PUT /api/backends/{id}/weight` | `Authorization: Bearer <key>` | Update backend routing weight (`{weight}`) |
| `POST /api/backends/{id}/drain` | `Authorization: Bearer <key>` | Stop new traffic and transition `draining -> drained` when in-flight requests finish |
| `POST /api/backends/{id}/activate` | `Authorization: Bearer <key>` | Cancel any active drain/remove and restore backend to `healthy` |
| `POST /api/algorithm` | `Authorization: Bearer <key>` | Switch balancing algorithm at runtime with no restart |

---

## Benchmark Summary

Measured natively on Windows 11 (`13th Gen Intel(R) Core(TM) i5-1335U`, 10 cores / 12 logical processors, 15.72 GB RAM, `go1.27.4`, `k6 v2.4.0`). **Methodology caveats:** the `k6` load generator, Traffic-Lens, `wsload`, and `testbackend` processes all shared one machine over loopback (`127.0.0.1`); every run executed a 15 s warm-up + 60 s measurement window across 3 runs (median and min–max spread reported); throughput scenarios used `0 ms` backends so benchmarks measure proxy overhead. See [docs/benchmarks.md](docs/benchmarks.md) for all per-run values and configuration details.

| Scenario | Result (Median, 3 runs) | Spread (Min–Max) | Notes |
|---|---|---|---|
| **Baseline: Direct (1 × 0 ms)** | `39,354.7 req/s`, `p50 0.569 ms` | `37,843.0–45,959.6 req/s` | 32 VUs, keep-alive, `0.000%` errors |
| **Baseline: Traffic-Lens (`round_robin`, 3 × 0 ms)** | `11,862.5 req/s`, `p50 2.326 ms` | `11,483.6–12,430.0 req/s` | Added `p50`: `+1.757 ms` (`p95 +3.183 ms`, `p99 +3.101 ms`) |
| **Algorithms (`10/25/45 ms`, 24 VUs): `round_robin`** | `878.6 req/s`, `p95 46.00 ms` | `877.6–879.2 req/s` | `33.3% / 33.3% / 33.3%` split |
| **Algorithms: `weighted_round_robin` (`3:2:1`)** | `1,114.3 req/s`, `p95 45.83 ms` | `1,112.6–1,119.0 req/s` | `50.0% / 33.3% / 16.7%` split |
| **Algorithms: `least_connections`** | `1,199.0 req/s`, `p95 46.15 ms` | `1,198.6–1,200.3 req/s` | `60.1% / 25.5% / 14.5%` split (**+36.5%** vs `round_robin`) |
| **Algorithms: `consistent_hash` (`X-Client-Key`)** | `884.8 req/s`, `p95 46.17 ms` | `884.5–885.5 req/s` | `31.7% / 38.3% / 30.0%` across 120 keys |
| **Failover (`100 req/s`, idempotent `GET`, kill 1)** | `0` failed reqs, `104.8 ms` down, `922.4 ms` recovery | `0–0` failed, `84.2–175.0 ms` down | `0.000%` client error rate |
| **Consistent-Hash Remap (`4 <-> 5`, 10k keys)** | `19.34%` add / `20.07%` remove | — | `150` vnodes vs `20.00%` ideal `1/N` |
| **Rate Limiting (`rate=20/s`, `burst=20`)** | Good: `601` 200s / `0` 429s | Abusive: `1,220` 200s / `2,381` 429s | `100%` of 429s included `Retry-After` |
| **Event-Bus Overhead (`0 / 10 / 100` WS clients)** | `15,964.9` / `10,606.6` / `3,825.7 req/s` | `0` / `0` / `8,771` dropped events | `0.000%` HTTP errors; `wsload` shared the same CPU |

---

## Design Decisions

- **Why Go**: `net/http` and `httputil.ReverseProxy` provide mature HTTP/1.1 & HTTP/2 connection pooling, `context.Context` cancellation propagation, and lightweight goroutines for concurrent health probes and WebSocket pumps without external runtime dependencies.
- **Active + Passive Health Checks**: Passive checks react within milliseconds to live proxy connection errors (`104.8 ms` median ejection in the failover test), while active probes detect recovery (`922.4 ms` median) and catch dead backends even when no client traffic is hitting them.
- **Consistent Hashing with Virtual Nodes**: `150` SHA-256 virtual nodes per backend keep ring distribution balanced and bound key remapping close to `1/N` (`19.34%` / `20.07%` at `N=4 <-> 5`) during scaling or failover.
- **Idempotent-Only Retries by Default**: Only `GET`, `HEAD`, `PUT`, `DELETE`, `OPTIONS`, and `TRACE` retry onto another healthy backend (`POST`/`PATCH` are excluded unless `retry_non_idempotent: true`) to avoid duplicating non-idempotent side effects; request bodies up to 10 MiB are buffered for replay.
- **Bounded Event Bus Dropping Slow Consumers**: `Bus.Publish` and `Hub.broadcastEvent` use non-blocking `select` sends into bounded channels (`2048` ingress, `256` subscriber, `128` per-WS client), shedding telemetry events under pressure (`8,771` dropped at 100 WS clients) instead of stalling proxy request latency.
- **Async Drain-then-Remove**: `DELETE /api/backends/{id}` immediately stops new routing (`draining`), returns `202 Accepted`, lets in-flight requests finish (`drained`) before removal (`removed`), and supports re-activation cancellation or `drain_timeout` forced cleanup.
- **Fail-Closed Admin Auth & View-Only Public Dashboard**: Startup refuses an empty `TRAFFICLENS_ADMIN_KEY` without `--insecure-dev`, binds admin to `127.0.0.1:8081` by default, checks Bearer keys in constant time (`subtle.ConstantTimeCompare`), redacts backend URLs from unauthenticated responses, and locks dashboard controls into View-Only mode until an operator unlocks with a key kept in `sessionStorage`.

---

## Limitations and What I Would Do Next

- **WebSocket Fan-Out Cost**: At `100` concurrent WebSocket clients, median throughput dropped from `15,964.9` to `3,825.7 req/s` (`p99` rose to `24.094 ms`). Part of that drop is `wsload` sharing the same 10-core CPU and loopback stack, while on the proxy side every request still marshals JSON and fans out to 100 goroutines. **Next:** batch or sample high-RPS request events at the hub (e.g., 50 ms frame coalescing or configurable sampling rate) so proxy telemetry cost stays flat as dashboard viewers scale.
- **Failure Test Scope**: The `0`-error failover benchmark tested `100 req/s` of idempotent `GET` requests with one backend killed; `POST` traffic without `retry_non_idempotent` or abrupt mid-body resets after response headers are flushed cannot be safely retried.
- **No Built-in TLS Termination**: Traffic-Lens speaks plain HTTP on `:8080` and `:8081` and assumes Caddy, Envoy, or a cloud edge terminates TLS in production (see [docs/deploy.md](docs/deploy.md)).
- **Single-Node Only**: Rate-limit buckets, health state, and connection counts live in one process's memory rather than being shared across multiple proxy replicas.
- **No Native Linux `nginx` Head-to-Head**: `nginx:alpine` was observed only inside a Docker Desktop WSL2 VM bridging to `host.docker.internal`, which is not comparable to native Windows loopback; a next step is running both proxies natively on Linux with dedicated load-generator and SUT hosts.

---

## Testing & Benchmarks

```bash
# Formatting, static analysis, and unit/integration tests with race detector (requires CGO / Linux or Docker)
gofmt -l .
go vet ./...
go test -race -count=1 ./...

# Dashboard typecheck and production build
cd dashboard && npm ci && npm run build

# Run the native Windows benchmark suite (requires k6)
.\bench\run-benchmarks.ps1 -Scenario all
```

---

## Repository Layout

```text
traffic-lens/
├── cmd/trafficlens/        # Binary entrypoint, startup auth check, graceful shutdown
├── internal/
│   ├── admin/              # Authenticated control API, async draining, /metrics & SPA serving
│   ├── balancer/           # Strategy interface, RR, WRR, LC, Consistent Hash, Switcher
│   ├── config/             # YAML + TRAFFICLENS_* env loading and validation
│   ├── events/             # Bounded non-blocking event bus and Origin-checked WebSocket hub
│   ├── health/             # Active HTTP probes and passive failure/cooldown ejection
│   ├── metrics/            # Isolated Prometheus registry and low-cardinality collectors
│   ├── pool/               # Thread-safe backend registry, states, active conns, latency/RPS
│   ├── proxy/              # httputil.ReverseProxy handler, retries, rate limiting, slog logging
│   └── ratelimit/          # Per-client IP token bucket with LRU max_buckets & idle TTL eviction
├── dashboard/              # React + Vite + TypeScript live canvas & control UI
├── testbackend/            # Configurable fake backend (--port, --latency, --error-rate, --hang, --id)
├── deploy/                 # docker-compose.yml (including demo loadgen profile) & trafficlens.yaml
├── bench/                  # k6 scripts, Go tools (remap, wsload), PowerShell runner, raw results
├── docs/                   # architecture.md, benchmarks.md, deploy.md
└── .github/workflows/      # ci.yml (Go vet/lint/race/coverage, dashboard build, Docker build)
```

---

## License

Released under the [MIT License](LICENSE). Copyright (c) 2026 Aanish0826.
