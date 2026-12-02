# Traffic-Lens Benchmarks

## Methodology & Test Environment

All benchmarks were executed on a single Windows workstation where the load generator (`k6`), Traffic-Lens, the WebSocket load client (`wsload`), and the `testbackend` processes **shared the same machine** over loopback (`127.0.0.1`).

| Property | Value |
|---|---|
| CPU | 13th Gen Intel(R) Core(TM) i5-1335U (10 physical cores, 12 logical processors) |
| RAM | 15.72 GB |
| OS | Microsoft Windows 11 Home Single Language (10.0.26200) |
| Go version | `go1.27.4 windows/amd64` |
| k6 version | `v2.4.0` |
| Execution mode | Native Windows binaries (`trafficlens.exe`, `testbackend.exe`) |
| Git base commit | `6b0fb46` (with uncommitted `bench/` scripts and results) |

### Measurement Protocol
- **Logging & controls**: `log_level: info` (successful proxied requests are not logged on the hot path); rate limiting disabled (`TRAFFICLENS_RATE_LIMIT_ENABLED=false`) except in Scenario 5; no dashboard browser tab open except Scenario 6 (`wsload` WebSocket clients).
- **Warm-up and steady-state window**: Every `k6` run executed a **15 s warm-up** followed by a **60 s measurement** window (`measure_*` metrics recorded only during the 60 s window).
- **Repetitions & statistics**: **3 runs** per configuration, reporting **median**, **min–max spread**, and **all 3 individual run values**. All medians below were verified by an independent Node script sorting the raw `bench/results/` JSON exports.
- **Connections**: HTTP keep-alive enabled (`noConnectionReuse: false`).
- **Zero-latency throughput backends**: For throughput scenarios (Scenarios 1, 5, 6, and 7), `testbackend` ran with **`0 ms` artificial latency** so benchmarks measure proxy overhead rather than backend sleep time.

---

## Scenario 1: Baseline (Direct vs Traffic-Lens)

32 VUs against 1 `0 ms` backend directly vs Traffic-Lens (`round_robin`) across 3 `0 ms` backends.

| Mode | RPS median (min–max) | RPS runs (1 / 2 / 3) | p50 ms median (min–max) | p50 runs | p95 ms median (min–max) | p95 runs | p99 ms median (min–max) | p99 runs | Error % |
|---|---:|---|---:|---|---:|---|---:|---|---:|
| Direct (1 backend, 0 ms) | 39,354.7 (37,843.0–45,959.6) | 37,843.0 / 39,354.7 / 45,959.6 | 0.569 (0.529–0.596) | 0.596 / 0.569 / 0.529 | 1.955 (1.645–2.010) | 2.010 / 1.955 / 1.645 | 3.392 (2.950–3.481) | 3.481 / 3.392 / 2.950 | 0.000% (0 / 0 / 0) |
| Traffic-Lens (`round_robin`, 3 backends) | 11,862.5 (11,483.6–12,430.0) | 12,430.0 / 11,483.6 / 11,862.5 | 2.326 (2.232–2.385) | 2.232 / 2.385 / 2.326 | 5.138 (4.891–5.371) | 4.891 / 5.371 / 5.138 | 6.493 (6.229–6.933) | 6.229 / 6.933 / 6.493 | 0.000% (0 / 0 / 0) |

- **Added proxy latency** (median proxy minus median direct): `p50 = +1.757 ms`, `p95 = +3.183 ms`, `p99 = +3.101 ms`.

### Baseline vs Overhead (0 WS Clients) Configuration Comparison
Scenario 1 (`11,862.5 req/s`) and Scenario 6 with `0` WebSocket clients (`15,964.9 req/s`) used **identical configurations**:
- **YAML config**: `bench/results/baseline/trafficlens.yaml` and `bench/results/overhead/trafficlens.yaml` are byte-for-byte identical (`round_robin`, `log_level: info`, `rate_limit.enabled: false`, same health-check intervals, same 3 `0 ms` backends on ports `19101`–`19103`).
- **k6 script & parameters**: identical (`bench/k6/baseline.js`, `VUS=32`, `15 s` warm-up + `60 s` measurement, HTTP keep-alive).
- **Event bus / dashboard**: both ran the event bus and WebSocket hub with `0` connected dashboard clients.

