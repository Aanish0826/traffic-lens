param(
    [ValidateSet("all", "baseline", "algorithms", "failure", "remap", "ratelimit", "overhead", "nginx")]
    [string]$Scenario = "all",
    [int]$Runs = 3,
    [int]$WarmupSecs = 15,
    [int]$MeasureSecs = 60,
    [int]$VUs = 32
)

$ErrorActionPreference = "Stop"

$RepoRoot = Split-Path -Parent $PSScriptRoot
Set-Location $RepoRoot

# Ensure Go and k6 are resolvable even in minimal PATH environments.
foreach ($dir in @("C:\Program Files\Go\bin", "C:\Program Files\k6", "C:\Users\aanis\AppData\Local\Programs\DockerDesktop\resources\bin")) {
    if ((Test-Path $dir) -and ($env:PATH -notlike "*$dir*")) {
        $env:PATH = "$dir;$env:PATH"
    }
}

$k6Cmd = Get-Command k6 -ErrorAction SilentlyContinue
if (-not $k6Cmd) {
    throw "k6 was not found on PATH or in C:\Program Files\k6"
}

$ResultsDir = Join-Path $PSScriptRoot "results"
$BinDir = Join-Path $ResultsDir "bin"
New-Item -ItemType Directory -Force -Path $ResultsDir, $BinDir | Out-Null

# Keep Go caches inside workspace results/tmp if needed.
if (-not $env:GOCACHE) { $env:GOCACHE = Join-Path $ResultsDir "gocache" }
if (-not $env:GOTMPDIR) { $env:GOTMPDIR = Join-Path $ResultsDir "gotmp" }
New-Item -ItemType Directory -Force -Path $env:GOCACHE, $env:GOTMPDIR | Out-Null

Write-Host "Building native binaries..."
$TrafficLensExe = Join-Path $BinDir "trafficlens.exe"
$TestBackendExe = Join-Path $BinDir "testbackend.exe"
$RemapExe = Join-Path $BinDir "remap.exe"
$WsLoadExe = Join-Path $BinDir "wsload.exe"

go build -o $TrafficLensExe ./cmd/trafficlens
if ($LASTEXITCODE -ne 0) { throw "go build trafficlens failed" }
go build -o $TestBackendExe ./testbackend
if ($LASTEXITCODE -ne 0) { throw "go build testbackend failed" }
go build -o $RemapExe ./bench/tools/remap
if ($LASTEXITCODE -ne 0) { throw "go build remap failed" }
go build -o $WsLoadExe ./bench/tools/wsload
if ($LASTEXITCODE -ne 0) { throw "go build wsload failed" }

$ProxyPort = 18080
$AdminPort = 18081
$BackendPorts = @(19101, 19102, 19103)

function Stop-ProcsSafe {
    param([System.Diagnostics.Process[]]$Procs)
    foreach ($p in $Procs) {
        if ($null -ne $p -and -not $p.HasExited) {
            Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue
        }
    }
}

function Wait-HttpReady {
    param([string]$Url, [int]$TimeoutMs = 5000)
    $deadline = (Get-Date).AddMilliseconds($TimeoutMs)
    while ((Get-Date) -lt $deadline) {
        try {
            $resp = Invoke-WebRequest -Uri $Url -UseBasicParsing -TimeoutSec 1
            if ($resp.StatusCode -ge 200 -and $resp.StatusCode -lt 500) {
                return
            }
        } catch {
            Start-Sleep -Milliseconds 50
        }
    }
    throw "Timed out waiting for $Url"
}

function Start-Backends {
    param(
        [string[]]$Latencies = @("0s", "0s", "0s")
    )
    $procs = @()
    for ($i = 0; $i -lt 3; $i++) {
        $port = $BackendPorts[$i]
        $id = "backend-$($i + 1)"
        $lat = $Latencies[$i]
        $p = Start-Process -FilePath $TestBackendExe -ArgumentList "--port=$port", "--id=$id", "--latency=$lat", "--error-rate=0" -PassThru -WindowStyle Hidden
        $procs += $p
        Wait-HttpReady -Url "http://127.0.0.1:$port/health"
    }
    return ,$procs
}

