## Scenario 1: Baseline (0 ms backends)
| Mode | RPS median (min-max) | p50 ms | p95 ms | p99 ms | Error % |
|---|---:|---:|---:|---:|---:|
| Direct (1 backend) | 39,354.7 (37,843.0–45,959.6) | 0.569 (0.529–0.596) | 1.955 (1.645–2.010) | 3.392 (2.950–3.481) | 0.000% (0.000–0.000%) |
| Traffic-Lens (round_robin, 3 backends) | 11,862.5 (11,483.6–12,430.0) | 2.326 (2.232–2.385) | 5.138 (4.891–5.371) | 6.493 (6.229–6.933) | 0.000% (0.000–0.000%) |

Added proxy latency (median proxy - median direct): p50 = 1.757 ms, p95 = 3.183 ms, p99 = 3.101 ms
