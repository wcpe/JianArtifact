#Requires -Version 7.0
<#
.SYNOPSIS
  JianArtifact 真实服务 HTTP 压测一键复跑（FR-150，k6）。

.DESCRIPTION
  一条命令完成：构建 dev-only 压测 harness → 启动并等待就绪 → 跑 k6 场景 →
  期间紧密采样 /metrics（含在途并发峰值）→ 采集桩上游回源计数前后值 →
  写出结构化基线报告到 dist/load-reports/<场景>-<时间戳>.json → 收尾清理。

  报告只作本轮基线证据：不设阈值、不进质量门禁、不承诺跨机数字。

.EXAMPLE
  scripts/load/run.ps1 -Scenario hosted-mixed -Vus 16 -Duration 30s

.EXAMPLE
  $env:K6_BIN = ".tmp/tools/k6/k6.exe"; scripts/load/run.ps1 -Scenario proxy-singleflight
#>
[CmdletBinding()]
param(
  [Parameter(Mandatory)][ValidateSet(
    "hosted-mixed", "hosted-large", "proxy-cold-hot", "proxy-singleflight", "group-read"
  )][string]$Scenario,

  # 并发度；0 表示用该场景的默认值（见场景档案）。
  [int]$Vus = 0,
  # 压测时长；空串表示用该场景的默认值。singleflight 场景按迭代数收敛，忽略本参数。
  [string]$Duration = "",
  # proxy / group 场景的键池大小（= 预期冷回源次数）。
  [int]$Pool = 0,
  # 额外透传给 harness 的参数（字符串，例如 "-upstream-delay 300ms"）。
  [string]$HarnessArgs = "",
  # k6 可执行文件路径；空则依次取 $env:K6_BIN、PATH 上的 k6。
  [string]$K6 = "",
  # 报告输出目录；空则用 <仓库根>/dist/load-reports。
  [string]$ReportDir = "",
  # 保留临时目录（harness 二进制、数据目录、日志）以便排查。
  [switch]$KeepArtifacts
)

$ErrorActionPreference = "Stop"
Set-StrictMode -Version Latest

$repoRoot = Split-Path -Parent (Split-Path -Parent $PSScriptRoot)
$serverRoot = Join-Path $repoRoot "apps/server"
if ([string]::IsNullOrWhiteSpace($ReportDir)) {
  $ReportDir = Join-Path $repoRoot "dist/load-reports"
}

# 场景档案：默认并发度、时长、冷 / 热维度说明，以及 harness 参数补充。
$scenarioProfiles = @{
  "hosted-mixed"       = @{
    Vus         = 16
    Duration    = "30s"
    ColdHot     = "无（hosted 本地读写）"
    Phases      = @("read", "write")
    HarnessArgs = @()
  }
  "hosted-large"       = @{
    Vus         = 2
    Duration    = "30s"
    ColdHot     = "无（hosted 大文件流式）"
    Phases      = @("upload-big", "download-big")
    HarnessArgs = @()
  }
  "proxy-cold-hot"     = @{
    Vus         = 16
    Duration    = "30s"
    ColdHot     = "冷回源（首次）+ 热命中（二次）"
    Phases      = @("cold", "hot")
    HarnessArgs = @()
  }
  "proxy-singleflight" = @{
    Vus         = 16
    Duration    = ""
    ColdHot     = "冷（同键并发首拉，single-flight 合并）"
    Phases      = @("singleflight-first-pull")
    # 单飞要成立，冷回源窗口必须宽于并发请求的到达间隔：默认把桩上游延迟放大到 300ms。
    HarnessArgs = @("-upstream-delay", "300ms")
  }
  "group-read"         = @{
    Vus         = 16
    Duration    = "30s"
    ColdHot     = "冷（proxy 成员首次聚合读）+ 热（hosted 成员直通与缓存命中）"
    Phases      = @("hosted-member", "proxy-member-cold", "proxy-member-hot")
    HarnessArgs = @()
  }
}

$profile = $scenarioProfiles[$Scenario]
if ($Vus -le 0) { $Vus = $profile.Vus }
if ([string]::IsNullOrWhiteSpace($Duration)) { $Duration = $profile.Duration }
if ($Pool -le 0) { $Pool = 32 }

function Fail {
  param([string]$Message, [int]$Code = 2)
  Write-Host "错误：$Message" -ForegroundColor Red
  exit $Code
}

