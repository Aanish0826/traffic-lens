# Traffic-Lens Architecture

Traffic-Lens is a single-binary L7 HTTP reverse proxy and load balancer in Go paired with a real-time React telemetry dashboard. Every subsystem is constructed with explicit dependency injection in `cmd/trafficlens/main.go` with no global mutable state.

## Components

- **Configuration (`internal/config`)**: Loads defaults, unmarshals YAML (`--config` / `TRAFFICLENS_CONFIG`), applies `TRAFFICLENS_*` environment overrides, and validates timeouts, algorithms, CIDR `trusted_proxies`, and backend URLs before any listeners start.
- **Backend Pool (`internal/pool`)**: Thread-safe `Registry` (`sync.RWMutex` preserving insertion order) storing `Backend` instances. Each `Backend` tracks `healthy`, `draining`, `drained`, or `down` state, atomic `ActiveConns` (`atomic.Int64`), a 256-sample bounded circular latency window (`Avg`, `P50`, `P95`), and a 5-second sliding-window RPS bucket tracker.
- **Load-Balancing Strategies (`internal/balancer`)**:
  - `Strategy` interface: `Next(req *http.Request) (*pool.Backend, error)`.
  - `RoundRobin`: lock-free `atomic.Uint64` index over healthy backends.
  - `WeightedRoundRobin`: Nginx-style smooth weighted round-robin (`currentWeight += effectiveWeight`, pick max, `currentWeight -= totalWeight`).
  - `LeastConnections`: scans healthy backends using atomic `ActiveConns()` with an atomic rotating start offset for even tie-breaking.
  - `ConsistentHash`: SHA-256 ring with 150 configurable virtual nodes per backend, keyed on a configurable header or client IP; rebuilds cleanly whenever the healthy backend set changes.
  - `Switcher`: atomic pointer (`atomic.Pointer`) wrapping the active strategy so algorithms switch at runtime without restarting or blocking requests.
- **Rate Limiter (`internal/ratelimit`)**: Per-client IP token bucket (`rate`, `burst`) backed by a map + `container/list` LRU bounded at `max_buckets` and pruned on `idle_ttl` by a background goroutine. Honors `X-Forwarded-For` strictly when the immediate peer IP matches `trusted_proxies`.
- **Reverse Proxy (`internal/proxy`)**: Built on a shared `httputil.ReverseProxy` and tuned `http.Transport`. Propagates request timeouts via `context.WithTimeout`, preserves/appends `X-Forwarded-For`, buffers retryable bodies (up to 10 MiB), retries failed idempotent methods (`GET`, `HEAD`, `PUT`, `DELETE`, `OPTIONS`, `TRACE`) onto another healthy backend, and excludes `draining`, `drained`, and `down` backends from both initial and retry selection.
- **Health Checks (`internal/health`)**:
  - `ActiveChecker`: periodic concurrent HTTP `GET` probes to a configurable path with `unhealthy_threshold` and `healthy_threshold`. Never overrides `draining` or `drained`.
  - `PassiveChecker`: tracks consecutive upstream transport failures per backend, ejecting to `down` after `max_failures` and restoring in half-open mode after `cooldown`.
- **Event Bus & WebSocket Hub (`internal/events`)**:
  - `Bus`: bounded ingress (`2048`) and per-subscriber (`256`) channels using non-blocking `select` so slow consumers drop telemetry events rather than blocking proxy requests.
  - `Hub`: subscribes to `Bus`, enforces same-origin / allowlist WebSocket `Origin` checks, strips internal backend URLs from public snapshots, sends an initial snapshot on connect plus 500 ms telemetry ticks, and drops frames for slow WebSocket clients via bounded `128`-frame queues.
- **Admin API & Metrics (`internal/admin`, `internal/metrics`)**:
  - Dedicated listener (default `127.0.0.1:8081`).
  - Public read-only endpoints (`/api/state`, `/api/backends`, `/ws`, `/metrics`, optional SPA `/`) redact backend URLs unless a valid `Authorization: Bearer <key>` is provided.
  - Mutating endpoints require `Authorization: Bearer <key>` verified with `crypto/subtle.ConstantTimeCompare`.
  - `Metrics` owns an isolated `*prometheus.Registry` exposing `requests_total{backend,status}`, `request_duration_seconds{backend}`, `active_connections{backend}`, `backend_up{backend}`, `rate_limited_total`, `no_healthy_backend_total`, `event_bus_dropped_total`, `websocket_clients`, and `retries_total`.
