## Scenario 5: Rate Limiting (rate=20/s, burst=20)
| Client | 200 OK median (min-max) | 429 Too Many Requests | 429s with Retry-After |
|---|---:|---:|---:|
| Well-behaved (10 req/s) | 601 (600–601) | 0 (0–0) | n/a |
| Abusive (60 req/s) | 1,220 (1,219–1,220) | 2,381 (2,381–2,381) | 2,381 (2,381–2,381) |