# Quote-Argument 为含空白或引号的参数补引号：Start-Process 只是把数组按空格拼接，
# 不补引号会让带空格的路径（例如用户名含空格的临时目录）被拆成两个参数。
function Quote-Argument {
  param([string]$Value)
  if ($Value -match '[\s"]') {
    return '"' + ($Value -replace '\\', '\\' -replace '"', '\"') + '"'
  }
  return $Value
}

function Quote-Arguments {
  param([string[]]$Values)
  return @($Values | ForEach-Object { Quote-Argument -Value $_ })
}

# Resolve-K6 解析 k6 可执行文件：优先显式参数，其次 $env:K6_BIN，最后 PATH。
function Resolve-K6 {
  param([string]$Explicit)
  foreach ($candidate in @($Explicit, $env:K6_BIN)) {
    if (-not [string]::IsNullOrWhiteSpace($candidate)) {
      $resolved = Resolve-Path -LiteralPath $candidate -ErrorAction SilentlyContinue
      if ($resolved) { return $resolved.Path }
      Fail "指定的 k6 不存在：$candidate" 2
    }
  }
  $onPath = Get-Command k6 -ErrorAction SilentlyContinue
  if ($onPath) { return $onPath.Source }
  $hint = @'
未找到 k6。请任选一种方式提供：
  1) 设置环境变量后复跑（便携版解压即可用）：
       $env:K6_BIN = "<解压目录>/k6.exe"; scripts/load/run.ps1 -Scenario <场景>
  2) 用参数显式指定：
       scripts/load/run.ps1 -Scenario <场景> -K6 "<解压目录>/k6.exe"
  3) 安装到 PATH（Windows: winget install k6 --source winget；macOS: brew install k6；
     Debian/Ubuntu: 见 k6 官方安装文档）
本仓库基线使用 k6 v2.3（主版本 2）；换主版本需在报告里注明，跨版本数字不可直接比较。
'@
  Fail $hint 2
}

# Invoke-GracefulStop 先请求 harness 优雅关停，超时后再强制结束进程。
# Windows 下无法向子进程发 SIGTERM，因此由 harness 提供同一条取消路径的 HTTP 入口。
function Invoke-GracefulStop {
  param($Process, [string]$ShutdownUrl)
  if ($null -eq $Process) { return }
  if ($Process.HasExited) { return }
  if (-not [string]::IsNullOrWhiteSpace($ShutdownUrl)) {
    try {
      $client = [System.Net.Http.HttpClient]::new()
      $client.Timeout = [TimeSpan]::FromSeconds(3)
      # 端点返回 202 即已受理；随后进程自行走完优雅关停（关库、回收临时数据目录）。
      $client.PostAsync($ShutdownUrl, $null).GetAwaiter().GetResult() | Out-Null
      $client.Dispose()
    }
    catch {
      Write-Host "优雅关停请求未送达（$($_.Exception.Message)），改为强制结束进程。" -ForegroundColor DarkYellow
    }
  }
  if (-not $Process.WaitForExit(15000)) {
    Write-Host "harness 未在 15 秒内退出，强制结束。" -ForegroundColor DarkYellow
    try { $Process.Kill($true) } catch { }
  }
}

# Read-TextShared 读取一个仍被其它进程打开写入的文件（允许共享读写，避免文件占用失败）。
function Read-TextShared {
  param([string]$Path)
  if ([string]::IsNullOrWhiteSpace($Path) -or -not (Test-Path -LiteralPath $Path)) { return "" }
  $stream = $null
  try {
    $stream = [System.IO.File]::Open(
      $Path, [System.IO.FileMode]::Open, [System.IO.FileAccess]::Read, [System.IO.FileShare]::ReadWrite
    )
    $reader = [System.IO.StreamReader]::new($stream)
    return $reader.ReadToEnd()
  }
  catch {
    return ""
  }
  finally {
    if ($stream) { $stream.Dispose() }
  }
}

# Get-Handshake 轮询 harness 的 stdout，取回单行 JSON 握手信息。
function Get-Handshake {
  param([string]$StdoutPath, $Process, [int]$TimeoutSeconds = 60)
  $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
  while ((Get-Date) -lt $deadline) {
    $text = Read-TextShared -Path $StdoutPath
    foreach ($line in ($text -split "`r?`n")) {
      if ($line.TrimStart().StartsWith('{"harness"')) {
        return $line | ConvertFrom-Json
      }
    }
    if ($Process.HasExited) {
      Fail "harness 在打印握手信息前退出（退出码 $($Process.ExitCode)），请查看日志。" 3
    }
    Start-Sleep -Milliseconds 200
  }
  Fail "等待 harness 握手信息超时（${TimeoutSeconds}s）。" 3
}

