# Traffic-Lens Benchmarks

This folder contains the `k6` load scripts, Go helper tools, and PowerShell runner used to benchmark Traffic-Lens.

## Methodology

- **Shared-host caveat**: The load generator (`k6`), Traffic-Lens, and the upstream `testbackend` processes all run on the **same machine** over loopback (`127.0.0.1`). Absolute throughput and tail latency reflect single-host loopback contention as well as proxy overhead.
- **System under test configuration**:
  - Traffic-Lens runs natively as a compiled Windows binary (`trafficlens.exe`).
  - `log_level: info` (successful requests are not logged on the hot path).
  - Rate limiting is **disabled** (`TRAFFICLENS_RATE_LIMIT_ENABLED=false`) for all scenarios except Scenario 5 (rate limiting).
  - No dashboard browser tab is open during runs (except Scenario 6, which uses `wsload` to open 0, 10, and 100 WebSocket clients).
- **Run structure**:
  - **15 s warm-up** followed by **60 s measurement** (`measure_*` metrics are recorded only during the 60 s measurement window after warm-up).
  - **3 runs per scenario**; results report the **median** and **spread (min–max)** across the 3 runs.
  - **HTTP keep-alive enabled** (`noConnectionReuse: false` in k6).
- **Backend latency policy**:
  - For throughput scenarios (Baseline, Rate Limiting, Event-Bus Overhead, and optional nginx), `testbackend` runs with **`0 ms` artificial latency** so benchmarks measure the proxy rather than backend sleep time.
  - For Algorithm Comparison (Scenario 2), the 3 `testbackend` instances run with **`10 ms`**, **`25 ms`**, and **`45 ms`** artificial latency.
- **Recorded metadata per result**: CPU model and core count, total RAM, OS version, Go version, `k6` version, execution mode (native), and Git commit hash.

## Prerequisites

- Go 1.22+ (`go version`)
- k6 (`k6 version`, e.g., `C:\Program Files\k6\k6.exe`)
- PowerShell 5.1+ (Windows)

## Running Scenarios

From the `traffic-lens/` directory:

```powershell
# Run all native scenarios (1 through 6) with 3 runs of 15s warmup + 60s measure each:
.\bench\run-benchmarks.ps1 -Scenario all

# Or run individual scenarios:
.\bench\run-benchmarks.ps1 -Scenario baseline
.\bench\run-benchmarks.ps1 -Scenario algorithms
.\bench\run-benchmarks.ps1 -Scenario failure
.\bench\run-benchmarks.ps1 -Scenario remap
.\bench\run-benchmarks.ps1 -Scenario ratelimit
.\bench\run-benchmarks.ps1 -Scenario overhead
```

Raw per-run JSON files are written to `bench/results/<scenario>/` and an aggregated markdown summary is written to `bench/results/summary.md`.

## Optional: nginx Comparison (Docker)

To compare Traffic-Lens against `nginx` on the same machine with the same 3 `0 ms` `testbackend` servers (`19101`–`19103`):

1. Start the 3 native `0 ms` `testbackend` servers (or run `.\bench\run-benchmarks.ps1 -Scenario nginx` if Docker is available to your shell):
   ```powershell
   Start-Process testbackend.exe -ArgumentList "--port=19101","--id=backend-1","--latency=0s" -WindowStyle Hidden
   Start-Process testbackend.exe -ArgumentList "--port=19102","--id=backend-2","--latency=0s" -WindowStyle Hidden
   Start-Process testbackend.exe -ArgumentList "--port=19103","--id=backend-3","--latency=0s" -WindowStyle Hidden
   ```
2. Start nginx with [nginx.conf](nginx.conf) exposing port `18082`:
   ```powershell
   docker run --rm --name tl-bench-nginx -p 127.0.0.1:18082:8080 -v "${PWD}\bench\nginx.conf:/etc/nginx/nginx.conf:ro" nginx:alpine
   ```
3. Run the exact same 3 k6 runs (`15s` warm-up + `60s` measure):
   ```powershell
   1..3 | ForEach-Object {
     k6 run -e TARGET_URL=http://127.0.0.1:18082/bench -e VUS=32 -e WARMUP_SECS=15 -e MEASURE_SECS=60 --summary-export="bench/results/nginx/run-$_.json" bench/k6/baseline.js
   }
   ```
4. Stop the container and `testbackend.exe` processes when done:
   ```powershell
   docker stop tl-bench-nginx
   ```
