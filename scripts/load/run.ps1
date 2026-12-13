#Requires -Version 7.0
<#
.SYNOPSIS
  JianArtifact 真实服务 HTTP 压测一键复跑（k6）。

.DESCRIPTION
  一条命令完成：构建 dev-only 压测 harness → 启动并等待就绪 → 跑 k6 场景 →
  期间紧密采样 /metrics（含在途并发峰值）→ 采集桩上游回源计数前后值 →
  写出结构化基线报告到 dist/load-reports/<场景>-<时间戳>.json → 收尾清理。

  报告只作本轮基线证据：不设阈值、不进质量门禁、不承诺跨机数字。

  与 scripts/load/run.sh 的差异（字段名与语义等价，实现不同源，详见 docs/OPERATIONS.md §8.3）：
  本脚本额外记录 CPU 型号与 os 版本串，harness 日志尾部取 5 行（run.sh 取 3 行），
  其余字段一致；吞吐分母两脚本同为「测量窗口」（k6 报告里的 window.seconds）。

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
# 不补引号会让带空格的路径（例如用户名含空格的临时目录、含空格的 -ReportDir）被拆成两个参数。
# 反斜杠遵循 CRT 的解析规则：只有紧邻引号（含我们补的收尾引号）的反斜杠串才需要加倍，
# 其余反斜杠原样保留——把每个反斜杠都翻倍会把 Windows 路径分隔符写坏。
function Quote-Argument {
  param([string]$Value)
  if ($Value -notmatch '[\s"]') {
    return $Value
  }
  # 先处理「反斜杠串 + 引号」：反斜杠加倍、引号转义（反斜杠串可以为空，即裸引号）。
  $escaped = $Value -replace '(\\*)"', '$1$1\"'
  # 末尾的反斜杠串紧邻收尾引号，同样必须加倍。
  $escaped = $escaped -replace '(\\+)$', '$1$1'
  return '"' + $escaped + '"'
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

# Invoke-GracefulStop 先请求 harness 优雅关停，超时后再强制结束进程；返回关停结果，
# 供报告记录「是否走到强杀」。
# Windows 下无法向子进程发 SIGTERM，因此由 harness 提供同一条取消路径的 HTTP 入口。
# 等待预算默认 30s：必须大于 harness 自身的 20s 优雅关停预算（httpServer.Shutdown 的
# shutdownCtx），否则会把「正在正常收尾」误判成需要强杀。
function Invoke-GracefulStop {
  param($Process, [string]$ShutdownUrl, [int]$TimeoutMs = 30000)
  $result = [ordered]@{
    requested    = $false
    exited       = $false
    waitedMillis = 0
    forced       = $false
    budgetMillis = $TimeoutMs
    note         = "先 POST 关停端点，等待 ${TimeoutMs}ms 后仍存活则强杀"
  }
  if ($null -eq $Process) { return $result }
  if ($Process.HasExited) {
    $result.exited = $true
    return $result
  }
  if (-not [string]::IsNullOrWhiteSpace($ShutdownUrl)) {
    try {
      $client = [System.Net.Http.HttpClient]::new()
      $client.Timeout = [TimeSpan]::FromSeconds(3)
      # 端点返回 202 即已受理；随后进程自行走完优雅关停（关库、回收临时数据目录）。
      $client.PostAsync($ShutdownUrl, $null).GetAwaiter().GetResult() | Out-Null
      $client.Dispose()
      $result.requested = $true
    }
    catch {
      Write-Host "优雅关停请求未送达（$($_.Exception.Message)），改为强制结束进程。" -ForegroundColor DarkYellow
    }
  }
  $stopwatch = [System.Diagnostics.Stopwatch]::StartNew()
  $exited = $Process.WaitForExit($TimeoutMs)
  $stopwatch.Stop()
  $result.waitedMillis = [int]$stopwatch.ElapsedMilliseconds
  $result.exited = $exited
  if (-not $exited) {
    Write-Host "harness 未在 $($TimeoutMs / 1000) 秒内退出，强制结束。" -ForegroundColor DarkYellow
    try { $Process.Kill($true) } catch { }
    $result.forced = $true
  }
  return $result
}

# Remove-EnvironmentPaths 去掉文本里的主机绝对路径：报告可能包含 harness 的日志尾部，
# 其中带有本次运行的数据目录（临时目录）绝对路径。先替换本次运行已知的目录（反斜杠与
# 正斜杠两种写法都试），再兜底抹掉 Windows 盘符路径与常见 POSIX 家目录 / 临时目录前缀。
function Remove-EnvironmentPaths {
  param([string]$Text, [string[]]$Roots)
  if ([string]::IsNullOrEmpty($Text)) { return $Text }
  $cleaned = $Text
  foreach ($root in $Roots) {
    if (-not [string]::IsNullOrWhiteSpace($root)) {
      $cleaned = $cleaned.Replace($root, "<临时目录>")
      $cleaned = $cleaned.Replace($root.Replace('\', '/'), "<临时目录>")
    }
  }
  # 盘符规则要求前面不是字母数字，否则会把 URL 里的 "http:/" 误判成盘符路径。
  $cleaned = $cleaned -replace '(?<![A-Za-z0-9])[A-Za-z]:[/\\][^\s"'']*', '<本机路径>'
  $cleaned = $cleaned -replace '/(?:home|Users|tmp|private/var|var/folders)/[^\s"'']*', '<本机路径>'
  return $cleaned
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

# Invoke-GitCapture 执行一条 git 命令并返回 stdout（失败返回 $null）：报告字段允许缺失，
# 但不允许编造；git 不在、不是工作区、命令失败都落到 null 上。
function Invoke-GitCapture {
  param([string]$GitExe, [string[]]$Arguments)
  try {
    $LASTEXITCODE = 0
    $output = & $GitExe @Arguments 2>$null
    if ($LASTEXITCODE -ne 0) { return $null }
    return (($output | ForEach-Object { "$_" }) -join "`n").Trim()
  }
  catch {
    return $null
  }
}

# Get-GitProvenance 采集构建工作区的来源标识：git 短 commit、分支、是否 dirty（含脏条目数）。
# dirty 的统计范围是整个仓库工作区**并含未跟踪文件**：报告里的数字要能对上源码，
# 而「工作区与 commit 不完全一致」正是最需要看到的信号。只记条数、不记文件名，
# 避免把本机路径或私有文件名带进报告。git 不可用时四个字段全为 null。
function Get-GitProvenance {
  param([string]$Root)
  $result = [ordered]@{ commit = $null; branch = $null; dirty = $null; dirtyEntries = $null }
  $git = Get-Command git -ErrorAction SilentlyContinue
  if (-not $git) { return $result }
  $commit = Invoke-GitCapture -GitExe $git.Source -Arguments @("-C", $Root, "rev-parse", "--short", "HEAD")
  $branch = Invoke-GitCapture -GitExe $git.Source -Arguments @("-C", $Root, "rev-parse", "--abbrev-ref", "HEAD")
  $status = Invoke-GitCapture -GitExe $git.Source -Arguments @("-C", $Root, "status", "--porcelain")
  if (-not [string]::IsNullOrWhiteSpace($commit)) { $result.commit = $commit }
  if (-not [string]::IsNullOrWhiteSpace($branch)) { $result.branch = $branch }
  if ($null -ne $status) {
    $entries = @($status -split "`r?`n" | Where-Object { $_.Trim() -ne "" })
    $result.dirtyEntries = $entries.Count
    $result.dirty = ($entries.Count -gt 0)
  }
  return $result
}

# Get-FailureRecords 从 k6 的 stdout / stderr 里收集失败取证行（格式见 scripts/load/lib.js）：
#   LOADHARNESS_FAILURE|<status>|<path>|<bodySnippet>
# 标记之后是三个字段；k6 的 console.log 走 stderr，并被日志层包了一层
# time=… level=… msg="…" source=console，因此按标记截取、再去掉日志层的收尾。
# 同三元组按出现条数聚合（count）。
function Get-FailureRecords {
  param([string[]]$Texts)
  $records = [ordered]@{}
  foreach ($text in $Texts) {
    if ([string]::IsNullOrWhiteSpace($text)) { continue }
    foreach ($line in ($text -split "`r?`n")) {
      $marker = $line.IndexOf("LOADHARNESS_FAILURE|", [System.StringComparison]::Ordinal)
      if ($marker -lt 0) { continue }
      $rest = $line.Substring($marker + "LOADHARNESS_FAILURE|".Length)
      # 日志层收尾：可能带一个收尾引号与 source=console。
      $rest = $rest -replace '"?\s*source=console\s*$', ""
      $rest = $rest.TrimEnd('"')
      # 只切三份：第三份是响应体片段整段保留（正常不含竖线，异常时也不至于把字段错位）。
      $parts = $rest -split '\|', 3
      if ($parts.Count -lt 3) { continue }
      # 状态码必须是数字：异常行宁可跳过，也不把半截文本塞进报告的结构化字段。
      $status = 0
      if (-not [int]::TryParse($parts[0], [ref]$status)) { continue }
      # 路径与正文再过一遍本脚本的脱敏（报告不得含本机绝对路径），并中和 JSON 分隔符。
      $path = (Remove-EnvironmentPaths -Text $parts[1] -Roots @($tempDir, $dataDir)) -replace '\\', '/' -replace '"', "'"
      $snippet = (Remove-EnvironmentPaths -Text $parts[2] -Roots @($tempDir, $dataDir)) -replace '\\', '/' -replace '"', "'"
      $key = "$status|$path|$snippet"
      if ($records.Contains($key)) {
        $records[$key].count += 1
      }
      else {
        $records[$key] = [ordered]@{ status = $status; path = $path; bodySnippet = $snippet; count = 1 }
      }
    }
  }
  return @($records.Values)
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
  #    先采集构建工作区的来源标识，再用 -ldflags 注入二进制：握手行与 /stats 因此带上
  #    「这份二进制由哪个 commit / 分支编译」，报告可与包装脚本的采集值互相核对。
  #    采集在构建命令之前完成：报告描述的是「被编译进去的那份源码状态」，
  #    而注入必须发生在编译之前；go build 不修改工作区，故与构建后采集等价。
  # -------------------------------------------------------------------------
  $provenance = Get-GitProvenance -Root $serverRoot
  $ldflags = @()
  if ($null -ne $provenance.commit) { $ldflags += "-X main.buildCommit=$($provenance.commit)" }
  if ($null -ne $provenance.branch) { $ldflags += "-X main.buildBranch=$($provenance.branch)" }
  if ($null -ne $provenance.dirty) { $ldflags += "-X main.buildDirty=$($provenance.dirty.ToString().ToLowerInvariant())" }
  $buildArgs = @("build")
  if ($ldflags.Count -gt 0) { $buildArgs += @("-ldflags", ($ldflags -join " ")) }
  $buildArgs += @("-o", $harnessExe, "./cmd/loadharness")

  Write-Host "==> 构建压测 harness（dev-only，不进发布产物）" -ForegroundColor Cyan
  Push-Location $serverRoot
  try {
    & $goExe @buildArgs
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
  # 非 2xx 的响应体取证行由 k6 打到 stderr（console.log 走 stderr），这里聚合成报告字段。
  # 外层 @() 保证「零失败」时得到空数组而不是 $null：报告里 failures 恒为数组。
  $failures = @(Get-FailureRecords -Texts @($k6Stdout, $k6Stderr))
  Write-Host $k6Stdout
  if (-not [string]::IsNullOrWhiteSpace($k6Stderr)) {
    Write-Host $k6Stderr -ForegroundColor DarkYellow
  }
  if ($k6ExitCode -ne 0) { $exitCode = 1 }

  # 关停 harness 并记录「是否走到强杀」：等待预算 30s > harness 自身的 20s 优雅关停预算，
  # 否则会把正在正常收尾的进程误判成需要强杀。放在写报告之前，
  # 报告因此带得上本次收尾的真实结果（finally 只做异常路径兜底）。
  $shutdown = Invoke-GracefulStop -Process $harnessProcess -ShutdownUrl $shutdownUrl
  $harnessStoppedAt = (Get-Date).ToUniversalTime().ToString("o")

  # -------------------------------------------------------------------------
  # 5. 汇总报告
  # -------------------------------------------------------------------------
  $k6Report = $null
  if (Test-Path -LiteralPath $k6ReportPath) {
    $k6Report = Get-Content -LiteralPath $k6ReportPath -Raw | ConvertFrom-Json
  }

  $upstreamBeforeStats = Get-Property $statsBefore "upstream"
  $upstreamAfterStats = Get-Property $statsAfter "upstream"
  $upstreamBefore = Get-Property $upstreamBeforeStats "getsTotal"
  $upstreamAfter = Get-Property $upstreamAfterStats "getsTotal"
  $upstreamDelta = $null
  if ($null -ne $upstreamBefore -and $null -ne $upstreamAfter) {
    $upstreamDelta = [long]$upstreamAfter - [long]$upstreamBefore
  }
  $fetchesByPath = @()
  $afterByPath = Get-Property $upstreamAfterStats "getsByPath"
  if ($null -ne $afterByPath) {
    $beforeByPath = Get-Property $upstreamBeforeStats "getsByPath"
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
  $operations = [long](Get-Property $k6Report "operations")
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
  if ($Scenario -eq "proxy-singleflight" -or $Scenario -eq "proxy-cold-hot" -or $Scenario -eq "group-read") {
    if ($Scenario -eq "proxy-singleflight") {
      $verdicts += [ordered]@{
        name     = "同键 N 并发只回源一次"
        expected = 1
        actual   = $upstreamDelta
        ok       = ($null -ne $upstreamDelta -and $upstreamDelta -eq 1)
      }
    }
    if ($Scenario -eq "proxy-cold-hot" -or $Scenario -eq "group-read") {
      $verdicts += [ordered]@{
        name     = "冷键数（= 键池大小）与回源次数一致"
        expected = $Pool
        actual   = $upstreamDelta
        ok       = ($null -ne $upstreamDelta -and $upstreamDelta -eq $Pool)
      }
    }
  }

  $harnessLog = (Read-TextShared -Path $harnessErr).Trim()
  # harness 日志尾部进报告，先把主机绝对路径（本次运行的数据目录等）脱敏。
  $harnessLogTail = @(
    (Remove-EnvironmentPaths -Text $harnessLog -Roots @($tempDir, $dataDir)) -split "`r?`n" |
      Select-Object -Last 5
  )

  # 吞吐分母：测量窗口 = k6 报告里的 window.seconds（sum(iteration_duration)/VUS），
  # 两脚本同一定义；取不到时退回 k6 全程（wallClockSeconds）并在报告里标明来源，不静默换口径。
  $windowSeconds = Get-Property (Get-Property $k6Report "window") "seconds"
  $windowSource = "k6_iteration_duration"
  $windowDefinition = Get-Property (Get-Property $k6Report "window") "definition"
  if ($null -eq $windowSeconds -or [double]$windowSeconds -le 0) {
    $windowSeconds = $wallClockSeconds
    $windowSource = "fallback_wall_clock"
  }
  if ([string]::IsNullOrWhiteSpace($windowDefinition)) {
    $windowDefinition = "测量窗口 = sum(iteration_duration)/VUS；本次 k6 报告未提供该字段，已退回 k6 全程口径"
  }
  $wallClockOpsPerSec = if ($wallClockSeconds -gt 0) { [math]::Round($operations / $wallClockSeconds, 3) } else { $null }

  # 预热口径取自 k6 报告（按场景取真值：单飞不预热、proxy / group 只预热 hosted 成员）。
  $k6Warmup = Get-Property $k6Report "warmup"

  # 退出码语义（两脚本一致，见 docs/OPERATIONS.md §8.3）：
  # 0 成功；1 k6 自身失败；2 参数 / 环境错误；3 装置启动失败；4 判定不通过；5 报告自检失败。
  # 判定不通过 = 无测量样本、错误率缺失或非零，或存在 ok=false 的判定。
  $verdictFailed = @($verdicts | Where-Object { -not $_.ok }).Count -gt 0
  $errorRateValue = Get-Property (Get-Property $k6Report "rates") "errors"
  $errorRateInvalid = ($null -eq $errorRateValue) -or ([double]$errorRateValue -ne 0)
  if ($exitCode -eq 0 -and ($verdictFailed -or $errorRateInvalid -or $operations -le 0)) { $exitCode = 4 }

  # 报告生成时刻只取一次：顶层 generatedAt 与 timeline.reportGeneratedAt 是同源同值的别名。
  $generatedAt = (Get-Date).ToUniversalTime().ToString("o")

  $report = [ordered]@{
    scenario         = $Scenario
    generatedAt      = $generatedAt
    startedAt        = $k6StartedAt.ToUniversalTime().ToString("o")
    finishedAt       = $runFinishedAt.ToUniversalTime().ToString("o")
    wrapperStartedAt = $runStartedAt.ToUniversalTime().ToString("o")
    wallClockSeconds = $wallClockSeconds
    k6ExitCode       = $k6ExitCode
    exitCode         = $exitCode
    exitCodeNote     = "0 成功；1 k6 失败；2 参数/环境错误；3 装置启动失败；4 判定不通过；5 报告自检失败（自检在本报告写盘后进行，故本字段不含 5）"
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
      # 预热口径取 k6 报告的真值，不写死：单飞场景刻意不预热。
      warmupPerformed      = Get-Property $k6Warmup "performed"
      warmupExcluded       = Get-Property $k6Warmup "excluded"
      warmupDetail         = Get-Property $k6Warmup "detail"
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
    # 构建溯源：这份报告的数字由哪份源码编译出来的 harness 产出。
    # harnessBuild* 是包装脚本在构建工作区采集的真值；harnessSelfReported* 是 harness
    # 自己经 -ldflags 注入后回报的同一组值（握手行 build 字段），两者不一致即说明注入未生效。
    provenance       = [ordered]@{
      harnessBuildCommit       = $provenance.commit
      harnessBuildBranch       = $provenance.branch
      harnessBuildDirty        = $provenance.dirty
      harnessBuildDirtyEntries = $provenance.dirtyEntries
      harnessSelfReportedCommit = Get-Property (Get-Property $handshake "build") "commit"
      harnessSelfReportedBranch = Get-Property (Get-Property $handshake "build") "branch"
      harnessSelfReportedDirty  = Get-Property (Get-Property $handshake "build") "dirty"
      note                     = "来源标识在构建 harness 前从构建工作区（apps/server 所属仓库）采集；dirty 含未跟踪文件，只记条数不记文件名。git 不可用或非工作区时字段为 null。harnessSelfReported* 取自握手行，是 -ldflags 注入的同一组值，用于核对注入是否生效"
    }
    # 运行时间线：按发生顺序汇总本次运行的所有时间点（UTC）与两种时长口径。
    # 其中 wrapperStartedAt / k6StartedAt / k6FinishedAt / reportGeneratedAt / wallClockSeconds
    # 与顶层同名字段同源同值（这里是别名，便于一次性读取）；harnessStartedAt 来自 harness 自检
    # 快照、harnessStoppedAt 由包装脚本在关停后记录。
    timeline         = [ordered]@{
      wrapperStartedAt         = $runStartedAt.ToUniversalTime().ToString("o")
      harnessStartedAt         = Get-Property $statsAfter "startedAt"
      k6StartedAt              = $k6StartedAt.ToUniversalTime().ToString("o")
      k6FinishedAt             = $runFinishedAt.ToUniversalTime().ToString("o")
      harnessStoppedAt         = $harnessStoppedAt
      reportGeneratedAt        = $generatedAt
      wallClockSeconds         = $wallClockSeconds
      measurementWindowSeconds = $windowSeconds
      note                     = "时间线为 UTC；wallClockSeconds 是 k6 进程运行区间（含启动与 setup 预热），measurementWindowSeconds 是吞吐分母口径（sum(iteration_duration)/VUS），两者不可混用"
    }
    throughput       = [ordered]@{
      operations        = $operations
      # 主口径 = 测量窗口（见下）；ops/s 与 MB/s 都按它算。
      operationsPerSec  = if ($windowSeconds -gt 0) { [math]::Round($operations / $windowSeconds, 3) } else { $null }
      transferredBytes  = $totalBytes
      megabytesPerSec   = if ($windowSeconds -gt 0) { [math]::Round($totalBytes / $windowSeconds / 1MB, 3) } else { $null }
      windowSeconds     = $windowSeconds
      windowSource      = $windowSource
      windowDefinition  = $windowDefinition
      # 参考口径：k6 进程运行区间（含启动与 setup 预热），据此算出的吞吐会偏低，仅作对照。
      wallClockSeconds       = $wallClockSeconds
      wallClockOperationsPerSec = $wallClockOpsPerSec
      wallClockDefinition    = "k6 进程运行区间，含进程启动与 setup 预热段，故吞吐偏低；两脚本同一定义"
    }
    latency          = $latency
    errorRate        = Get-Property (Get-Property $k6Report "rates") "errors"
    errorRateUnit    = "0..1 之间的分数（不是百分比）"
    # 装置装配差异随报告一起走：这份数字「代表什么」不能只留在脚本注释里（C5）。
    # 与 apps/server/cmd/loadharness/main.go 的包注释、docs/OPERATIONS.md §8.4 同源维护。
    assemblyNotes    = @(
      "写路径钩子已按生产接齐：发布账号策略、仓库存储配额（含提交点复检与早拒计数）、审计",
      "未装配：写入冻结（未冻结时是空操作）、管理面安全审计、主机名白名单、回源令牌、blob 可写就绪自检",
      "未装配仪表盘 RecordProtocol 与下载计量 RecordDownload：二者是内存累计 + 定时落库（非同步写库），对延迟影响很小，但生产每次协议请求会多一次互斥锁 + 计数，故本报告延迟略偏乐观",
      "协议路由只挂 Raw（含 Maven 包装）到 /repository 前缀，未挂 npm / OCI / cargo / pypi / goproxy / nuget",
      "harness 为 dev-only 进程内装配，数据面走真实 SQLite 与 blob，但仓库 / ACL / 令牌由进程内直接播种"
    )
    failureStatus    = [ordered]@{
      metric = "error_status_code"
      count  = Get-Property (Get-Property (Get-Property $k6Report "metrics") "error_status_code") "count"
      min    = Get-Property (Get-Property (Get-Property $k6Report "metrics") "error_status_code") "min"
      max    = Get-Property (Get-Property (Get-Property $k6Report "metrics") "error_status_code") "max"
      note   = "失败请求的状态码：count 为失败次数（0 即全部成功），min / max 为失败状态码区间；无失败样本时 count 为 0 而 min / max 为 null"
    }
    # 非 2xx 的响应体取证（本次新增）：下次再出现 500 / 404 时，报告直接给出服务端错误文案。
    failures         = $failures
    failuresNote     = "非 2xx 时由 k6 侧输出 LOADHARNESS_FAILURE 行（见 scripts/load/lib.js），包装脚本聚合成该数组：count 是三元组被记录的条数（k6 侧按 VU 去重，每 VU 每种组合最多一条，故并发下可能小于真实次数——真实失败总数以 failureStatus.count 与 errorRate 为准）；bodySnippet 是响应体头部（截断到 500 字符，已去掉本机路径与凭据痕迹，二进制正文按 UTF-8 解码，无正文时为空串）；全部成功时该数组为空"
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
      # 收尾结果：forced 为真表示走到了强杀（说明现场没能在预算内优雅退出）。
      shutdown      = $shutdown
    }
  }

  $report | ConvertTo-Json -Depth 12 | Set-Content -LiteralPath $finalReportPath -Encoding utf8

  # 报告自检：写出的文件必须能被重新解析成 JSON，否则按装置缺陷处理（退出码 5）。
  # 坏报告不当作证据；失败时仍保留文件与临时目录，便于排查。
  $reportSelfCheckOK = $true
  try {
    $null = Get-Content -LiteralPath $finalReportPath -Raw | ConvertFrom-Json
  }
  catch {
    $reportSelfCheckOK = $false
    Write-Host "错误：报告不是合法 JSON：$finalReportPath（$($_.Exception.Message)）" -ForegroundColor Red
  }
  if (-not $reportSelfCheckOK) { $exitCode = 5 }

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
  Write-Host ("    吞吐：{0} ops/s，{1} MB/s（测量窗口 {2}s，来源 {3}）" -f `
      $report.throughput.operationsPerSec, $report.throughput.megabytesPerSec, $windowSeconds, $windowSource)
  Write-Host ("    参考口径（k6 全程 {0}s）：{1} ops/s" -f $wallClockSeconds, $wallClockOpsPerSec)
  if ($failures.Count -gt 0) {
    # 失败取证：k6 已把原文打到 stderr，这里再给一条汇总，避免被 k6 输出淹没。
    Write-Host ("    失败取证：{0} 条（status / path / 次数 / 响应体片段）" -f $failures.Count) -ForegroundColor Red
    foreach ($failure in $failures) {
      Write-Host ("      {0} {1} ×{2}" -f $failure.status, $failure.path, $failure.count) -ForegroundColor Red
      if (-not [string]::IsNullOrWhiteSpace($failure.bodySnippet)) {
        Write-Host ("        片段：{0}" -f $failure.bodySnippet) -ForegroundColor DarkRed
      }
    }
  }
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
  Write-Host ("    收尾：优雅关停等待 {0}ms，强杀={1}" -f $shutdown.waitedMillis, $shutdown.forced)
  Write-Host "==> 报告：$finalReportPath" -ForegroundColor Green
  if ($reportSelfCheckOK) {
    Write-Host ("    JSON 自检通过（ConvertFrom-Json）：{0}" -f (Split-Path -Leaf $finalReportPath))
  }
  else {
    Write-Host "    JSON 自检失败：报告不是合法 JSON（退出码 5）。" -ForegroundColor Red
  }
  if ($k6ExitCode -ne 0) {
    Write-Host "k6 退出码 $k6ExitCode：请查看上方 k6 输出。" -ForegroundColor Red
  }
  if ($exitCode -eq 4) {
    Write-Host "判定不通过（退出码 4）：测量样本、错误率或回源证据未满足要求，详见上方摘要与报告。" -ForegroundColor Red
  }
}
finally {
  if ($k6Process -and -not $k6Process.HasExited) {
    try { $k6Process.Kill($true) } catch { }
  }
  # 正常路径已在写报告前关停；这里只兜底异常退出路径（失败时也要把进程收干净）。
  if ($harnessProcess -and -not $harnessProcess.HasExited) {
    Invoke-GracefulStop -Process $harnessProcess -ShutdownUrl $shutdownUrl | Out-Null
  }
  if (-not $KeepArtifacts) {
    Remove-Item -LiteralPath $tempDir -Recurse -Force -ErrorAction SilentlyContinue
  }
  else {
    Write-Host "临时目录已保留：$tempDir" -ForegroundColor DarkYellow
    Write-Host "注意：其中 harness.stdout.log 含本次运行的临时令牌（仅本机临时进程有效），外发前请先剔除。" -ForegroundColor DarkYellow
  }
}

exit $exitCode
