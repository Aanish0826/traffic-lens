# Traffic-Lens Benchmark Summary

Generated: 2026-12-02T14:55:00+05:30
Warmup: 15s | Measurement: 60s | Runs: 3 | Keep-alive: enabled
All medians independently verified by sorting the 3 per-run raw JSON values.

## Scenario 1: Baseline (0 ms backends, 32 VUs)
| Mode | RPS median (min–max) | RPS runs (1 / 2 / 3) | p50 ms median (min–max) | p50 runs | p95 ms median (min–max) | p95 runs | p99 ms median (min–max) | p99 runs | Error % |
|---|---:|---|---:|---|---:|---|---:|---|---:|
| Direct (1 backend) | 39,354.7 (37,843.0–45,959.6) | 37,843.0 / 39,354.7 / 45,959.6 | 0.569 (0.529–0.596) | 0.596 / 0.569 / 0.529 | 1.955 (1.645–2.010) | 2.010 / 1.955 / 1.645 | 3.392 (2.950–3.481) | 3.481 / 3.392 / 2.950 | 0.000% (0 / 0 / 0) |
| Traffic-Lens (`round_robin`, 3 backends) | 11,862.5 (11,483.6–12,430.0) | 12,430.0 / 11,483.6 / 11,862.5 | 2.326 (2.232–2.385) | 2.232 / 2.385 / 2.326 | 5.138 (4.891–5.371) | 4.891 / 5.371 / 5.138 | 6.493 (6.229–6.933) | 6.229 / 6.933 / 6.493 | 0.000% (0 / 0 / 0) |

Added proxy latency (median proxy minus median direct): p50 = +1.757 ms, p95 = +3.183 ms, p99 = +3.101 ms.

## Scenario 2: Algorithm Comparison (backends at 10ms / 25ms / 45ms, 24 VUs)
| Algorithm | Weights | RPS median (min–max) | RPS runs (1 / 2 / 3) | p95 ms median (min–max) | p95 runs | p99 ms median (min–max) | p99 runs | Distribution (b1 / b2 / b3) |
|---|---|---:|---|---:|---|---:|---|---:|
| `round_robin` | 1:1:1 | 878.6 (877.6–879.2) | 877.6 / 878.6 / 879.2 | 46.00 (45.99–46.02) | 46.02 / 46.00 / 45.99 | 46.41 (46.36–46.43) | 46.43 / 46.41 / 46.36 | 33.3% / 33.3% / 33.3% |
| `weighted_round_robin` | 3:2:1 | 1,114.3 (1,112.6–1,119.0) | 1,119.0 / 1,112.6 / 1,114.3 | 45.83 (45.66–45.91) | 45.66 / 45.83 / 45.91 | 46.28 (46.16–46.34) | 46.16 / 46.34 / 46.28 | 50.0% / 33.3% / 16.7% |
| `least_connections` | 1:1:1 | 1,199.0 (1,198.6–1,200.3) | 1,198.6 / 1,199.0 / 1,200.3 | 46.15 (46.13–46.15) | 46.15 / 46.15 / 46.13 | 46.99 (46.96–47.03) | 47.03 / 46.97 / 46.99 | 60.1% / 25.5% / 14.5% |
| `consistent_hash` | 1:1:1 | 884.8 (884.5–885.5) | 884.5 / 885.5 / 884.8 | 46.17 (46.16–46.18) | 46.17 / 46.16 / 46.18 | 46.67 (46.67–46.70) | 46.70 / 46.67 / 46.67 | 31.7% / 38.3% / 30.0% |

## Scenario 3: Failure and Recovery (100 req/s, idempotent GET, one backend killed)
| Metric | Median (min–max) | Runs (1 / 2 / 3) |
|---|---:|---|
| Client-visible failed requests | 0 (0–0) | 0 / 0 / 0 |
| Client error rate | 0.000% (0.000–0.000%) | 0.000% / 0.000% / 0.000% |
| Time to mark killed backend `down` | 104.8 ms (84.2–175.0 ms) | 175.0 ms / 104.8 ms / 84.2 ms |
| Recovery time after restart | 922.4 ms (842.8–992.5 ms) | 842.8 ms / 992.5 ms / 922.4 ms |