The only procedural difference was process reuse: Scenario 1 started `trafficlens.exe` once before the 3 direct runs (~228 s earlier) and reused that process across all 3 proxy runs, whereas Scenario 6 started a fresh `trafficlens.exe` process before each `ws=0` run and executed ~33 minutes later. Because the configurations and workloads were identical, **the 34.6% throughput difference (`11,862.5` vs `15,964.9 req/s`) cannot be explained by a configuration change**; without CPU-pinned profiling, it reflects host-level scheduling/thermal variance on a shared Windows laptop (notice direct runs on the same machine also swung 21.4% from `37,843` to `45,960 req/s`) and/or long-lived connection-pool state.

---

## Scenario 2: Algorithm Comparison (10 ms / 25 ms / 45 ms Backends)

24 VUs across 3 backends (`backend-1 = 10 ms`, `backend-2 = 25 ms`, `backend-3 = 45 ms`). `consistent_hash` hashed on `X-Client-Key` across 120 simulated keys.

| Algorithm | Weights | RPS median (min–max) | RPS runs (1 / 2 / 3) | p95 ms median (min–max) | p95 runs | p99 ms median (min–max) | p99 runs | Distribution (b1 / b2 / b3) |
|---|---|---:|---|---:|---|---:|---|---:|
| `round_robin` | 1:1:1 | 878.6 (877.6–879.2) | 877.6 / 878.6 / 879.2 | 46.00 (45.99–46.02) | 46.02 / 46.00 / 45.99 | 46.41 (46.36–46.43) | 46.43 / 46.41 / 46.36 | 33.3% / 33.3% / 33.3% |
| `weighted_round_robin` | 3:2:1 | 1,114.3 (1,112.6–1,119.0) | 1,119.0 / 1,112.6 / 1,114.3 | 45.83 (45.66–45.91) | 45.66 / 45.83 / 45.91 | 46.28 (46.16–46.34) | 46.16 / 46.34 / 46.28 | 50.0% / 33.3% / 16.7% |
| `least_connections` | 1:1:1 | 1,199.0 (1,198.6–1,200.3) | 1,198.6 / 1,199.0 / 1,200.3 | 46.15 (46.13–46.15) | 46.15 / 46.15 / 46.13 | 46.99 (46.96–47.03) | 47.03 / 46.97 / 46.99 | 60.1% / 25.5% / 14.5% |
| `consistent_hash` | 1:1:1 | 884.8 (884.5–885.5) | 884.5 / 885.5 / 884.8 | 46.17 (46.16–46.18) | 46.17 / 46.16 / 46.18 | 46.67 (46.67–46.70) | 46.70 / 46.67 / 46.67 | 31.7% / 38.3% / 30.0% |

Under heterogeneous latencies, `least_connections` shifted 60.1% of requests to the fastest `10 ms` backend and delivered **36.5% higher throughput** than `round_robin` (`1,199.0` vs `878.6 req/s`).

---

## Scenario 3: Failure & Recovery Under Load

**Test conditions**: constant arrival rate of **100 req/s**, **idempotent `GET` requests**, **one backend (`backend-2`) killed** 30 s into the 60 s measurement window and restarted 10 s later across 3 `0 ms` backends (`active.interval = 500ms`, `unhealthy_threshold = 2`, `healthy_threshold = 2`, `passive.max_failures = 2`, `cooldown = 5s`, `max_retries = 2`).

