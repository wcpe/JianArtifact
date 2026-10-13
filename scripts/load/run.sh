#!/usr/bin/env bash
# JianArtifact 真实服务 HTTP 压测一键复跑（FR-150，k6）——Linux / macOS 版。
#
# 与 scripts/load/run.ps1 同流程、同报告字段（Windows 下请优先用 .ps1）：
#   构建 dev-only 压测 harness → 启动并等待就绪 → 跑 k6 场景 →
#   期间紧密采样 /metrics（含在途并发峰值）→ 采集桩上游回源计数前后值 →
#   写出结构化基线报告到 dist/load-reports/<场景>-<时间戳>.json → 收尾清理。
#
# 报告只作本轮基线证据：不设阈值、不进质量门禁、不承诺跨机数字。
#
# 用法：
#   scripts/load/run.sh --scenario hosted-mixed --vus 16 --duration 30s
#   K6_BIN=/opt/k6/k6 scripts/load/run.sh -s proxy-singleflight
set -euo pipefail

usage() {
  cat <<'EOF'
用法：run.sh --scenario <场景> [选项]

场景：
  hosted-mixed         hosted 小文件并发混合读写
  hosted-large         hosted 大文件流式上传 / 下载
  proxy-cold-hot       proxy 冷回源 vs 热命中
  proxy-singleflight   proxy 同键并发首拉（single-flight 合并）
  group-read           group 聚合读

选项：
  -s, --scenario <名>      场景名（必填）
  -v, --vus <N>            并发度（默认按场景：hosted-large 为 2，其余 16）
  -d, --duration <时长>    压测时长（默认 30s；singleflight 场景忽略）
  -p, --pool <N>           键池大小 = 预期冷回源次数（默认 32）
      --harness-args <串>  额外透传给 harness 的参数
      --k6 <路径>          k6 可执行文件（默认取 $K6_BIN，再找 PATH）
      --report-dir <目录>  报告目录（默认 <仓库根>/dist/load-reports）
      --keep-artifacts     保留临时目录（排查用）
  -h, --help               显示本帮助
EOF
}

# fail 输出中文错误并按约定退出码结束（2 参数/环境错误，3 装置启动失败）。
fail() {
  echo "错误：$1" >&2
  exit "${2:-2}"
}

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
server_root="$repo_root/apps/server"
report_dir="$repo_root/dist/load-reports"

scenario=""
vus=0
duration=""
pool=0
harness_args=""
k6_explicit=""
keep_artifacts=0

while [ $# -gt 0 ]; do
  case "$1" in
  -s | --scenario)
    scenario="${2:-}"
    shift 2
    ;;
  -v | --vus)
    vus="${2:-}"
    shift 2
    ;;
  -d | --duration)
    duration="${2:-}"
    shift 2
    ;;
  -p | --pool)
    pool="${2:-}"
    shift 2
    ;;
  --harness-args)
    harness_args="${2:-}"
    shift 2
    ;;
  --k6)
    k6_explicit="${2:-}"
    shift 2
    ;;
  --report-dir)
    report_dir="${2:-}"
    shift 2
    ;;
  --keep-artifacts)
    keep_artifacts=1
    shift
    ;;
  -h | --help)
    usage
    exit 0
    ;;
  *)
    echo "错误：未知参数 $1" >&2
    usage >&2
    exit 2
    ;;
  esac
done

# 场景档案：默认并发度、时长、冷 / 热维度与 harness 参数补充。
scenario_vus=16
scenario_duration="30s"
scenario_cold_hot=""
scenario_phases=""
scenario_harness_args=""
case "$scenario" in
hosted-mixed)
  scenario_cold_hot="无（hosted 本地读写）"
  scenario_phases='["read","write"]'
  ;;
hosted-large)
  scenario_vus=2
  scenario_cold_hot="无（hosted 大文件流式）"
  scenario_phases='["upload-big","download-big"]'
  ;;
proxy-cold-hot)
  scenario_cold_hot="冷回源（首次）+ 热命中（二次）"
  scenario_phases='["cold","hot"]'
  ;;
proxy-singleflight)
  scenario_duration=""
  scenario_cold_hot="冷（同键并发首拉，single-flight 合并）"
  scenario_phases='["singleflight-first-pull"]'
  # 单飞要成立，冷回源窗口必须宽于并发请求的到达间隔：默认把桩上游延迟放大到 300ms。
  scenario_harness_args="-upstream-delay 300ms"
  ;;