## Scenario 4: Consistent-Hash Remap (10,000 keys, 150 vnodes)
| Initial Backends (N) | Add 1 Remapped (N -> N+1) | Remove 1 Remapped (N+1 -> N) | Ideal 1/(N+1) |
|---:|---:|---:|---:|
| 3 | 24.61% (2,461) | 24.94% (2,494) | 25.00% |
| 4 | 19.34% (1,934) | 20.07% (2,007) | 20.00% |
| 5 | 16.84% (1,684) | 16.95% (1,695) | 16.67% |
| 10 | 9.32% (932) | 8.13% (813) | 9.09% |

## Scenario 5: Rate Limiting (rate=20/s, burst=20)
| Client | 200 OK median (min–max) | 200 OK runs (1 / 2 / 3) | 429 median (min–max) | 429 runs | 429s with Retry-After |
|---|---:|---|---:|---|---:|
| Well-behaved (10 req/s) | 601 (600–601) | 601 / 600 / 601 | 0 (0–0) | 0 / 0 / 0 | n/a |
| Abusive (60 req/s) | 1,220 (1,219–1,220) | 1,220 / 1,220 / 1,219 | 2,381 (2,381–2,381) | 2,381 / 2,381 / 2,381 | 2,381 (2,381 / 2,381 / 2,381) |

## Scenario 6: Event-Bus Overhead (0 ms backends, 32 VUs)
| WS Clients | RPS median (min–max) | RPS runs (1 / 2 / 3) | p50 ms median (min–max) | p50 runs | p95 ms median (min–max) | p95 runs | p99 ms median (min–max) | p99 runs | Dropped Events (sorted) |
|---:|---:|---|---:|---|---:|---|---:|---|---:|
| 0 | 15,964.9 (15,720.9–16,120.0) | 16,120.0 / 15,964.9 / 15,720.9 | 1.756 (1.723–1.771) | 1.723 / 1.756 / 1.771 | 3.798 (3.784–3.868) | 3.798 / 3.784 / 3.868 | 4.849 (4.708–4.898) | 4.898 / 4.708 / 4.849 | 0 (0 / 0 / 0) |
| 10 | 10,606.6 (10,329.9–10,770.9) | 10,770.9 / 10,329.9 / 10,606.6 | 2.624 (2.566–2.667) | 2.566 / 2.667 / 2.624 | 5.837 (5.768–6.042) | 5.768 / 6.042 / 5.837 | 7.344 (7.229–7.868) | 7.344 / 7.868 / 7.229 | 0 (0 / 0 / 0) |
| 100 | 3,825.7 (3,500.7–4,132.3) | 4,132.3 / 3,825.7 / 3,500.7 | 7.299 (6.644–7.926) | 6.644 / 7.299 / 7.926 | 17.834 (16.887–19.341) | 16.887 / 17.834 / 19.341 | 24.094 (22.857–26.994) | 22.857 / 24.094 / 26.994 | 8,771 (7,811 / 8,771 / 15,833) |

## Scenario 7: nginx Comparison (NOT COMPARABLE — Docker VM Bridge vs Native Loopback)
| Proxy | Execution | RPS median (min–max) | RPS runs (1 / 2 / 3) | p50 ms median (min–max) | p50 runs | p95 ms median (min–max) | p95 runs | p99 ms median (min–max) | p99 runs | Error % |
|---|---|---:|---|---:|---|---:|---|---:|---|---:|
| `nginx:alpine` | Docker Desktop VM -> `host.docker.internal` | 5,020.7 (4,934.3–5,079.8) | 4,934.3 / 5,020.7 / 5,079.8 | 5.991 (5.898–6.023) | 6.023 / 5.991 / 5.898 | 9.236 (9.157–9.604) | 9.604 / 9.236 / 9.157 | 11.734 (11.677–12.438) | 12.438 / 11.734 / 11.677 | 0.000% (0 / 0 / 0) |