# Wait-Ready 轮询 /readyz，直到返回 200（就绪自检通过）。
function Wait-Ready {
  param([string]$ReadyUrl, [int]$TimeoutSeconds = 30)
  $client = [System.Net.Http.HttpClient]::new()
  $client.Timeout = [TimeSpan]::FromSeconds(2)
  try {
    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
      try {
        $response = $client.GetAsync($ReadyUrl).GetAwaiter().GetResult()
        if ([int]$response.StatusCode -eq 200) { return }
      }
      catch { }
      Start-Sleep -Milliseconds 200
    }
  }
  finally {
    $client.Dispose()
  }
  Fail "等待 $ReadyUrl 就绪超时（${TimeoutSeconds}s）。" 3
}

# Get-Json 读取一个 JSON 端点（失败返回 $null 而不是抛错：报告字段允许缺失）。
function Get-Json {
  param($Client, [string]$Url)
  try {
    $text = $Client.GetStringAsync($Url).GetAwaiter().GetResult()
    return $text | ConvertFrom-Json
  }
  catch {
    return $null
  }
}

# Get-Property 安全读取 PSCustomObject 的属性：缺失或为 null 时返回 $null
# （报告生成阶段不允许因某个字段缺失而整体失败）。
function Get-Property {
  param($Object, [string]$Name)
  if ($null -eq $Object) { return $null }
  $property = $Object.PSObject.Properties[$Name]
  if ($null -eq $property) { return $null }
  return $property.Value
}

# ConvertFrom-PrometheusSamples 把文本暴露格式解析为样本数组。
function ConvertFrom-PrometheusSamples {
  param([string]$Text)
  $samples = [System.Collections.Generic.List[object]]::new()
  foreach ($line in ($Text -split "`r?`n")) {
    if ([string]::IsNullOrWhiteSpace($line) -or $line.StartsWith("#")) { continue }
    $match = [regex]::Match(
      $line, '^(?<name>[a-zA-Z_:][a-zA-Z0-9_:]*)(\{(?<labels>.*)\})?\s+(?<value>[^\s]+)$'
    )
    if (-not $match.Success) { continue }
    $labels = @{}
    if ($match.Groups["labels"].Success) {
      foreach ($pair in [regex]::Matches($match.Groups["labels"].Value, '(?<k>[a-zA-Z_][a-zA-Z0-9_]*)="(?<v>[^"]*)"')) {
        $labels[$pair.Groups["k"].Value] = $pair.Groups["v"].Value
      }
    }
    $samples.Add([pscustomobject]@{
        Name   = $match.Groups["name"].Value
        Labels = $labels
        Value  = [double]$match.Groups["value"].Value
      })
  }
  return $samples
}

# Select-SampleValue 取某个无标签样本的取值；缺失返回 $null。
function Select-SampleValue {
  param($Samples, [string]$Name)
  if ($null -eq $Samples) { return $null }
  foreach ($sample in $Samples) {
    if ($sample.Name -eq $Name) { return $sample.Value }
  }
  return $null
}