- **Dashboard (`dashboard/`)**: React + Vite + TypeScript SPA featuring a `ResizeObserver`-scaled `<canvas>` request-flow visualizer, per-backend cards, View-Only / `sessionStorage`-backed Admin unlock mode, runtime algorithm switcher, and exponential-backoff WebSocket reconnection.

## Request Lifecycle

1. Client sends HTTP request to `listen_addr` (`:8080`).
2. `proxy.Handler.ServeHTTP` assigns an `X-Request-Id` and wraps `http.ResponseWriter` to capture the final status code.
3. If `rate_limit.enabled` is true, `Limiter.Allow(r)` checks the client IP token bucket before backend selection. If empty, it responds `429 Too Many Requests` with `Retry-After`, logs at `Info`, increments `rate_limited_total`, and publishes a `rate_limited` event.
4. `Handler` attaches `request_timeout` to `r.Context()` and selects an untried `healthy` backend via `Switcher.Next(req)`. If none exists, it returns `503 Service Unavailable` and increments `no_healthy_backend_total`.
5. For the selected backend, `IncActiveConns()` runs, `Rewrite` sets the target URL and `X-Forwarded-For`, and `httputil.ReverseProxy` executes the upstream round trip.
6. In `defer` of each attempt: `DecActiveConns()`, `RecordLatency`, and `RecordRequest` run.
   - On success: `PassiveChecker.RecordSuccess` and `Metrics.ObserveRequest` run.
   - On upstream transport error (when client context is not canceled): `PassiveChecker.RecordFailure` runs; if the method is idempotent (or `retry_non_idempotent: true`) and retries remain, `ErrorHandler` suppresses writing and the loop picks another untried `healthy` backend.
7. On return from `ServeHTTP`, a non-blocking `request` event is published to `Bus`, and `slog` logs at `Debug` for `<400` responses or `Info`/`Warn` for `>=400` responses.

## Event Flow & Backpressure

1. `proxy.Handler`, `health` checkers, and `admin.Handler` call `Bus.Publish(ev)` (non-blocking `select` into a `2048`-slot channel).
2. `Bus.Run` fans events out to each subscriber channel (`256` slots), dropping on full buffers and incrementing `Bus.Dropped()`.
3. `Hub.Run` serializes events (and 500 ms sanitized pool snapshots) and pushes frames into each connected WebSocket client's `128`-slot `send` channel; slow clients have frames dropped rather than stalling `Hub.Run` or the proxy.
4. Every WebSocket client runs separate `readPump` and `writePump` goroutines with ping/pong deadlines so dead sockets close cleanly.

## Graceful Draining & Shutdown Order

### Async Drain-then-Remove (`DELETE /api/backends/{id}`)
1. Handler immediately marks the backend `draining` (emitting `backend_state`), launches a cancellable background drain goroutine bound to the server worker context, and returns `202 Accepted`. Duplicate `DELETE` calls are idempotent.
2. While `draining`, the backend is excluded from initial and retry selection, and `ActiveChecker` leaves its state untouched.
3. Once `ActiveConns() == 0`, the worker transitions the backend `draining -> drained`, removes it from the `Registry` (`drained -> removed`), and emits each state change. If `drain_timeout` expires first, a warning is logged and the backend is forcibly removed. Calling `POST /api/backends/{id}/activate` cancels the background drain/remove task and restores `healthy`.

### Process Shutdown (`SIGINT` / `SIGTERM`)
1. `proxySrv.Shutdown(10s)` stops accepting new proxy connections and waits for active in-flight HTTP requests to complete.
2. `cancelWorkers()` cancels health checkers, rate-limiter TTL eviction, and pending drain goroutines; `adminHandler.Wait()` waits for drain workers to exit.
3. `cancelBus()` signals `Bus.Run` to drain remaining buffered events via `drainRemaining()`, and `bus.WaitFlush()` waits until fan-out completes.
4. `cancelHub()` closes active WebSocket clients cleanly (`hub.WaitClosed()`), followed by `adminSrv.Shutdown(10s)`.