function Write-BenchYaml {
    param(
        [string]$Path,
        [string]$Algorithm = "round_robin",
        [int[]]$Weights = @(1, 1, 1),
        [string]$HashHeader = "",
        [bool]$RateLimitEnabled = $false,
        [double]$RateLimitRate = 100,
        [int]$RateLimitBurst = 200,
        [string[]]$TrustedProxies = @(),
        [string]$ActiveInterval = "5s",
        [int]$UnhealthyThreshold = 3,
        [int]$HealthyThreshold = 2,
        [int]$MaxFailures = 3,
        [string]$Cooldown = "10s"
    )

    $trustedYaml = "[]"
    if ($TrustedProxies.Count -gt 0) {
        $items = ($TrustedProxies | ForEach-Object { "`"$_`"" }) -join ", "
        $trustedYaml = "[$items]"
    }

    $rlEnabledStr = if ($RateLimitEnabled) { "true" } else { "false" }

    $yaml = @"
listen_addr: "127.0.0.1:$ProxyPort"
admin_addr: "127.0.0.1:$AdminPort"
algorithm: "$Algorithm"
log_level: "info"
request_timeout: 10s
dial_timeout: 2s
drain_timeout: 30s

consistent_hash:
  header: "$HashHeader"
  virtual_nodes: 150

health_check:
  active:
    enabled: true
    path: "/health"
    interval: $ActiveInterval
    timeout: 500ms
    unhealthy_threshold: $UnhealthyThreshold
    healthy_threshold: $HealthyThreshold
  passive:
    enabled: true
    max_failures: $MaxFailures
    cooldown: $Cooldown

retry:
  max_retries: 2
  retry_non_idempotent: false

rate_limit:
  enabled: $rlEnabledStr
  rate: $RateLimitRate
  burst: $RateLimitBurst
  idle_ttl: 5m
  max_buckets: 10000
  trusted_proxies: $trustedYaml

backends:
  - id: backend-1
    url: http://127.0.0.1:$($BackendPorts[0])
    weight: $($Weights[0])
  - id: backend-2
    url: http://127.0.0.1:$($BackendPorts[1])
    weight: $($Weights[1])
  - id: backend-3
    url: http://127.0.0.1:$($BackendPorts[2])
    weight: $($Weights[2])
"@
    [System.IO.File]::WriteAllText($Path, $yaml, (New-Object System.Text.UTF8Encoding($false)))
}

function Start-TrafficLens {
    param([string]$ConfigPath)
    $env:TRAFFICLENS_ADMIN_KEY = "bench-admin-secret-key"
    $errLog = "$ConfigPath.stderr.log"
    $p = Start-Process -FilePath $TrafficLensExe -ArgumentList "--config", "`"$ConfigPath`"" -PassThru -WindowStyle Hidden -RedirectStandardError $errLog
    try {
        Wait-HttpReady -Url "http://127.0.0.1:$AdminPort/api/state"
    } catch {
        if (-not $p.HasExited) { Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue }
        $details = if (Test-Path $errLog) { Get-Content -Raw $errLog } else { "" }
        throw "trafficlens failed to become ready: $_ $details"
    }
    return $p
}

function Get-MedianAndSpread {
    param([double[]]$Values)
    $sorted = $Values | Sort-Object
    $n = $sorted.Count
    if ($n -eq 0) {
        return [PSCustomObject]@{ Median = 0.0; Min = 0.0; Max = 0.0 }
    }
    if ($n % 2 -eq 1) {
        $med = $sorted[[int][math]::Floor($n / 2)]
    } else {
        $med = ($sorted[($n / 2) - 1] + $sorted[$n / 2]) / 2.0
    }
    return [PSCustomObject]@{
        Median = [double]$med
        Min    = [double]$sorted[0]
        Max    = [double]$sorted[$n - 1]
    }
}

function Format-Stat {
    param([PSCustomObject]$Stat, [int]$Decimals = 2, [string]$Unit = "")
    $fmt = "N$Decimals"
    $med = $Stat.Median.ToString($fmt, [System.Globalization.CultureInfo]::InvariantCulture)
    $min = $Stat.Min.ToString($fmt, [System.Globalization.CultureInfo]::InvariantCulture)
    $max = $Stat.Max.ToString($fmt, [System.Globalization.CultureInfo]::InvariantCulture)
    return "$med$Unit ($min–$max$Unit)"
}

function Get-MetricObj {
    param($Metrics, [string]$Name)
    if ($null -eq $Metrics) { return $null }
    $prop = $Metrics.PSObject.Properties[$Name]
    if ($null -eq $prop) { return $null }
    $obj = $prop.Value
    if ($null -ne $obj.PSObject.Properties["values"]) {
        return $obj.values
    }
    return $obj
}

function Get-MetricProp {
    param($MetricObj, [string]$Field, [double]$Default = 0.0)
    if ($null -eq $MetricObj) { return $Default }
    $p = $MetricObj.PSObject.Properties[$Field]
    if ($null -ne $p -and $null -ne $p.Value) {
        return [double]$p.Value
    }
    return $Default
}

function Parse-BaselineRun {
    param([string]$JsonPath, [int]$MeasureSeconds)
    $j = Get-Content -Raw $JsonPath | ConvertFrom-Json
    $reqsObj = Get-MetricObj $j.metrics "measure_reqs"
    $durObj = Get-MetricObj $j.metrics "measure_duration"
    $errObj = Get-MetricObj $j.metrics "measure_errors"

    $reqs = Get-MetricProp $reqsObj "count" 0.0
    $rps = $reqs / $MeasureSeconds
    $errRate = (Get-MetricProp $errObj "value" (Get-MetricProp $errObj "rate" 0.0)) * 100.0
    return [PSCustomObject]@{
        RPS       = $rps
        Reqs      = $reqs
        P50       = Get-MetricProp $durObj "med" 0.0
        P95       = Get-MetricProp $durObj "p(95)" 0.0
        P99       = Get-MetricProp $durObj "p(99)" 0.0
        ErrorPct  = $errRate
    }
}

$summaryLines = New-Object System.Collections.Generic.List[string]
$summaryLines.Add("# Traffic-Lens Benchmark Summary")
$summaryLines.Add("")
$summaryLines.Add("Generated: $(Get-Date -Format 'yyyy-MM-ddTHH:mm:ssK')")
$summaryLines.Add("Warmup: ${WarmupSecs}s | Measurement: ${MeasureSecs}s | Runs: $Runs | VUs: $VUs")
$summaryLines.Add("")

# ---------------- Scenario 1: Baseline ----------------
if ($Scenario -in @("all", "baseline")) {
    Write-Host "=== Scenario 1: Baseline (Direct vs Traffic-Lens) ==="
    $dirOut = Join-Path $ResultsDir "baseline"
    New-Item -ItemType Directory -Force -Path $dirOut | Out-Null

    $directStats = @()
    $proxyStats = @()

    $backends = @()
    $tl = $null
    try {
        $backends = Start-Backends -Latencies @("0s", "0s", "0s")
        $cfgPath = Join-Path $dirOut "trafficlens.yaml"
        Write-BenchYaml -Path $cfgPath -Algorithm "round_robin"
        $tl = Start-TrafficLens -ConfigPath $cfgPath

        for ($r = 1; $r -le $Runs; $r++) {
            Write-Host "  Direct run $r/$Runs..."
            $outJson = Join-Path $dirOut "direct-run-$r.json"
            & k6 run --quiet -e "TARGET_URL=http://127.0.0.1:$($BackendPorts[0])/bench" -e "VUS=$VUs" -e "WARMUP_SECS=$WarmupSecs" -e "MEASURE_SECS=$MeasureSecs" --summary-export=$outJson "bench/k6/baseline.js"
            if ($LASTEXITCODE -ne 0) { throw "k6 direct baseline failed" }
            $directStats += Parse-BaselineRun -JsonPath $outJson -MeasureSeconds $MeasureSecs
        }

        for ($r = 1; $r -le $Runs; $r++) {
            Write-Host "  Proxy run $r/$Runs..."
            $outJson = Join-Path $dirOut "proxy-run-$r.json"
            & k6 run --quiet -e "TARGET_URL=http://127.0.0.1:$ProxyPort/bench" -e "VUS=$VUs" -e "WARMUP_SECS=$WarmupSecs" -e "MEASURE_SECS=$MeasureSecs" --summary-export=$outJson "bench/k6/baseline.js"
            if ($LASTEXITCODE -ne 0) { throw "k6 proxy baseline failed" }
            $proxyStats += Parse-BaselineRun -JsonPath $outJson -MeasureSeconds $MeasureSecs
        }
    } finally {
        Stop-ProcsSafe -Procs (@($tl) + $backends)
    }

    $dRps = Get-MedianAndSpread ($directStats | ForEach-Object { $_.RPS })
    $dP50 = Get-MedianAndSpread ($directStats | ForEach-Object { $_.P50 })
    $dP95 = Get-MedianAndSpread ($directStats | ForEach-Object { $_.P95 })
    $dP99 = Get-MedianAndSpread ($directStats | ForEach-Object { $_.P99 })
    $dErr = Get-MedianAndSpread ($directStats | ForEach-Object { $_.ErrorPct })

    $pRps = Get-MedianAndSpread ($proxyStats | ForEach-Object { $_.RPS })
    $pP50 = Get-MedianAndSpread ($proxyStats | ForEach-Object { $_.P50 })
    $pP95 = Get-MedianAndSpread ($proxyStats | ForEach-Object { $_.P95 })
    $pP99 = Get-MedianAndSpread ($proxyStats | ForEach-Object { $_.P99 })
    $pErr = Get-MedianAndSpread ($proxyStats | ForEach-Object { $_.ErrorPct })

    $addP50 = [math]::Round($pP50.Median - $dP50.Median, 3)
    $addP95 = [math]::Round($pP95.Median - $dP95.Median, 3)
    $addP99 = [math]::Round($pP99.Median - $dP99.Median, 3)

    $summaryLines.Add("## Scenario 1: Baseline (0 ms backends)")
    $summaryLines.Add("| Mode | RPS median (min-max) | p50 ms | p95 ms | p99 ms | Error % |")
    $summaryLines.Add("|---|---:|---:|---:|---:|---:|")
    $summaryLines.Add("| Direct (1 backend) | $(Format-Stat $dRps 1) | $(Format-Stat $dP50 3) | $(Format-Stat $dP95 3) | $(Format-Stat $dP99 3) | $(Format-Stat $dErr 3 '%') |")
    $summaryLines.Add("| Traffic-Lens (round_robin, 3 backends) | $(Format-Stat $pRps 1) | $(Format-Stat $pP50 3) | $(Format-Stat $pP95 3) | $(Format-Stat $pP99 3) | $(Format-Stat $pErr 3 '%') |")
    $summaryLines.Add("")
    $summaryLines.Add("Added proxy latency (median proxy - median direct): p50 = ${addP50} ms, p95 = ${addP95} ms, p99 = ${addP99} ms")
    $summaryLines.Add("")
}

# ---------------- Scenario 2: Algorithm Comparison ----------------
if ($Scenario -in @("all", "algorithms")) {
    Write-Host "=== Scenario 2: Algorithm Comparison (10/25/45 ms backends) ==="
    $dirOut = Join-Path $ResultsDir "algorithms"
    New-Item -ItemType Directory -Force -Path $dirOut | Out-Null

    $algSpecs = @(
        @{ Name = "round_robin"; Weights = @(1, 1, 1); Header = "" },
        @{ Name = "weighted_round_robin"; Weights = @(3, 2, 1); Header = "" },
        @{ Name = "least_connections"; Weights = @(1, 1, 1); Header = "" },
        @{ Name = "consistent_hash"; Weights = @(1, 1, 1); Header = "X-Client-Key" }
    )

    $summaryLines.Add("## Scenario 2: Algorithm Comparison (backends at 10ms / 25ms / 45ms)")
    $summaryLines.Add("| Algorithm | Weights | RPS median (min-max) | p95 ms | p99 ms | backend-1 / backend-2 / backend-3 |")
    $summaryLines.Add("|---|---|---:|---:|---:|---:|")

    $backends = Start-Backends -Latencies @("10ms", "25ms", "45ms")
    try {
        foreach ($spec in $algSpecs) {
            $alg = $spec.Name
            $cfgPath = Join-Path $dirOut "trafficlens-$alg.yaml"
            Write-BenchYaml -Path $cfgPath -Algorithm $alg -Weights $spec.Weights -HashHeader $spec.Header
            $tl = Start-TrafficLens -ConfigPath $cfgPath

            $runsData = @()
            try {
                for ($r = 1; $r -le $Runs; $r++) {
                    Write-Host "  Algorithm $alg run $r/$Runs..."
                    $outJson = Join-Path $dirOut "$alg-run-$r.json"
                    & k6 run --quiet -e "TARGET_URL=http://127.0.0.1:$ProxyPort/bench" -e "VUS=24" -e "WARMUP_SECS=$WarmupSecs" -e "MEASURE_SECS=$MeasureSecs" --summary-export=$outJson "bench/k6/algorithms.js"
                    if ($LASTEXITCODE -ne 0) { throw "k6 algorithms ($alg) failed" }

                    $j = Get-Content -Raw $outJson | ConvertFrom-Json
                    $reqs = Get-MetricProp (Get-MetricObj $j.metrics "measure_reqs") "count" 0.0
                    $durObj = Get-MetricObj $j.metrics "measure_duration"
                    $b1 = Get-MetricProp (Get-MetricObj $j.metrics "backend_1_hits") "count" 0.0
                    $b2 = Get-MetricProp (Get-MetricObj $j.metrics "backend_2_hits") "count" 0.0
                    $b3 = Get-MetricProp (Get-MetricObj $j.metrics "backend_3_hits") "count" 0.0
                    $tot = [math]::Max(1.0, $b1 + $b2 + $b3)
                    $runsData += [PSCustomObject]@{
                        RPS = $reqs / $MeasureSecs
                        P95 = Get-MetricProp $durObj "p(95)" 0.0
                        P99 = Get-MetricProp $durObj "p(99)" 0.0
                        B1Pct = 100.0 * $b1 / $tot
                        B2Pct = 100.0 * $b2 / $tot
                        B3Pct = 100.0 * $b3 / $tot
                    }
                }
            } finally {
                Stop-ProcsSafe -Procs @($tl)
            }

            $rpsS = Get-MedianAndSpread ($runsData | ForEach-Object { $_.RPS })
            $p95S = Get-MedianAndSpread ($runsData | ForEach-Object { $_.P95 })
            $p99S = Get-MedianAndSpread ($runsData | ForEach-Object { $_.P99 })
            $b1S = Get-MedianAndSpread ($runsData | ForEach-Object { $_.B1Pct })
            $b2S = Get-MedianAndSpread ($runsData | ForEach-Object { $_.B2Pct })
            $b3S = Get-MedianAndSpread ($runsData | ForEach-Object { $_.B3Pct })
            $wLabel = ($spec.Weights -join ":")
            $distLabel = "{0:N1}% / {1:N1}% / {2:N1}%" -f $b1S.Median, $b2S.Median, $b3S.Median
            $summaryLines.Add("| $alg | $wLabel | $(Format-Stat $rpsS 1) | $(Format-Stat $p95S 2) | $(Format-Stat $p99S 2) | $distLabel |")
        }
    } finally {
        Stop-ProcsSafe -Procs $backends
    }
    $summaryLines.Add("")
}

# ---------------- Scenario 3: Failure & Recovery ----------------
if ($Scenario -in @("all", "failure")) {
    Write-Host "=== Scenario 3: Failure and Recovery (100 req/s) ==="
    $dirOut = Join-Path $ResultsDir "failure"
    New-Item -ItemType Directory -Force -Path $dirOut | Out-Null

    $failRuns = @()
    for ($r = 1; $r -le $Runs; $r++) {
        Write-Host "  Failure run $r/$Runs..."
        $backends = Start-Backends -Latencies @("0s", "0s", "0s")
        $cfgPath = Join-Path $dirOut "trafficlens-run-$r.yaml"
        Write-BenchYaml -Path $cfgPath -Algorithm "round_robin" -ActiveInterval "500ms" -UnhealthyThreshold 2 -HealthyThreshold 2 -MaxFailures 2 -Cooldown "5s"
        $tl = Start-TrafficLens -ConfigPath $cfgPath

        $outJson = Join-Path $dirOut "failure-run-$r.json"
        $k6Proc = $null
        try {
            $k6Proc = Start-Process -FilePath $k6Cmd.Source -ArgumentList "run", "--quiet", "-e", "TARGET_URL=http://127.0.0.1:$ProxyPort/bench", "-e", "RATE=100", "-e", "WARMUP_SECS=$WarmupSecs", "-e", "MEASURE_SECS=$MeasureSecs", "`"--summary-export=$outJson`"", "`"bench/k6/failure.js`"" -PassThru -WindowStyle Hidden

            # Wait for warmup + half of measurement window (~30s into measure).
            Start-Sleep -Seconds ($WarmupSecs + [int]($MeasureSecs / 2))

            # Kill backend-2 and time how fast it is marked down.
            $killAt = Get-Date
            Stop-Process -Id $backends[1].Id -Force -ErrorAction SilentlyContinue
            $downMs = -1.0
            $downDeadline = $killAt.AddSeconds(10)
            while ((Get-Date) -lt $downDeadline) {
                $st = (Invoke-WebRequest -Uri "http://127.0.0.1:$AdminPort/api/state" -UseBasicParsing).Content | ConvertFrom-Json
                $b2 = $st.backends | Where-Object { $_.id -eq "backend-2" }
                if ($b2 -and $b2.state -eq "down") {
                    $downMs = ((Get-Date) - $killAt).TotalMilliseconds
                    break
                }
                Start-Sleep -Milliseconds 50
            }

            Start-Sleep -Seconds 10

            # Restart backend-2 and time how fast it recovers to healthy.
            $restartAt = Get-Date
            $backends[1] = Start-Process -FilePath $TestBackendExe -ArgumentList "--port=$($BackendPorts[1])", "--id=backend-2", "--latency=0s", "--error-rate=0" -PassThru -WindowStyle Hidden
            $recoverMs = -1.0
            $recDeadline = $restartAt.AddSeconds(15)
            while ((Get-Date) -lt $recDeadline) {
                $st = (Invoke-WebRequest -Uri "http://127.0.0.1:$AdminPort/api/state" -UseBasicParsing).Content | ConvertFrom-Json
                $b2 = $st.backends | Where-Object { $_.id -eq "backend-2" }
                if ($b2 -and $b2.state -eq "healthy") {
                    $recoverMs = ((Get-Date) - $restartAt).TotalMilliseconds
                    break
                }
                Start-Sleep -Milliseconds 50
            }

            $k6Proc.WaitForExit()
            if ($k6Proc.ExitCode -ne 0) { throw "k6 failure run $r exited with $($k6Proc.ExitCode)" }

            $j = Get-Content -Raw $outJson | ConvertFrom-Json
            $reqs = Get-MetricProp (Get-MetricObj $j.metrics "measure_reqs") "count" 0.0
            $failed = Get-MetricProp (Get-MetricObj $j.metrics "measure_failed_reqs") "count" 0.0
            $errObj = Get-MetricObj $j.metrics "measure_errors"
            $errPct = (Get-MetricProp $errObj "value" (Get-MetricProp $errObj "rate" 0.0)) * 100.0
            $failRuns += [PSCustomObject]@{
                Reqs       = $reqs
                Failed     = $failed
                ErrorPct   = $errPct
                DownMs     = $downMs
                RecoverMs  = $recoverMs
            }
        } finally {
            Stop-ProcsSafe -Procs (@($k6Proc, $tl) + $backends)
        }
    }

    $failRuns | ConvertTo-Json | Set-Content -Path (Join-Path $dirOut "failure-events.json") -Encoding UTF8
    $fCount = Get-MedianAndSpread ($failRuns | ForEach-Object { $_.Failed })
    $fErr = Get-MedianAndSpread ($failRuns | ForEach-Object { $_.ErrorPct })
    $fDown = Get-MedianAndSpread ($failRuns | ForEach-Object { $_.DownMs })
    $fRec = Get-MedianAndSpread ($failRuns | ForEach-Object { $_.RecoverMs })

    $summaryLines.Add("## Scenario 3: Failure and Recovery (100 req/s)")
    $summaryLines.Add("| Metric | Median (min-max) |")
    $summaryLines.Add("|---|---:|")
    $summaryLines.Add("| Client-visible failed requests | $(Format-Stat $fCount 0) |")
    $summaryLines.Add("| Client error rate | $(Format-Stat $fErr 3 '%') |")
    $summaryLines.Add("| Time to mark killed backend down (ms) | $(Format-Stat $fDown 0 ' ms') |")
    $summaryLines.Add("| Recovery time after restart (ms) | $(Format-Stat $fRec 0 ' ms') |")
    $summaryLines.Add("")
}

# ---------------- Scenario 4: Consistent-Hash Remap ----------------
if ($Scenario -in @("all", "remap")) {
    Write-Host "=== Scenario 4: Consistent-Hash Remap ==="
    $dirOut = Join-Path $ResultsDir "remap"
    New-Item -ItemType Directory -Force -Path $dirOut | Out-Null
    $remapJson = Join-Path $dirOut "remap.json"
    & $RemapExe --keys=10000 --vnodes=150 | Set-Content -Path $remapJson -Encoding UTF8
    if ($LASTEXITCODE -ne 0) { throw "remap tool failed" }

    $remapData = Get-Content -Raw $remapJson | ConvertFrom-Json
    $summaryLines.Add("## Scenario 4: Consistent-Hash Remap (10,000 keys, 150 vnodes)")
    $summaryLines.Add("| Initial Backends (N) | Add 1 Remapped (N -> N+1) | Remove 1 Remapped (N+1 -> N) | Ideal 1/(N+1) |")
    $summaryLines.Add("|---:|---:|---:|---:|")
    foreach ($row in $remapData) {
        $addPct = "{0:N2}%" -f ($row.add_fraction * 100.0)
        $remPct = "{0:N2}%" -f ($row.remove_fraction * 100.0)
        $idealPct = "{0:N2}%" -f ($row.add_ideal * 100.0)
        $summaryLines.Add("| $($row.initial_backends) | $addPct ($($row.add_remapped)) | $remPct ($($row.remove_remapped)) | $idealPct |")
    }
    $summaryLines.Add("")
}

# ---------------- Scenario 5: Rate Limiting ----------------
if ($Scenario -in @("all", "ratelimit")) {
    Write-Host "=== Scenario 5: Rate Limiting (Good 10 req/s vs Abusive 60 req/s, limit=20/s burst=20) ==="
    $dirOut = Join-Path $ResultsDir "ratelimit"
    New-Item -ItemType Directory -Force -Path $dirOut | Out-Null

    $backends = Start-Backends -Latencies @("0s", "0s", "0s")
    $cfgPath = Join-Path $dirOut "trafficlens.yaml"
    Write-BenchYaml -Path $cfgPath -Algorithm "round_robin" -RateLimitEnabled $true -RateLimitRate 20 -RateLimitBurst 20 -TrustedProxies @("127.0.0.1")
    $tl = Start-TrafficLens -ConfigPath $cfgPath

    $rlRuns = @()
    try {
        for ($r = 1; $r -le $Runs; $r++) {
            Write-Host "  Rate limit run $r/$Runs..."
            $outJson = Join-Path $dirOut "ratelimit-run-$r.json"
            & k6 run --quiet -e "TARGET_URL=http://127.0.0.1:$ProxyPort/bench" -e "GOOD_RATE=10" -e "ABUSIVE_RATE=60" -e "WARMUP_SECS=$WarmupSecs" -e "MEASURE_SECS=$MeasureSecs" --summary-export=$outJson "bench/k6/ratelimit.js"
            if ($LASTEXITCODE -ne 0) { throw "k6 ratelimit failed" }

            $j = Get-Content -Raw $outJson | ConvertFrom-Json
            $rlRuns += [PSCustomObject]@{
                Good200    = Get-MetricProp (Get-MetricObj $j.metrics "good_200") "count" 0.0
                Good429    = Get-MetricProp (Get-MetricObj $j.metrics "good_429") "count" 0.0
                Abusive200 = Get-MetricProp (Get-MetricObj $j.metrics "abusive_200") "count" 0.0
                Abusive429 = Get-MetricProp (Get-MetricObj $j.metrics "abusive_429") "count" 0.0
                AbusiveRA  = Get-MetricProp (Get-MetricObj $j.metrics "abusive_retry_after") "count" 0.0
            }
        }
    } finally {
        Stop-ProcsSafe -Procs (@($tl) + $backends)
    }

    $g200 = Get-MedianAndSpread ($rlRuns | ForEach-Object { $_.Good200 })
    $g429 = Get-MedianAndSpread ($rlRuns | ForEach-Object { $_.Good429 })
    $a200 = Get-MedianAndSpread ($rlRuns | ForEach-Object { $_.Abusive200 })
    $a429 = Get-MedianAndSpread ($rlRuns | ForEach-Object { $_.Abusive429 })
    $aRA = Get-MedianAndSpread ($rlRuns | ForEach-Object { $_.AbusiveRA })

    $summaryLines.Add("## Scenario 5: Rate Limiting (rate=20/s, burst=20)")
    $summaryLines.Add("| Client | 200 OK median (min-max) | 429 Too Many Requests | 429s with Retry-After |")
    $summaryLines.Add("|---|---:|---:|---:|")
    $summaryLines.Add("| Well-behaved (10 req/s) | $(Format-Stat $g200 0) | $(Format-Stat $g429 0) | n/a |")
    $summaryLines.Add("| Abusive (60 req/s) | $(Format-Stat $a200 0) | $(Format-Stat $a429 0) | $(Format-Stat $aRA 0) |")
    $summaryLines.Add("")
}

# ---------------- Scenario 6: Event-Bus WebSocket Overhead ----------------
if ($Scenario -in @("all", "overhead")) {
    Write-Host "=== Scenario 6: Event-Bus Overhead (0, 10, 100 WS clients) ==="
    $dirOut = Join-Path $ResultsDir "overhead"
    New-Item -ItemType Directory -Force -Path $dirOut | Out-Null

    $backends = Start-Backends -Latencies @("0s", "0s", "0s")
    $cfgPath = Join-Path $dirOut "trafficlens.yaml"
    Write-BenchYaml -Path $cfgPath -Algorithm "round_robin"

    $summaryLines.Add("## Scenario 6: Event-Bus Overhead (0 ms backends)")
    $summaryLines.Add("| WebSocket Clients | RPS median (min-max) | p50 ms | p95 ms | p99 ms | Dropped Events |")
    $summaryLines.Add("|---:|---:|---:|---:|---:|---:|")

    try {
        foreach ($wsCount in @(0, 10, 100)) {
            $ovRuns = @()
            for ($r = 1; $r -le $Runs; $r++) {
                Write-Host "  WS clients=$wsCount run $r/$Runs..."
                $tl = Start-TrafficLens -ConfigPath $cfgPath
                $wsProc = $null
                try {
                    if ($wsCount -gt 0) {
                        $wsProc = Start-Process -FilePath $WsLoadExe -ArgumentList "--url=ws://127.0.0.1:$AdminPort/ws", "--clients=$wsCount" -PassThru -WindowStyle Hidden
                        Start-Sleep -Milliseconds 500
                    }

                    $outJson = Join-Path $dirOut "ws-$wsCount-run-$r.json"
                    & k6 run --quiet -e "TARGET_URL=http://127.0.0.1:$ProxyPort/bench" -e "VUS=$VUs" -e "WARMUP_SECS=$WarmupSecs" -e "MEASURE_SECS=$MeasureSecs" --summary-export=$outJson "bench/k6/baseline.js"
                    if ($LASTEXITCODE -ne 0) { throw "k6 overhead (ws=$wsCount) failed" }

                    $st = (Invoke-WebRequest -Uri "http://127.0.0.1:$AdminPort/api/state" -UseBasicParsing).Content | ConvertFrom-Json
                    $droppedEv = if ($st.dropped_events) { [double]$st.dropped_events } else { 0.0 }

                    $parsed = Parse-BaselineRun -JsonPath $outJson -MeasureSeconds $MeasureSecs
                    $ovRuns += [PSCustomObject]@{
                        RPS     = $parsed.RPS
                        P50     = $parsed.P50
                        P95     = $parsed.P95
                        P99     = $parsed.P99
                        Dropped = $droppedEv
                    }
                } finally {
                    Stop-ProcsSafe -Procs @($wsProc, $tl)
                }
            }

            $rpsS = Get-MedianAndSpread ($ovRuns | ForEach-Object { $_.RPS })
            $p50S = Get-MedianAndSpread ($ovRuns | ForEach-Object { $_.P50 })
            $p95S = Get-MedianAndSpread ($ovRuns | ForEach-Object { $_.P95 })
            $p99S = Get-MedianAndSpread ($ovRuns | ForEach-Object { $_.P99 })
            $drpS = Get-MedianAndSpread ($ovRuns | ForEach-Object { $_.Dropped })
            $summaryLines.Add("| $wsCount | $(Format-Stat $rpsS 1) | $(Format-Stat $p50S 3) | $(Format-Stat $p95S 3) | $(Format-Stat $p99S 3) | $(Format-Stat $drpS 0) |")
        }
    } finally {
        Stop-ProcsSafe -Procs $backends
    }
    $summaryLines.Add("")
}

# ---------------- Scenario 7: Optional nginx Comparison ----------------
if ($Scenario -eq "nginx") {
    Write-Host "=== Scenario 7: nginx Comparison (Docker) ==="
    $dockerCmd = Get-Command docker -ErrorAction SilentlyContinue
    if (-not $dockerCmd) {
        throw "docker was not found on PATH"
    }
    $dirOut = Join-Path $ResultsDir "nginx"
    New-Item -ItemType Directory -Force -Path $dirOut | Out-Null

    $backends = Start-Backends -Latencies @("0s", "0s", "0s")
    $nginxRuns = @()
    try {
        & docker run -d --rm --name tl-bench-nginx -p 127.0.0.1:18082:8080 -v "${RepoRoot}\bench\nginx.conf:/etc/nginx/nginx.conf:ro" nginx:alpine
        if ($LASTEXITCODE -ne 0) { throw "docker run nginx failed" }
        Wait-HttpReady -Url "http://127.0.0.1:18082/bench"

        for ($r = 1; $r -le $Runs; $r++) {
            Write-Host "  nginx run $r/$Runs..."
            $outJson = Join-Path $dirOut "nginx-run-$r.json"
            & k6 run --quiet -e "TARGET_URL=http://127.0.0.1:18082/bench" -e "VUS=$VUs" -e "WARMUP_SECS=$WarmupSecs" -e "MEASURE_SECS=$MeasureSecs" --summary-export=$outJson "bench/k6/baseline.js"
            if ($LASTEXITCODE -ne 0) { throw "k6 nginx failed" }
            $nginxRuns += Parse-BaselineRun -JsonPath $outJson -MeasureSeconds $MeasureSecs
        }
    } finally {
        & docker stop tl-bench-nginx 2>$null | Out-Null
        Stop-ProcsSafe -Procs $backends
    }

    $nRps = Get-MedianAndSpread ($nginxRuns | ForEach-Object { $_.RPS })
    $nP50 = Get-MedianAndSpread ($nginxRuns | ForEach-Object { $_.P50 })
    $nP95 = Get-MedianAndSpread ($nginxRuns | ForEach-Object { $_.P95 })
    $nP99 = Get-MedianAndSpread ($nginxRuns | ForEach-Object { $_.P99 })
    $nErr = Get-MedianAndSpread ($nginxRuns | ForEach-Object { $_.ErrorPct })

    $summaryLines.Add("## Scenario 7: nginx Comparison (Docker, 0 ms backends)")
    $summaryLines.Add("| Proxy | RPS median (min-max) | p50 ms | p95 ms | p99 ms | Error % |")
    $summaryLines.Add("|---|---:|---:|---:|---:|---:|")
    $summaryLines.Add("| nginx (Docker) | $(Format-Stat $nRps 1) | $(Format-Stat $nP50 3) | $(Format-Stat $nP95 3) | $(Format-Stat $nP99 3) | $(Format-Stat $nErr 3 '%') |")
    $summaryLines.Add("")
}

$summaryPath = Join-Path $ResultsDir "summary.md"
$header = @(
    "# Traffic-Lens Benchmark Summary",
    "",
    "Generated: $(Get-Date -Format 'yyyy-MM-ddTHH:mm:ssK')",
    "Warmup: ${WarmupSecs}s | Measurement: ${MeasureSecs}s | Runs: $Runs | VUs: $VUs",
    ""
)

if ($Scenario -ne "all") {
    $scenSummaryPath = Join-Path (Join-Path $ResultsDir $Scenario) "summary.md"
    Set-Content -Path $scenSummaryPath -Value (($summaryLines | Select-Object -Skip 5) -join "`r`n") -Encoding UTF8
} else {
    foreach ($sName in @("baseline", "algorithms", "failure", "remap", "ratelimit", "overhead")) {
        $p = Join-Path (Join-Path $ResultsDir $sName) "summary.md"
        # Individual sections already in $summaryLines when -Scenario all runs.
    }
}

$allBlocks = New-Object System.Collections.Generic.List[string]
foreach ($line in $header) { $allBlocks.Add($line) }
$foundSections = $false
foreach ($sName in @("baseline", "algorithms", "failure", "remap", "ratelimit", "overhead", "nginx")) {
    $p = Join-Path (Join-Path $ResultsDir $sName) "summary.md"
    if (Test-Path $p) {
        $foundSections = $true
        $allBlocks.Add((Get-Content -Raw $p).TrimEnd())
        $allBlocks.Add("")
    }
}
if ($Scenario -eq "all" -or -not $foundSections) {
    Set-Content -Path $summaryPath -Value ($summaryLines -join "`r`n") -Encoding UTF8
} else {
    Set-Content -Path $summaryPath -Value ($allBlocks -join "`r`n") -Encoding UTF8
}
Write-Host "Benchmark summary written to $summaryPath"