group-read)
  scenario_cold_hot="冷（proxy 成员首次聚合读）+ 热（hosted 成员直通与缓存命中）"
  scenario_phases='["hosted-member","proxy-member-cold","proxy-member-hot"]'
  ;;
"")
  usage >&2
  fail "缺少 --scenario 参数" 2
  ;;
*)
  fail "未知场景：$scenario" 2
  ;;
esac

# 数值参数校验：非法输入直接报错，不做静默回退。
case "$vus" in
"" | *[!0-9]*) fail "--vus 必须是整数：$vus" 2 ;;
esac
case "$pool" in
"" | *[!0-9]*) fail "--pool 必须是整数：$pool" 2 ;;
esac
if [ "$vus" -le 0 ]; then vus="$scenario_vus"; fi
if [ -z "$duration" ]; then duration="$scenario_duration"; fi
if [ "$pool" -le 0 ]; then pool=32; fi

# 解析 k6：显式参数 > $K6_BIN > PATH。
k6_exe=""
for candidate in "$k6_explicit" "${K6_BIN:-}"; do
  if [ -n "$candidate" ]; then
    if [ -x "$candidate" ]; then
      k6_exe="$candidate"
      break
    fi
    fail "指定的 k6 不存在或不可执行：$candidate" 2
  fi
done
if [ -z "$k6_exe" ]; then
  k6_exe="$(command -v k6 || true)"
fi
if [ -z "$k6_exe" ]; then
  cat >&2 <<'EOF'
错误：未找到 k6。请任选一种方式提供：
  1) 设置环境变量后复跑（便携版解压即可用）：
       K6_BIN=<解压目录>/k6 scripts/load/run.sh --scenario <场景>
  2) 用参数显式指定：
       scripts/load/run.sh --scenario <场景> --k6 <解压目录>/k6
  3) 安装到 PATH：macOS 用 brew install k6；Debian/Ubuntu 见 k6 官方安装文档
本仓库基线使用 k6 v2.3（主版本 2）；换主版本需在报告里注明，跨版本数字不可直接比较。
EOF
  exit 2
fi

command -v go >/dev/null 2>&1 || fail "未找到 go：构建压测 harness 需要 Go 工具链（见 README 环境说明）。" 2
command -v curl >/dev/null 2>&1 || fail "未找到 curl：采样 /metrics 与就绪探测需要 curl。" 2

k6_version="$("$k6_exe" version | head -1)"
go_version="$(go version)"

timestamp="$(date +%Y%m%d-%H%M%S)"
temp_dir="$(mktemp -d "${TMPDIR:-/tmp}/jianart-loadharness-XXXXXX")"
mkdir -p "$report_dir"

harness_bin="$temp_dir/loadharness"
harness_out="$temp_dir/harness.stdout.log"
harness_err="$temp_dir/harness.stderr.log"
data_dir="$temp_dir/data"
k6_out="$temp_dir/k6.stdout.log"
k6_err="$temp_dir/k6.stderr.log"
metrics_first="$temp_dir/metrics.first"
metrics_last="$temp_dir/metrics.last"
k6_report_path="$report_dir/$scenario-$timestamp.k6.json"
final_report_path="$report_dir/$scenario-$timestamp.json"

harness_pid=""
k6_pid=""
shutdown_url=""
wrapper_started_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
exit_code=0

cleanup() {
  if [ -n "$k6_pid" ] && kill -0 "$k6_pid" 2>/dev/null; then
    kill -9 "$k6_pid" 2>/dev/null || true
  fi
  # 先请求优雅关停（关库、回收临时数据目录），超时再强杀。
  if [ -n "$harness_pid" ] && kill -0 "$harness_pid" 2>/dev/null; then
    if [ -n "$shutdown_url" ]; then
      curl -s -o /dev/null -m 3 -X POST "$shutdown_url" || true
    fi
    for _ in $(seq 1 60); do
      kill -0 "$harness_pid" 2>/dev/null || break
      sleep 0.25
    done
    if kill -0 "$harness_pid" 2>/dev/null; then
      kill -9 "$harness_pid" 2>/dev/null || true
    fi
  fi
  if [ "$keep_artifacts" -eq 1 ]; then
    echo "临时目录已保留：$temp_dir" >&2
  else
    rm -rf "$temp_dir"
  fi
}
trap cleanup EXIT