# ConvertTo-MetricsView 从样本集合提炼报告需要的指标视图：在途并发、进程运行时、
# 协议请求计数与延迟直方图（直方图按 method / status 分组，_bucket 为累计桶）。
function ConvertTo-MetricsView {
  param($Samples)
  $protocolRequests = @()
  $durationBuckets = @()
  $durationCounts = @()
  $durationSummaries = @()
  foreach ($sample in $Samples) {
    switch ($sample.Name) {
      "jianartifact_protocol_requests_total" {
        $protocolRequests += [ordered]@{
          method      = $sample.Labels["method"]
          status      = $sample.Labels["status"]
          cacheResult = $sample.Labels["cache_result"]
          count       = [long]$sample.Value
        }
      }
      "jianartifact_protocol_request_duration_seconds_bucket" {
        $durationBuckets += [ordered]@{
          method = $sample.Labels["method"]
          status = $sample.Labels["status"]
          le     = $sample.Labels["le"]
          count  = [long]$sample.Value
        }
      }
      "jianartifact_protocol_request_duration_seconds_count" {
        $durationCounts += [ordered]@{
          method = $sample.Labels["method"]
          status = $sample.Labels["status"]
          count  = [long]$sample.Value
        }
      }
      "jianartifact_protocol_request_duration_seconds_sum" {
        $durationSummaries += [ordered]@{
          method     = $sample.Labels["method"]
          status     = $sample.Labels["status"]
          sumSeconds = $sample.Value
          avgMillis  = $null
        }
      }
      default { }
    }
  }
  # _sum 与 _count 对齐后求平均耗时（毫秒）：直方图分位点要按桶上界读，平均值由这里给出。
  for ($i = 0; $i -lt $durationSummaries.Count; $i++) {
    foreach ($counted in $durationCounts) {
      if ($counted.method -eq $durationSummaries[$i].method -and
        $counted.status -eq $durationSummaries[$i].status -and $counted.count -gt 0) {
        $durationSummaries[$i].avgMillis = [math]::Round(
          ($durationSummaries[$i].sumSeconds * 1000.0) / $counted.count, 3
        )
      }
    }
  }
  return [ordered]@{
    inFlight          = Select-SampleValue -Samples $Samples -Name "jianartifact_protocol_requests_in_flight"
    goroutines        = Select-SampleValue -Samples $Samples -Name "jianartifact_runtime_goroutines"
    heapBytes         = Select-SampleValue -Samples $Samples -Name "jianartifact_runtime_heap_bytes"
    gcTotal           = Select-SampleValue -Samples $Samples -Name "jianartifact_runtime_gc_total"
    protocolRequests  = $protocolRequests
    durationBuckets   = $durationBuckets
    durationCounts    = $durationCounts
    durationSummaries = $durationSummaries
  }
}

# Get-CpuDescription 读取本机 CPU 型号与逻辑核数（报告的环境维度）。
function Get-CpuDescription {
  $description = [ordered]@{ model = $null; logicalProcessors = $null }
  try {
    $cpu = Get-CimInstance -ClassName Win32_Processor -ErrorAction Stop | Select-Object -First 1
    if ($cpu) {
      $description.model = $cpu.Name
      $description.logicalProcessors = $cpu.NumberOfLogicalProcessors
    }
  }
  catch {
    # 非 Windows 或 CIM 不可用时留空：报告标注未知，不编造数值。
  }
  return $description
}

# Get-GoToolchainVersion 读取本机 Go 工具链版本（构建 harness 者）。
function Get-GoToolchainVersion {
  param([string]$GoExe)
  try {
    return ((& $GoExe version) -join " ").Trim()
  }
  catch {
    return $null
  }
}

# ---------------------------------------------------------------------------
# 1. 前置：解析工具路径、准备临时目录
# ---------------------------------------------------------------------------
$k6Exe = Resolve-K6 -Explicit $K6
$goExe = (Get-Command go -ErrorAction SilentlyContinue).Source
if (-not $goExe) { Fail "未找到 go：构建压测 harness 需要 Go 工具链（见 README 环境说明）。" 2 }
$k6Version = ((& $k6Exe version) -join " ").Trim()

$timestamp = Get-Date -Format "yyyyMMdd-HHmmss"
$tempDir = Join-Path ([System.IO.Path]::GetTempPath()) "jianart-loadharness-$timestamp"
New-Item -ItemType Directory -Path $tempDir -Force | Out-Null
New-Item -ItemType Directory -Path $ReportDir -Force | Out-Null

$harnessExe = Join-Path $tempDir "loadharness.exe"
$harnessOut = Join-Path $tempDir "harness.stdout.log"
$harnessErr = Join-Path $tempDir "harness.stderr.log"
$k6Out = Join-Path $tempDir "k6.stdout.log"
$k6Err = Join-Path $tempDir "k6.stderr.log"
$dataDir = Join-Path $tempDir "data"
$k6ReportPath = Join-Path $ReportDir "$Scenario-$timestamp.k6.json"
$finalReportPath = Join-Path $ReportDir "$Scenario-$timestamp.json"
$scenarioScript = Join-Path $repoRoot "scripts/load/scenarios/$Scenario.js"

$harnessProcess = $null
$k6Process = $null
$shutdownUrl = ""
$runStartedAt = Get-Date
$exitCode = 0