| Metric | Median (min–max) | Runs (1 / 2 / 3) |
|---|---:|---|
| Client-visible failed requests | 0 (0–0) | 0 / 0 / 0 |
| Client error rate | 0.000% (0.000–0.000%) | 0.000% / 0.000% / 0.000% |
| Time to mark killed backend `down` | 104.8 ms (84.2–175.0 ms) | 175.0 ms / 104.8 ms / 84.2 ms |
| Recovery time after restart | 922.4 ms (842.8–992.5 ms) | 842.8 ms / 992.5 ms / 922.4 ms |

---

## Scenario 4: Consistent-Hash Key Remapping

Measured over 10,000 distinct keys (`X-Key`) with 150 virtual nodes per backend when adding 1 backend (`N -> N+1`) and removing 1 backend (`N+1 -> N`) via `bench/tools/remap` (deterministic single-ring evaluation).

| Initial Backends (N) | Add 1 Remapped (N → N+1) | Remove 1 Remapped (N+1 → N) | Ideal `1/(N+1)` |
|---:|---:|---:|---:|
| 3 | 24.61% (2,461) | 24.94% (2,494) | 25.00% |
| 4 | 19.34% (1,934) | 20.07% (2,007) | 20.00% |
| 5 | 16.84% (1,684) | 16.95% (1,695) | 16.67% |
| 10 | 9.32% (932) | 8.13% (813) | 9.09% |

---

## Scenario 5: Per-Client Rate Limiting

Token bucket configured at `rate = 20 req/s`, `burst = 20`, `trusted_proxies = ["127.0.0.1"]`. Two clients ran concurrently for 60 s measurement (plus 15 s warm-up): a well-behaved client at `10 req/s` and an abusive client at `60 req/s`.

| Client Profile | `200 OK` median (min–max) | `200 OK` runs (1 / 2 / 3) | `429` median (min–max) | `429` runs | `429`s with `Retry-After` |
|---|---:|---|---:|---|---:|
| Well-behaved (`10 req/s`) | 601 (600–601) | 601 / 600 / 601 | 0 (0–0) | 0 / 0 / 0 | n/a |
| Abusive (`60 req/s`) | 1,220 (1,219–1,220) | 1,220 / 1,220 / 1,219 | 2,381 (2,381–2,381) | 2,381 / 2,381 / 2,381 | 2,381 (2,381 / 2,381 / 2,381) |

---

## Scenario 6: Event-Bus & WebSocket Telemetry Overhead

32 VUs against Traffic-Lens (`round_robin`, 3 `0 ms` backends) while `0`, `10`, or `100` WebSocket clients (`wsload`) subscribed to `/ws` on the same machine.

| WS Clients | RPS median (min–max) | RPS runs (1 / 2 / 3) | p50 ms median (min–max) | p50 runs | p95 ms median (min–max) | p95 runs | p99 ms median (min–max) | p99 runs | Dropped Events (sorted) |
|---:|---:|---|---:|---|---:|---|---:|---|---:|
| 0 | 15,964.9 (15,720.9–16,120.0) | 16,120.0 / 15,964.9 / 15,720.9 | 1.756 (1.723–1.771) | 1.723 / 1.756 / 1.771 | 3.798 (3.784–3.868) | 3.798 / 3.784 / 3.868 | 4.849 (4.708–4.898) | 4.898 / 4.708 / 4.849 | 0 (0 / 0 / 0) |
| 10 | 10,606.6 (10,329.9–10,770.9) | 10,770.9 / 10,329.9 / 10,606.6 | 2.624 (2.566–2.667) | 2.566 / 2.667 / 2.624 | 5.837 (5.768–6.042) | 5.768 / 6.042 / 5.837 | 7.344 (7.229–7.868) | 7.344 / 7.868 / 7.229 | 0 (0 / 0 / 0) |
| 100 | 3,825.7 (3,500.7–4,132.3) | 4,132.3 / 3,825.7 / 3,500.7 | 7.299 (6.644–7.926) | 6.644 / 7.299 / 7.926 | 17.834 (16.887–19.341) | 16.887 / 17.834 / 19.341 | 24.094 (22.857–26.994) | 22.857 / 24.094 / 26.994 | 8,771 (7,811 / 8,771 / 15,833) |