# iso_from_epoch <epoch 秒>：跨 GNU / BSD date 生成 UTC 时间串。
iso_from_epoch() {
  date -u -d "@$1" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null ||
    date -u -r "$1" +%Y-%m-%dT%H:%M:%SZ 2>/dev/null ||
    echo ""
}

# json_get <文件> <a.b.c>：从格式化 JSON 里按对象路径取标量值。
# 只支持对象嵌套（本脚本需要的字段都在对象里），避免引入 jq / python 依赖。
json_get() {
  awk -v path="$2" '
    BEGIN { n = split(path, seg, "."); depth = 0; finding = 1 }
    {
      line = $0
      indent = 0
      while (substr(line, indent + 1, 1) == " ") indent++
      if (finding && indent == 2 * (depth + 1)) {
        key = "\"" seg[depth + 1] "\":"
        if (index(substr(line, indent + 1), key) == 1) {
          rest = substr(line, indent + 1 + length(key))
          sub(/^[ \t]+/, "", rest)
          if (depth + 1 == n) {
            sub(/,$/, "", rest)
            gsub(/^"|"$/, "", rest)
            print rest
            exit
          }
          if (rest ~ /^\{/ || rest ~ /^\[/) {
            depth++
            next
          }
          finding = 0
        }
      }
      if (finding && depth > 0 && indent <= 2 * depth) exit
    }
  ' "$1"
}

# json_section <文件> <键名>：原样取出某个顶层键的值（对象或数组），保持合法 JSON。
# 用于把 k6 报告里的延迟 / 说明 / 参考段整段搬进最终报告，避免逐字段重建。
# 用括号深度收尾，而不是靠行尾逗号猜结尾：报告里最后一个顶层键没有尾逗号。
json_section() {
  awk -v want="$2" '
    function depth_delta(line,   i, ch, in_string, escaped, delta) {
      delta = 0
      in_string = 0
      escaped = 0
      for (i = 1; i <= length(line); i++) {
        ch = substr(line, i, 1)
        # 字符串内的括号不计入深度：注释文案里可能出现括号类字符。
        if (in_string) {
          if (escaped) { escaped = 0 }
          else if (ch == "\\") { escaped = 1 }
          else if (ch == "\"") { in_string = 0 }
          continue
        }
        if (ch == "\"") { in_string = 1; continue }
        if (ch == "{" || ch == "[") { delta++ }
        if (ch == "}" || ch == "]") { delta-- }
      }
      return delta
    }
    state == 0 {
      if (index($0, "  \"" want "\": ") == 1) {
        state = 1
        # 跳过前缀：两空格 + 引号 + 键名 + 引号 + 冒号 + 空格，共 length+6 个字符。
        rest = substr($0, 7 + length(want))
        sub(/^[ \t]+/, "", rest)
        print rest
        depth = depth_delta(rest)
        if (depth <= 0) exit
      }
      next
    }
    state == 1 {
      print $0
      depth += depth_delta($0)
      if (depth <= 0) exit
    }
  ' "$1"
}

# json_lines_array：把 stdin 的若干行转成 JSON 字符串数组（最小转义）。
json_lines_array() {
  awk 'BEGIN { printf "["; first = 1 }
    { gsub(/\\/, "\\\\"); gsub(/"/, "\\\""); if (!first) printf ", "; printf "\"%s\"", $0; first = 0 }
    END { printf "]" }'
}

# stats_field <stats json 文件> <字段名>：从 harness 的单行 JSON 里取一个标量字段。
# harness 的握手与自检快照都是单行 JSON，逐字段割字符串即可，键名唯一、互不为前缀。
stats_field() {
  [ -s "$1" ] || return 0
  awk -v key="\"$2\":" '
    {
      if (match($0, key)) {
        rest = substr($0, RSTART + RLENGTH)
        findex = index(rest, "\"")
        if (findex == 1) {
          sub(/^"/, "", rest)
          sub(/".*$/, "", rest)
          print rest
          exit
        }
        n = split(rest, parts, /[^0-9.\-]/)
        print parts[1]
        exit
      }
    }
  ' "$1"
}

# stats_paths <stats json 文件> <输出文件>：把桩上游按路径回源计数展开成 "路径 次数" 行。
stats_paths() {
  [ -s "$1" ] || return 0
  awk -v out="$2" '
    {
      if (match($0, /"getsByPath":\{/)) {
        rest = substr($0, RSTART + RLENGTH)
        sub(/\}.*$/, "", rest)
        n = split(rest, pairs, ",")
        for (i = 1; i <= n; i++) {
          split(pairs[i], kv, ":")
          key = kv[1]
          gsub(/"/, "", key)
          if (key != "") print key, kv[2] >> out
        }
      }
    }
  ' "$1"
}

# emit_prometheus_records <metrics 文件> <输出类型>：把 /metrics 文本里的协议请求计数与
# 延迟直方图渲染成报告里的 JSON 片段（records 为计数器，summaries 为 _sum，counts 为 _count）。
# 先攒后印：JSON 数组的逗号只做分隔，最后一个元素不能带逗号，流式逐行打印无法知道哪行是最后。
emit_prometheus_records() {
  local file="$1" kind="$2"
  [ -s "$file" ] || return 0
  awk -v kind="$kind" '
    function labels_of(line) {
      match(line, /\{.*\}/)
      return substr(line, RSTART + 1, RLENGTH - 2)
    }
    function label_value(labels, want,   n, i, kv, name, value) {
      n = split(labels, pairs, ",")
      for (i = 1; i <= n; i++) {
        split(pairs[i], kv, "=")
        name = kv[1]; value = kv[2]
        gsub(/"/, "", name); gsub(/"/, "", value)
        if (name == want) return value
      }
      return ""
    }
    /^jianartifact_protocol_requests_total\{/ && kind == "records" {
      labels = labels_of($0)
      rows[++n] = sprintf("        {\"method\": \"%s\", \"status\": \"%s\", \"cacheResult\": \"%s\", \"count\": %s}",
        label_value(labels, "method"), label_value(labels, "status"), label_value(labels, "cache_result"), $NF)
      next
    }
    /^jianartifact_protocol_request_duration_seconds_sum\{/ && kind == "summaries" {
      labels = labels_of($0)
      rows[++n] = sprintf("        {\"method\": \"%s\", \"status\": \"%s\", \"sumSeconds\": %s, \"avgMillis\": null}",
        label_value(labels, "method"), label_value(labels, "status"), $NF)
      next
    }
    /^jianartifact_protocol_request_duration_seconds_count\{/ && kind == "counts" {
      labels = labels_of($0)
      rows[++n] = sprintf("        {\"method\": \"%s\", \"status\": \"%s\", \"count\": %s}",
        label_value(labels, "method"), label_value(labels, "status"), $NF)
      next
    }
    END {
      for (i = 1; i <= n; i++) {
        print rows[i] (i < n ? "," : "")
      }
    }
  ' "$file"
}

# 每轮抓取份数：curl 的进程启动开销远大于抓取本身（Windows / Git Bash 尤甚），
# 一次进程抓多份响应能把有效采样率提高数倍，避免「紧密循环」退化成低频轮询。
metrics_per_round=4

# 抓一轮 /metrics 并累计在途并发与堆占用峰值（首次 / 末次响应块另存，供报告取快照）。
in_flight_peak=0
heap_peak=0
sample_count=0
metric_sample() {
  local base_url="$1"
  local url text blocks in_flight heap
  url="$base_url/metrics"
  text="$(curl -s -m 5 "$url" "$url" "$url" "$url" || true)"
  [ -n "$text" ] || return 0
  # 每个响应块都以同一族名开头：按块切分，块数即本轮真实抓取次数。
  printf '%s\n' "$text" | awk -v first="$metrics_first" -v last="$metrics_last" '
    /^# HELP jianartifact_protocol_request_duration_seconds / {
      blocks++
      if (blocks > 1) close(last)
    }
    blocks > 0 { print > last }
    blocks == 1 { print > first }
  '
  blocks="$(printf '%s\n' "$text" | grep -c '^# HELP jianartifact_protocol_request_duration_seconds ' || true)"
  [ "$blocks" -gt 0 ] || return 0
  sample_count=$((sample_count + blocks))
  in_flight="$(printf '%s\n' "$text" | awk '/^jianartifact_protocol_requests_in_flight /{ v = $2 + 0; if (v > m) m = v } END { printf "%d", m + 0 }')"
  heap="$(printf '%s\n' "$text" | awk '/^jianartifact_runtime_heap_bytes /{ v = $2 + 0; if (v > m) m = v } END { printf "%d", m + 0 }')"
  if [ "$in_flight" -gt "$in_flight_peak" ]; then
    in_flight_peak="$in_flight"
  fi
  if [ "$heap" -gt "$heap_peak" ]; then
    heap_peak="$heap"
  fi
  return 0
}

# ---------------------------------------------------------------------------
# 1. 构建 harness（dev-only 命令；用临时输出路径，不污染 apps/server/bin）
# ---------------------------------------------------------------------------
echo "==> 构建压测 harness（dev-only，不进发布产物）"
(cd "$server_root" && go build -o "$harness_bin" ./cmd/loadharness) ||
  fail "构建 cmd/loadharness 失败。" 3

# ---------------------------------------------------------------------------
# 2. 启动 harness：监听内核分配的端口，数据目录用本次临时目录
# ---------------------------------------------------------------------------
# shellcheck disable=SC2086
harness_cmd=("$harness_bin" -addr 127.0.0.1:0 -data-dir "$data_dir" $scenario_harness_args $harness_args)
echo "==> 启动 harness：${harness_cmd[*]}"
"${harness_cmd[@]}" >"$harness_out" 2>"$harness_err" &
harness_pid=$!

handshake=""
for _ in $(seq 1 300); do
  handshake="$(grep -m1 '^{"harness"' "$harness_out" 2>/dev/null || true)"
  if [ -n "$handshake" ]; then break; fi
  kill -0 "$harness_pid" 2>/dev/null || fail "harness 在打印握手信息前退出，请查看 $harness_err。" 3
  sleep 0.2
done
[ -n "$handshake" ] || fail "等待 harness 握手信息超时（60s）。" 3

json_field() { printf '%s' "$handshake" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"; }
base_url="$(json_field baseUrl)"
stats_url="$(json_field statsUrl)"
shutdown_url="$(json_field shutdownUrl)"
ready_url="$(json_field readyUrl)"
token="$(json_field token)"
run_id="$(json_field runId)"
upstream_url="$(json_field upstreamUrl)"
if [ -z "$base_url" ] || [ -z "$token" ]; then
  fail "握手信息解析失败：$handshake" 3
fi

code=""
for _ in $(seq 1 150); do
  code="$(curl -s -o /dev/null -w '%{http_code}' -m 2 "$ready_url" || true)"
  if [ "$code" = "200" ]; then break; fi
  sleep 0.2
done
[ "$code" = "200" ] || fail "等待 $ready_url 就绪超时（30s）。" 3
echo "    harness 就绪：$base_url（桩上游 $upstream_url，runId $run_id）"

curl -s -m 5 "$stats_url" >"$temp_dir/stats.before.json" || fail "读取 $stats_url 失败。" 3

# ---------------------------------------------------------------------------
# 3. 跑 k6（后台进程），同时紧密采样 /metrics
# ---------------------------------------------------------------------------
k6_args=(run
  -e "BASE_URL=$base_url"
  -e "TOKEN=$token"
  -e "STATS_URL=$stats_url"
  -e "VUS=$vus"
  -e "POOL=$pool"
  -e "K6_REPORT_PATH=$k6_report_path")
if [ -n "$duration" ]; then k6_args+=(-e "DURATION=$duration"); fi
k6_args+=("$repo_root/scripts/load/scenarios/$scenario.js")

echo "==> 运行 k6 场景 $scenario（VUS=$vus，DURATION=$duration，POOL=$pool）"
k6_started_epoch="$(date +%s)"
(cd "$repo_root" && "$k6_exe" "${k6_args[@]}") >"$k6_out" 2>"$k6_err" &
k6_pid=$!

while kill -0 "$k6_pid" 2>/dev/null; do
  metric_sample "$base_url"
  # 采样本身也吃 CPU，留 5ms 间隔：既保持「紧密循环」的时间分辨率，又尽量少扰动被测延迟。
  sleep 0.005
done
if ! wait "$k6_pid"; then exit_code=1; fi
k6_finished_epoch="$(date +%s)"
wall_clock_seconds=$((k6_finished_epoch - k6_started_epoch))

if ! curl -s -m 5 "$stats_url" >"$temp_dir/stats.after.json"; then
  echo "警告：采集压测后自检快照失败，报告相应字段留空。" >&2
fi

cat "$k6_out"
if [ -s "$k6_err" ]; then cat "$k6_err" >&2; fi

# ---------------------------------------------------------------------------
# 4. 汇总报告
# ---------------------------------------------------------------------------
if [ ! -s "$k6_report_path" ]; then
  fail "k6 未产出结构化结果（$k6_report_path）。" 3
fi

stats_before="$temp_dir/stats.before.json"
stats_after="$temp_dir/stats.after.json"
upstream_before="$(stats_field "$stats_before" getsTotal)"
upstream_after="$(stats_field "$stats_after" getsTotal)"
stats_paths "$stats_before" "$temp_dir/paths.before"
stats_paths "$stats_after" "$temp_dir/paths.after"
if [ ! -f "$temp_dir/paths.before" ]; then : >"$temp_dir/paths.before"; fi
if [ ! -f "$temp_dir/paths.after" ]; then : >"$temp_dir/paths.after"; fi

fetch_lines="$(awk '
    NR == FNR { before[$1] = $2; next }
    {
      delta = $2 - (before[$1] + 0)
      if (delta != 0) printf "        {\"path\": \"%s\", \"fetches\": %d},\n", $1, delta
    }
  ' "$temp_dir/paths.before" "$temp_dir/paths.after")"

upstream_fetches=null
if [ -n "$upstream_before" ] && [ -n "$upstream_after" ]; then
  upstream_fetches=$((upstream_after - upstream_before))
fi

# 判定：单飞场景同键 N 并发只应回源一次；冷热 / 聚合场景回源次数应等于键池大小。
verdict_lines=""
if [ "$upstream_fetches" != "null" ]; then
  if [ "$scenario" = "proxy-singleflight" ]; then
    ok=false
    if [ "$upstream_fetches" -eq 1 ]; then ok=true; fi
    verdict_lines="$verdict_lines        {\"name\": \"同键 N 并发只回源一次\", \"expected\": 1, \"actual\": $upstream_fetches, \"ok\": $ok},\n"
  fi
  if [ "$scenario" = "proxy-cold-hot" ] || [ "$scenario" = "group-read" ]; then
    ok=false
    if [ "$upstream_fetches" -eq "$pool" ]; then ok=true; fi
    verdict_lines="$verdict_lines        {\"name\": \"冷键数（= 键池大小）与回源次数一致\", \"expected\": $pool, \"actual\": $upstream_fetches, \"ok\": $ok},\n"
  fi
fi

# 吞吐与内存：全部取自 k6 结构化结果与 harness 自采读数。
operations="$(awk '
    /^  "metrics": \{/ { inmetrics = 1; next }
    inmetrics && /^  \},?$/ { inmetrics = 0 }
    inmetrics && /^      "count":/ { sub(/,/, "", $2); total += $2 }
    END { printf "%d", total + 0 }
  ' "$k6_report_path")"
transferred_bytes="$(awk '
    /^  "counters": \{/ { inc = 1; next }
    inc && /^  \},?$/ { inc = 0 }
    inc && /bytes_total"/ { sub(/,/, "", $2); total += $2 }
    END { printf "%d", total + 0 }
  ' "$k6_report_path")"
base_heap="$(stats_field "$stats_after" baseHeapAllocBytes)"
peak_heap="$(stats_field "$stats_after" peakHeapAllocBytes)"
heap_growth=null
if [ -n "$base_heap" ] && [ -n "$peak_heap" ]; then
  heap_growth=$((peak_heap - base_heap))
fi
ops_per_sec=null
mb_per_sec=null
if [ "$wall_clock_seconds" -gt 0 ]; then
  ops_per_sec="$(awk -v o="$operations" -v s="$wall_clock_seconds" 'BEGIN { printf "%.3f", o / s }')"
  mb_per_sec="$(awk -v b="$transferred_bytes" -v s="$wall_clock_seconds" 'BEGIN { printf "%.3f", b / s / 1048576 }')"
fi

latency_block="$(json_section "$k6_report_path" metrics)"
decisions_block="$(json_section "$k6_report_path" notes)"
reference_block="$(json_section "$k6_report_path" reference)"
latency_lines="$(printf '%s' "$latency_block" | sed '$s/,$//')"
decisions_lines="$(printf '%s' "$decisions_block" | sed '$s/,$//')"
reference_lines="$(printf '%s' "$reference_block" | sed '$s/,$//')"

{
  printf '{\n'
  printf '  "scenario": "%s",\n' "$scenario"
  printf '  "generatedAt": "%s",\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  printf '  "startedAt": "%s",\n' "$(iso_from_epoch "$k6_started_epoch")"
  printf '  "finishedAt": "%s",\n' "$(iso_from_epoch "$k6_finished_epoch")"
  printf '  "wrapperStartedAt": "%s",\n' "$wrapper_started_at"
  printf '  "wallClockSeconds": %s,\n' "$wall_clock_seconds"
  printf '  "k6ExitCode": %s,\n' "$exit_code"
  printf '  "coldHot": "%s",\n' "$scenario_cold_hot"
  printf '  "phases": %s,\n' "$scenario_phases"
  printf '  "parameters": {"vus": %s, "duration": "%s", "pool": %s, "bigBytes": %s, "smallObjects": %s, "smallBytes": %s, "upstreamDelayMillis": %s, "upstreamPayloadBytes": %s, "warmupExcluded": true},\n' \
    "$vus" "$duration" "$pool" \
    "$(stats_field "$stats_after" bigBytes)" \
    "$(stats_field "$stats_after" smallObjects)" \
    "$(stats_field "$stats_after" smallBytes)" \
    "$(stats_field "$stats_after" delayMillis)" \
    "$(stats_field "$stats_after" payloadBytes)"
  printf '  "environment": {"goVersion": "%s", "goToolchain": "%s", "gomaxprocs": %s, "numCpu": %s, "cpu": {"model": null, "logicalProcessors": %s}, "os": "%s", "k6Version": "%s", "harnessVersion": "loadharness", "harnessRunId": "%s"},\n' \
    "$(stats_field "$stats_after" goVersion)" \
    "$(printf '%s' "$go_version" | sed 's/"/\\"/g')" \
    "$(stats_field "$stats_after" gomaxprocs)" \
    "$(stats_field "$stats_after" numCpu)" \
    "$(stats_field "$stats_after" numCpu)" \
    "$(uname -srm | sed 's/"/\\"/g')" \
    "$(printf '%s' "$k6_version" | sed 's/"/\\"/g')" \
    "$run_id"
  printf '  "throughput": {"operations": %s, "operationsPerSec": %s, "transferredBytes": %s, "megabytesPerSec": %s, "windowSeconds": %s, "windowDefinition": "k6 进程运行区间；预热请求不计入延迟与吞吐分子，故吞吐偏低"},\n' \
    "$operations" "$ops_per_sec" "$transferred_bytes" "$mb_per_sec" "$wall_clock_seconds"
  printf '  "latency": %s,\n' "$latency_lines"
  printf '  "errorRate": %s,\n' "$(json_get "$k6_report_path" rates.errors)"
  printf '  "errorRateUnit": "0..1 之间的分数（不是百分比）",\n'
  printf '  "failureStatus": {"metric": "error_status_code", "count": %s, "min": %s, "max": %s, "note": "失败请求的状态码：count 为失败次数（0 即全部成功），min / max 为失败状态码区间"},\n' \
    "$(json_get "$k6_report_path" metrics.error_status_code.count)" \
    "$(json_get "$k6_report_path" metrics.error_status_code.min)" \
    "$(json_get "$k6_report_path" metrics.error_status_code.max)"
  printf '  "memory": {"baseHeapAllocBytes": %s, "peakHeapAllocBytes": %s, "growthBytes": %s, "sysBytes": %s, "gcCount": %s, "goroutines": %s, "note": "堆峰值由 harness 进程自采（200ms 一次）；增长 = 峰值 - 采样基线（基线取自播种后一次 GC）"},\n' \
    "${base_heap:-null}" "${peak_heap:-null}" "$heap_growth" \
    "$(stats_field "$stats_after" sysBytes)" \
    "$(stats_field "$stats_after" gcCount)" \
    "$(stats_field "$stats_after" goroutines)"
  printf '  "upstream": {"getsTotalBefore": %s, "getsTotalAfter": %s, "fetches": %s, "fetchesByPath": [\n' \
    "${upstream_before:-null}" "${upstream_after:-null}" "$upstream_fetches"
  printf '%s' "$fetch_lines" | sed '$s/,$//'
  printf '\n  ], "headsTotal": %s},\n' "$(stats_field "$stats_after" headsTotal)"
  printf '  "metricsSnapshot": {"samples": %s, "sampleIntervalMillis": 5, "sampleBatchPerRound": %s, "inFlightPeak": %s, "heapBytesPeakSampled": %s,\n' \
    "$sample_count" "$metrics_per_round" "$in_flight_peak" "$heap_peak"
  printf '    "before": {"inFlight": %s, "protocolRequests": [\n' \
    "$(awk '/^jianartifact_protocol_requests_in_flight /{print $2; exit}' "$metrics_first" 2>/dev/null || echo null)"
  emit_prometheus_records "$metrics_first" records
  printf '      ], "durationSummaries": [\n'
  emit_prometheus_records "$metrics_first" summaries
  printf '      ]},\n'
  printf '    "after": {"inFlight": %s, "protocolRequests": [\n' \
    "$(awk '/^jianartifact_protocol_requests_in_flight /{print $2; exit}' "$metrics_last" 2>/dev/null || echo null)"
  emit_prometheus_records "$metrics_last" records
  printf '      ], "durationSummaries": [\n'
  emit_prometheus_records "$metrics_last" summaries
  printf '      ], "durationCounts": [\n'
  emit_prometheus_records "$metrics_last" counts
  printf '      ]},\n'
  printf '    "note": "直方图 _bucket 为累计桶、单位秒；avgMillis 由 _sum/_count 推导"},\n'
  printf '  "verdicts": [\n'
  printf '%s' "$verdict_lines" | sed '$s/,$//'
  printf '\n  ],\n'
  printf '  "decisions": %s,\n' "$decisions_lines"
  printf '  "reference": %s,\n' "$reference_lines"
  printf '  "artifacts": {"k6Report": "%s", "reportFile": "%s", "harnessStderrTail": %s}\n' \
    "$(basename "$k6_report_path")" "$(basename "$final_report_path")" \
    "$(tail -3 "$harness_err" 2>/dev/null | json_lines_array)"
  printf '}\n'
} >"$final_report_path"

# ---------------------------------------------------------------------------
# 5. 控制台摘要（中文）：关键数字与判定
# ---------------------------------------------------------------------------
echo ""
echo "==> 基线摘要（$scenario）"
for metric in $(awk '
    /^  "metrics": \{/ { inmetrics = 1; next }
    inmetrics && /^  \},?$/ { inmetrics = 0 }
    inmetrics && /^    "[^"]+": \{/ { if (match($0, /"[^"]+":/)) print substr($0, RSTART + 1, RLENGTH - 3) }
  ' "$k6_report_path"); do
  if [ "$metric" = "error_status_code" ]; then
    # 该指标记录的是失败请求的状态码，不是耗时：单独渲染，避免被读成毫秒。
    printf '    %s: 失败次数=%s 状态码区间=%s..%s\n' "$metric" \
      "$(json_get "$k6_report_path" "metrics.$metric.count")" \
      "$(json_get "$k6_report_path" "metrics.$metric.min")" \
      "$(json_get "$k6_report_path" "metrics.$metric.max")"
    continue
  fi
  printf '    %s: count=%s p50=%sms p95=%sms p99=%sms\n' "$metric" \
    "$(json_get "$k6_report_path" "metrics.$metric.count")" \
    "$(json_get "$k6_report_path" "metrics.$metric.p50")" \
    "$(json_get "$k6_report_path" "metrics.$metric.p95")" \
    "$(json_get "$k6_report_path" "metrics.$metric.p99")"
done
echo "    吞吐：$ops_per_sec ops/s，$mb_per_sec MB/s（口径 ${wall_clock_seconds}s）"
echo "    错误率：$(json_get "$k6_report_path" rates.errors)"
echo "    /metrics 在途并发峰值：$in_flight_peak（采样 $sample_count 次）"
echo "    堆峰值 ${peak_heap:-未知} 字节，采样基线 ${base_heap:-未知} 字节，增长 $heap_growth 字节"
echo "    桩上游回源次数：$upstream_fetches"
printf '%b' "$verdict_lines" | while IFS= read -r line; do
  if [ -n "$line" ]; then echo "    判定：$line"; fi
done
echo "==> 报告：$final_report_path"
if [ "$exit_code" -ne 0 ]; then
  echo "k6 退出码 $exit_code：请查看上方 k6 输出。" >&2
fi

exit "$exit_code"