try {
  # -------------------------------------------------------------------------
  # 2. 构建 harness（dev-only 命令；用显式输出路径，不污染 apps/server/bin）
  # -------------------------------------------------------------------------
  Write-Host "==> 构建压测 harness（dev-only，不进发布产物）" -ForegroundColor Cyan
  Push-Location $serverRoot
  try {
    & $goExe build -o $harnessExe ./cmd/loadharness
    if ($LASTEXITCODE -ne 0) { Fail "构建 cmd/loadharness 失败（退出码 $LASTEXITCODE）。" 3 }
  }
  finally {
    Pop-Location
  }

  # -------------------------------------------------------------------------
  # 3. 启动 harness：监听内核分配的端口，数据目录用本次临时目录
  # -------------------------------------------------------------------------
  $harnessArgList = @("-addr", "127.0.0.1:0", "-data-dir", $dataDir) + $profile.HarnessArgs
  if (-not [string]::IsNullOrWhiteSpace($HarnessArgs)) {
    $harnessArgList += ($HarnessArgs -split "\s+" | Where-Object { $_ -ne "" })
  }
  Write-Host "==> 启动 harness：$harnessExe $($harnessArgList -join ' ')" -ForegroundColor Cyan
  $harnessProcess = Start-Process -FilePath $harnessExe -ArgumentList (Quote-Arguments -Values $harnessArgList) `
    -RedirectStandardOutput $harnessOut -RedirectStandardError $harnessErr -PassThru -WindowStyle Hidden

  $handshake = Get-Handshake -StdoutPath $harnessOut -Process $harnessProcess
  $shutdownUrl = $handshake.shutdownUrl
  Wait-Ready -ReadyUrl $handshake.readyUrl
  Write-Host "    harness 就绪：$($handshake.baseUrl)（桩上游 $($handshake.upstreamUrl)，runId $($handshake.runId)）"

  $client = [System.Net.Http.HttpClient]::new()
  $client.Timeout = [TimeSpan]::FromSeconds(5)
  $statsBefore = Get-Json -Client $client -Url $handshake.statsUrl
  if ($null -eq $statsBefore) { Fail "读取 $($handshake.statsUrl) 失败。" 3 }

  # -------------------------------------------------------------------------
  # 4. 跑 k6（后台进程），同时紧密采样 /metrics
  # -------------------------------------------------------------------------
  $seed = $handshake.seed
  $k6ArgList = @(
    "run",
    "-e", "BASE_URL=$($handshake.baseUrl)",
    "-e", "TOKEN=$($handshake.token)",
    "-e", "STATS_URL=$($handshake.statsUrl)",
    "-e", "VUS=$Vus",
    "-e", "POOL=$Pool",
    "-e", "HOSTED_REPO=$($seed.hosted)",
    "-e", "PROXY_REPO=$($seed.proxy)",
    "-e", "GROUP_REPO=$($seed.group)",
    "-e", "SMALL_OBJECTS=$($seed.smallObjects)",
    "-e", "SMALL_BYTES=$($seed.smallBytes)",
    "-e", "BIG_PATH=$($seed.bigPath)",
    "-e", "BIG_BYTES=$($seed.bigBytes)",
    "-e", "K6_REPORT_PATH=$k6ReportPath"
  )
  if (-not [string]::IsNullOrWhiteSpace($Duration)) { $k6ArgList += @("-e", "DURATION=$Duration") }
  $k6ArgList += $scenarioScript

  Write-Host "==> 运行 k6 场景 $Scenario（VUS=$Vus，DURATION=$Duration，POOL=$Pool）" -ForegroundColor Cyan
  # 测量窗口从 k6 进程启动起算：包装脚本的构建与启动耗时不算进吞吐分母。
  $k6StartedAt = Get-Date
  $k6Process = Start-Process -FilePath $k6Exe -ArgumentList (Quote-Arguments -Values $k6ArgList) `
    -RedirectStandardOutput $k6Out -RedirectStandardError $k6Err -PassThru -WindowStyle Hidden `
    -WorkingDirectory $repoRoot

  $metricsClient = [System.Net.Http.HttpClient]::new()
  $metricsClient.Timeout = [TimeSpan]::FromSeconds(5)
  $inFlightPeak = 0
  $heapPeak = 0
  $sampleCount = 0
  $firstSamples = $null
  $lastSamples = $null
  while (-not $k6Process.HasExited) {
    try {
      $text = $metricsClient.GetStringAsync($handshake.metricsUrl).GetAwaiter().GetResult()
      $samples = ConvertFrom-PrometheusSamples -Text $text
      if ($samples.Count -gt 0) {
        if ($null -eq $firstSamples) { $firstSamples = $samples }
        $lastSamples = $samples
        $sampleCount++
        $inFlight = Select-SampleValue -Samples $samples -Name "jianartifact_protocol_requests_in_flight"
        if ($null -ne $inFlight -and $inFlight -gt $inFlightPeak) { $inFlightPeak = [long]$inFlight }
        $heap = Select-SampleValue -Samples $samples -Name "jianartifact_runtime_heap_bytes"
        if ($null -ne $heap -and $heap -gt $heapPeak) { $heapPeak = [long]$heap }
      }
    }
    catch {
      # 单次抓取失败不中止压测：采样是旁路观测，丢弃本次样本即可。
    }
    # 采样本身也吃 CPU，留 5ms 间隔：既保持「紧密循环」的时间分辨率，又尽量少扰动被测延迟。
    Start-Sleep -Milliseconds 5
  }
  $k6Process.WaitForExit()
  $k6ExitCode = $k6Process.ExitCode
  $runFinishedAt = Get-Date
  $wallClockSeconds = [math]::Round(($runFinishedAt - $k6StartedAt).TotalSeconds, 3)
  $metricsClient.Dispose()

  $statsAfter = Get-Json -Client $client -Url $handshake.statsUrl
  $client.Dispose()

  $k6Stdout = Read-TextShared -Path $k6Out
  $k6Stderr = Read-TextShared -Path $k6Err
  Write-Host $k6Stdout
  if (-not [string]::IsNullOrWhiteSpace($k6Stderr)) {
    Write-Host $k6Stderr -ForegroundColor DarkYellow
  }
  if ($k6ExitCode -ne 0) { $exitCode = 1 }

  # -------------------------------------------------------------------------
  # 5. 汇总报告
  # -------------------------------------------------------------------------
  $k6Report = $null
  if (Test-Path -LiteralPath $k6ReportPath) {
    $k6Report = Get-Content -LiteralPath $k6ReportPath -Raw | ConvertFrom-Json
  }

  $upstreamBefore = if ($statsBefore) { [long](Get-Property $statsBefore.upstream "getsTotal") } else { $null }
  $upstreamAfter = if ($statsAfter) { [long](Get-Property $statsAfter.upstream "getsTotal") } else { $null }
  $upstreamDelta = $null
  if ($null -ne $upstreamBefore -and $null -ne $upstreamAfter) {
    $upstreamDelta = $upstreamAfter - $upstreamBefore
  }
  $fetchesByPath = @()
  $afterByPath = Get-Property $statsAfter.upstream "getsByPath"
  if ($null -ne $afterByPath) {
    $beforeByPath = Get-Property $statsBefore.upstream "getsByPath"
    foreach ($property in $afterByPath.PSObject.Properties) {
      $beforeCount = 0
      if ($beforeByPath -and $beforeByPath.PSObject.Properties[$property.Name]) {
        $beforeCount = [long]$beforeByPath.PSObject.Properties[$property.Name].Value
      }
      $delta = [long]$property.Value - $beforeCount
      if ($delta -ne 0) {
        $fetchesByPath += [ordered]@{ path = $property.Name; fetches = $delta }
      }
    }
  }

  $latency = [ordered]@{}
  $operations = 0
  $totalBytes = 0
  $k6Metrics = Get-Property $k6Report "metrics"
  if ($null -ne $k6Metrics) {
    foreach ($property in $k6Metrics.PSObject.Properties) {
      $metric = $property.Value
      $latency[$property.Name] = [ordered]@{
        count = Get-Property $metric "count"
        p50   = Get-Property $metric "p50"
        p95   = Get-Property $metric "p95"
        p99   = Get-Property $metric "p99"
        avg   = Get-Property $metric "avg"
        min   = Get-Property $metric "min"
        max   = Get-Property $metric "max"
      }
      $operations += [long](Get-Property $metric "count")
    }
  }
  $k6Counters = Get-Property $k6Report "counters"
  if ($null -ne $k6Counters) {
    foreach ($property in $k6Counters.PSObject.Properties) {
      if ($property.Name -like "*bytes_total") { $totalBytes += [long]$property.Value }
    }
  }

  $memory = Get-Property $statsAfter "memory"
  $heapGrowth = $null
  if ($memory) {
    $heapGrowth = [long](Get-Property $memory "peakHeapAllocBytes") - [long](Get-Property $memory "baseHeapAllocBytes")
  }

  $verdicts = @()
  if ($null -ne $upstreamDelta) {
    if ($Scenario -eq "proxy-singleflight") {
      $verdicts += [ordered]@{
        name     = "同键 N 并发只回源一次"
        expected = 1
        actual   = $upstreamDelta
        ok       = ($upstreamDelta -eq 1)
      }
    }
    if ($Scenario -eq "proxy-cold-hot" -or $Scenario -eq "group-read") {
      $verdicts += [ordered]@{
        name     = "冷键数（= 键池大小）与回源次数一致"
        expected = $Pool
        actual   = $upstreamDelta
        ok       = ($upstreamDelta -eq $Pool)
      }
    }
  }

  $harnessLog = (Read-TextShared -Path $harnessErr).Trim()
  $harnessLogTail = @($harnessLog -split "`r?`n" | Select-Object -Last 5)

  $report = [ordered]@{
    scenario         = $Scenario
    generatedAt      = (Get-Date).ToUniversalTime().ToString("o")
    startedAt        = $k6StartedAt.ToUniversalTime().ToString("o")
    finishedAt       = $runFinishedAt.ToUniversalTime().ToString("o")
    wrapperStartedAt = $runStartedAt.ToUniversalTime().ToString("o")
    wallClockSeconds = $wallClockSeconds
    k6ExitCode       = $k6ExitCode
    coldHot          = $profile.ColdHot
    phases           = $profile.Phases
    parameters       = [ordered]@{
      vus                  = $Vus
      duration             = $Duration
      pool                 = $Pool
      bigBytes             = Get-Property $seed "bigBytes"
      smallObjects         = Get-Property $seed "smallObjects"
      smallBytes           = Get-Property $seed "smallBytes"
      upstreamDelayMillis  = Get-Property $statsAfter.upstream "delayMillis"
      upstreamPayloadBytes = Get-Property $statsAfter.upstream "payloadBytes"
      warmupExcluded       = $true
    }
    environment      = [ordered]@{
      goVersion      = Get-Property $statsAfter "goVersion"
      goToolchain    = Get-GoToolchainVersion -GoExe $goExe
      gomaxprocs     = Get-Property $statsAfter "gomaxprocs"
      numCpu         = Get-Property $statsAfter "numCpu"
      cpu            = Get-CpuDescription
      os             = [System.Environment]::OSVersion.VersionString
      k6Version      = $k6Version
      harnessVersion = Get-Property $handshake "harness"
      harnessRunId   = Get-Property $handshake "runId"
    }
    throughput       = [ordered]@{
      operations        = $operations
      operationsPerSec  = if ($wallClockSeconds -gt 0) { [math]::Round($operations / $wallClockSeconds, 3) } else { $null }
      transferredBytes  = $totalBytes
      megabytesPerSec   = if ($wallClockSeconds -gt 0) { [math]::Round($totalBytes / $wallClockSeconds / 1MB, 3) } else { $null }
      windowSeconds     = $wallClockSeconds
      windowDefinition  = "k6 进程运行区间（含 setup 预热段；预热请求不计入延迟与吞吐分子，故吞吐偏低）"
    }
    latency          = $latency
    errorRate        = Get-Property (Get-Property $k6Report "rates") "errors"
    errorRateUnit    = "0..1 之间的分数（不是百分比）"
    failureStatus    = [ordered]@{
      metric = "error_status_code"
      count  = Get-Property (Get-Property (Get-Property $k6Report "metrics") "error_status_code") "count"
      min    = Get-Property (Get-Property (Get-Property $k6Report "metrics") "error_status_code") "min"
      max    = Get-Property (Get-Property (Get-Property $k6Report "metrics") "error_status_code") "max"
      note   = "失败请求的状态码：count 为失败次数（0 即全部成功），min / max 为失败状态码区间"
    }
    memory           = [ordered]@{
      baseHeapAllocBytes = Get-Property $memory "baseHeapAllocBytes"
      peakHeapAllocBytes = Get-Property $memory "peakHeapAllocBytes"
      growthBytes        = $heapGrowth
      sysBytes           = Get-Property $memory "sysBytes"
      gcCount            = Get-Property $memory "gcCount"
      goroutines         = Get-Property $memory "goroutines"
      note               = "堆峰值由 harness 进程自采（200ms 一次）；增长 = 峰值 - 采样基线（基线取自播种后一次 GC）"
    }
    upstream         = [ordered]@{
      getsTotalBefore = $upstreamBefore
      getsTotalAfter  = $upstreamAfter
      fetches         = $upstreamDelta
      fetchesByPath   = $fetchesByPath
      headsTotal      = Get-Property $statsAfter.upstream "headsTotal"
    }
    metricsSnapshot  = [ordered]@{
      samples              = $sampleCount
      sampleIntervalMillis = 5
      inFlightPeak         = $inFlightPeak
      heapBytesPeakSampled = $heapPeak
      before               = if ($firstSamples) { ConvertTo-MetricsView -Samples $firstSamples } else { $null }
      after                = if ($lastSamples) { ConvertTo-MetricsView -Samples $lastSamples } else { $null }
      note                 = "直方图 _bucket 为累计桶、单位秒；avgMillis 由 _sum/_count 推导"
    }
    verdicts         = $verdicts
    decisions        = Get-Property $k6Report "notes"
    reference        = Get-Property $k6Report "reference"
    artifacts        = [ordered]@{
      k6Report      = (Split-Path -Leaf $k6ReportPath)
      reportFile    = (Split-Path -Leaf $finalReportPath)
      harnessStderr = $harnessLogTail
    }
  }

  $report | ConvertTo-Json -Depth 12 | Set-Content -LiteralPath $finalReportPath -Encoding utf8

  # -------------------------------------------------------------------------
  # 6. 控制台摘要（中文）：关键数字与判定
  # -------------------------------------------------------------------------
  Write-Host ""
  Write-Host "==> 基线摘要（$Scenario）" -ForegroundColor Green
  foreach ($name in $latency.Keys) {
    $m = $latency[$name]
    if ($name -eq "error_status_code") {
      # 该指标记录的是失败请求的状态码，不是耗时：单独渲染，避免被读成毫秒。
      Write-Host ("    {0}: 失败次数={1} 状态码区间={2}..{3}" -f $name, $m.count, $m.min, $m.max)
      continue
    }
    Write-Host ("    {0}: count={1} p50={2}ms p95={3}ms p99={4}ms" -f $name, $m.count, $m.p50, $m.p95, $m.p99)
  }
  Write-Host ("    吞吐：{0} ops/s，{1} MB/s（口径 {2}s）" -f `
      $report.throughput.operationsPerSec, $report.throughput.megabytesPerSec, $wallClockSeconds)
  Write-Host ("    错误率：{0}" -f $report.errorRate)
  Write-Host ("    /metrics 在途并发峰值：{0}（采样 {1} 次）" -f $inFlightPeak, $sampleCount)
  Write-Host ("    堆峰值 {0} 字节，采样基线 {1} 字节，增长 {2} 字节" -f `
      $report.memory.peakHeapAllocBytes, $report.memory.baseHeapAllocBytes, $heapGrowth)
  Write-Host ("    桩上游回源次数：{0}" -f $upstreamDelta)
  foreach ($verdict in $verdicts) {
    $mark = if ($verdict.ok) { "通过" } else { "不通过" }
    $color = if ($verdict.ok) { "Green" } else { "Red" }
    Write-Host ("    判定（{0}）：{1}，预期 {2}、实测 {3}" -f $mark, $verdict.name, $verdict.expected, $verdict.actual) `
      -ForegroundColor $color
  }
  Write-Host "==> 报告：$finalReportPath" -ForegroundColor Green
  if ($k6ExitCode -ne 0) {
    Write-Host "k6 退出码 $k6ExitCode：请查看上方 k6 输出。" -ForegroundColor Red
  }
}
finally {
  if ($k6Process -and -not $k6Process.HasExited) {
    try { $k6Process.Kill($true) } catch { }
  }
  if ($harnessProcess) { Invoke-GracefulStop -Process $harnessProcess -ShutdownUrl $shutdownUrl }
  if (-not $KeepArtifacts) {
    Remove-Item -LiteralPath $tempDir -Recurse -Force -ErrorAction SilentlyContinue
  }
  else {
    Write-Host "临时目录已保留：$tempDir" -ForegroundColor DarkYellow
  }
}

exit $exitCode