*(Run-order pairing for `dropped_events` was not persisted separately, so sorted values `min / median / max` are shown.)*

- **Shared-CPU & load-generator contention**: The `wsload` process ran on the **same 10-core / 12-thread CPU and loopback stack** as `k6`, Traffic-Lens, and the 3 `testbackend` processes, so part of the measured throughput reduction at 10 and 100 WebSocket clients comes from `wsload` client-side socket reads, goroutine scheduling, and loopback bandwidth contention rather than proxy cost alone.
- **Likely proxy-side cost (not separately profiled)**: On the Traffic-Lens side, broadcasting every request event involves JSON-marshaling each `Event`, acquiring the Hub's `RWMutex` across all connected clients, copying frames into per-client send channels, and scheduling 100 concurrent `writePump` goroutines writing TCP/WebSocket frames. Under 100 local consumers, bounded send queues (`128` frames per client) hit capacity and shed a median of `8,771` telemetry events without failing any HTTP proxy requests (`0.000%` HTTP error rate).

---

## Scenario 7: nginx Observation (NOT COMPARABLE)

**Not comparable to Traffic-Lens**: `nginx:alpine` ran inside Docker Desktop on Windows (a WSL2 Linux VM) forwarding requests across the Docker/WSL2 virtual network bridge to `host.docker.internal` where the native Windows `testbackend` processes listened, whereas Traffic-Lens ran natively on Windows loopback. Because the network path and virtualization boundary differ completely, these numbers are **not** a head-to-head comparison and are recorded solely as a standalone containerized measurement.

| Proxy | Execution Environment | RPS median (min–max) | RPS runs (1 / 2 / 3) | p50 ms median (min–max) | p50 runs | p95 ms median (min–max) | p95 runs | p99 ms median (min–max) | p99 runs | Error % |
|---|---|---:|---|---:|---|---:|---|---:|---|---:|
| `nginx:alpine` | Docker Desktop VM → `host.docker.internal` (not comparable) | 5,020.7 (4,934.3–5,079.8) | 4,934.3 / 5,020.7 / 5,079.8 | 5.991 (5.898–6.023) | 6.023 / 5.991 / 5.898 | 9.236 (9.157–9.604) | 9.604 / 9.236 / 9.157 | 11.734 (11.677–12.438) | 12.438 / 11.734 / 11.677 | 0.000% (0 / 0 / 0) |

---

## Measured Facts

- Sustained **11,862.5 req/s** median (**15,964.9 req/s** in the isolated 0-WS run) on a single 10-core Windows laptop with **1.757 ms** median added `p50` latency and **0.000%** errors across 3×60 s runs (shared-host loopback).
- Improved throughput by **36.5%** (**1,199.0** vs **878.6 req/s**) under heterogeneous backend latencies (`10/25/45 ms`) using atomic `least_connections` routing over `round_robin`.
- Achieved **0 client-visible failed requests** across 3 failover runs at **100 req/s** (idempotent `GET`) when killing a backend mid-load, detecting failure in **104.8 ms** median and restoring traffic in **922.4 ms** median after restart.
- Remapped **19.34% / 20.07%** of 10,000 keys on 4↔5 node scaling with 150-vnode consistent hashing (vs **20.00%** theoretical `1/N` ideal).
- Isolated abusive client traffic (`60 req/s` vs `20 req/s` limit) with **2,381** `429` responses (100% including `Retry-After`) while a concurrent `10 req/s` client experienced **0** `429`s (`601/601` `200 OK`).
- Bounded non-blocking WebSocket event bus handled **10** concurrent local dashboard clients at **10,606.6 req/s** with **0** dropped events and **0.000%** proxy request errors, shedding **8,771** telemetry events under **100** local WebSocket clients without dropping HTTP traffic.
