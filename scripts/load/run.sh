#!/usr/bin/env bash
# JianArtifact 真实服务 HTTP 压测一键复跑（FR-150，k6）——Linux / macOS 版（Git Bash 亦可）。
#
# 与 scripts/load/run.ps1 同流程、报告字段名与语义等价，但实现不同源；已知差异记录在脚本尾部
# 与 docs/OPERATIONS.md §8.3（Windows 下请优先用 .ps1）：
#   构建 dev-only 压测 harness → 启动并等待就绪 → 跑 k6 场景 →
#   期间紧密采样 /metrics（含在途并发峰值）→ 采集桩上游回源计数前后值 →
#   写出结构化基线报告到 dist/load-reports/<场景>-<时间戳>.json → 收尾清理。
#
# 报告只作本轮基线证据：不设阈值、不进质量门禁、不承诺跨机数字。
#
# 退出码：0 成功、1 k6 失败、2 参数 / 环境错误、3 装置启动失败、4 判定不通过、
# 5 报告 JSON 自检失败（装置缺陷）。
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
      --keep-artifacts     保留临时目录（排查用；日志含本次运行的临时令牌）
  -h, --help               显示本帮助

退出码：
  0 成功
  1 k6 自身失败（退出码非零）
  2 参数 / 环境错误
  3 装置启动失败（构建 / 握手 / 就绪 / 结果文件缺失）
  4 判定不通过（错误率 > 0 或存在 ok=false 的判定）
  5 报告 JSON 自检失败（写出的报告不是合法 JSON，属装置缺陷）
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

# Windows（Git Bash / MSYS2）下 go build 的产物必须带 .exe 后缀才能直接执行。
harness_bin="$temp_dir/loadharness"
case "$(uname -s)" in
MINGW* | MSYS* | CYGWIN*) harness_bin="$harness_bin.exe" ;;
esac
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
# 关停等待预算：必须大于 harness 自身的 20s 优雅关停预算（httpServer.Shutdown 的 shutdownCtx），
# 否则会把正在正常收尾的进程误判成需要强杀。30s = 120 × 0.25s。
shutdown_wait_quarters=120
# 关停结果（是否请求过优雅关停、等了多久、是否强杀）：写进报告的 artifacts。
shutdown_requested=false
shutdown_waited_millis=0
shutdown_forced=false
harness_stopped=0

# stop_harness 先请求优雅关停（关库、回收临时数据目录），超时再强杀，并记录关停结果。
# 幂等：正常路径在写报告前调用一次，cleanup 只在异常退出路径兜底。
stop_harness() {
  [ "$harness_stopped" -eq 0 ] || return 0
  harness_stopped=1
  if [ -z "$harness_pid" ] || ! kill -0 "$harness_pid" 2>/dev/null; then
    return 0
  fi
  if [ -n "$shutdown_url" ]; then
    if curl -s -o /dev/null -m 3 -X POST "$shutdown_url"; then
      shutdown_requested=true
    fi
  fi
  waited=0
  while [ "$waited" -lt "$shutdown_wait_quarters" ]; do
    kill -0 "$harness_pid" 2>/dev/null || break
    sleep 0.25
    waited=$((waited + 1))
  done
  shutdown_waited_millis=$((waited * 250))
  if kill -0 "$harness_pid" 2>/dev/null; then
    echo "警告：harness 未在 $((shutdown_wait_quarters * 250))ms 预算内退出，强制结束。" >&2
    kill -9 "$harness_pid" 2>/dev/null || true
    shutdown_forced=true
  fi
  wait "$harness_pid" 2>/dev/null || true
  return 0
}

cleanup() {
  if [ -n "$k6_pid" ] && kill -0 "$k6_pid" 2>/dev/null; then
    kill -9 "$k6_pid" 2>/dev/null || true
  fi
  # 正常路径已在写报告前关停；这里只兜底异常退出路径（失败时也要把进程收干净）。
  stop_harness
  if [ "$keep_artifacts" -eq 1 ]; then
    echo "临时目录已保留：$temp_dir" >&2
    echo "注意：其中 harness.stdout.log 含本次运行的临时令牌（仅本机临时进程有效），外发前请先剔除。" >&2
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

# stat_number <stats json 文件> <字段名>：取数值字段，缺失或非数值时输出 null。
# 报告是 JSON：任何标量缺席都必须落成 null，否则拼出来的是非法 JSON（自检会直接判失败）。
stat_number() {
  local value
  value="$(stats_field "$1" "$2")"
  case "$value" in
  "" | *[!0-9.\-]*) printf 'null' ;;
  *) printf '%s' "$value" ;;
  esac
}

# stat_string <stats json 文件> <字段名>：取字符串字段，缺失时空串（合法 JSON 字符串）。
stat_string() {
  local value
  value="$(stats_field "$1" "$2")"
  printf '%s' "${value//\"/\\\"}"
}

# json_number <k6 报告> <a.b.c>：从格式化 JSON 取数值，缺失时输出 null。
json_number() {
  local value
  value="$(json_get "$1" "$2")"
  case "$value" in
  "" | *[!0-9.\-]*) printf 'null' ;;
  *) printf '%s' "$value" ;;
  esac
}

# json_literal <值>：空值与字面量 null 渲染成 JSON null，其余按字符串渲染并转义引号
# （用于 git commit / 分支这类可能缺席、也可能含引号的自由文本）。
json_literal() {
  local value="${1:-}"
  case "$value" in
  "" | "null") printf 'null' ;;
  *) printf '"%s"' "$(printf '%s' "$value" | sed 's/"/\\"/g')" ;;
  esac
}

# scrub_paths：去掉文本里的主机绝对路径。报告会带上 harness 的 stderr 尾部，
# 其中含本次运行的数据目录绝对路径；先替换本次运行已知目录，再兜底抹掉盘符 / 家目录路径。
# Windows 路径在 harness 日志里可能是反斜杠或正斜杠两种形式（Go 侧原样回显），两种都要覆盖；
# 盘符规则要求前面不是字母数字，否则会把 URL 的 "http:/" 误判成盘符路径。
scrub_paths() {
  local text="$1"
  text="${text//$temp_dir/<临时目录>}"
  text="${text//$data_dir/<数据目录>}"
  printf '%s' "$text" | sed -E \
    -e 's#^[A-Za-z]:[/\\][^ "]*#<本机路径>#' \
    -e 's#([^A-Za-z0-9])[A-Za-z]:[/\\][^ "]*#\1<本机路径>#g' \
    -e 's#/(home|Users|tmp|private/var|var/folders)/[^ "]*#<本机路径>#g'
}

# json_check <解析器> <文件>：用指定解析器校验 JSON，返回 0 表示是合法 JSON。
json_check() {
  case "$1" in
  jq) jq -e . "$2" >/dev/null 2>&1 ;;
  python3) python3 -c 'import json, sys; json.load(open(sys.argv[1], encoding="utf-8"))' "$2" >/dev/null 2>&1 ;;
  node) node -e 'JSON.parse(require("fs").readFileSync(process.argv[1], "utf8"))' "$2" >/dev/null 2>&1 ;;
  *) return 1 ;;
  esac
}

# pick_json_validator：在 jq / python3 / node 里挑第一个**真的能用**的解析器（有的环境
# 只提供占位符，能 command -v 到但一执行就失败，所以用一份探针 JSON 实测）。
# 都不行时输出空串，报告照常写出，只是明确提示「未校验」。
pick_json_validator() {
  local probe="$temp_dir/json-probe.json" candidate
  printf '{"ok": true}\n' >"$probe"
  for candidate in jq python3 node; do
    command -v "$candidate" >/dev/null 2>&1 || continue
    if json_check "$candidate" "$probe"; then
      printf '%s' "$candidate"
      return 0
    fi
  done
  printf ''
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

# scrub_paths_stream：对 stdin 的每一行套用 scrub_paths（与 harness 日志尾部同一套规则）。
# 失败取证行要按行脱敏：它们可能带着服务端返回的本机路径。
scrub_paths_stream() {
  local line
  while IFS= read -r line || [ -n "$line" ]; do
    scrub_paths "$line"
    printf '\n'
  done
}

# collect_git_provenance：采集构建工作区的来源标识（git 短 commit / 分支 / 是否 dirty）。
# dirty 的统计范围是整个仓库工作区**并含未跟踪文件**：报告里的数字要能对上源码，
# 而「工作区与 commit 不完全一致」正是最需要看到的信号。只记条数、不记文件名，
# 避免把本机路径或私有文件名带进报告。git 不可用或命令失败时字段留 null，不编造。
git_commit=""
git_branch=""
git_dirty_json=null
git_dirty_entries_json=null
collect_git_provenance() {
  command -v git >/dev/null 2>&1 || return 0
  local commit branch status entries
  if commit="$(git -C "$server_root" rev-parse --short HEAD 2>/dev/null)"; then
    git_commit="$commit"
  fi
  if branch="$(git -C "$server_root" rev-parse --abbrev-ref HEAD 2>/dev/null)"; then
    git_branch="$branch"
  fi
  if status="$(git -C "$server_root" status --porcelain 2>/dev/null)"; then
    entries="$(printf '%s\n' "$status" | grep -c '[^[:space:]]' || true)"
    git_dirty_entries_json="$entries"
    if [ "$entries" -gt 0 ]; then
      git_dirty_json=true
    else
      git_dirty_json=false
    fi
  fi
}

# build_field <握手行文件> <字段名>：从握手行的 "build":{...} 段里取一个标量。
# 只在 build 段内匹配，避免与 seed / 其它同名字段串味；未注入时为 "unknown"。
build_field() {
  [ -s "$1" ] || return 0
  awk -v key="\"$2\":" '
    {
      if (match($0, /"build":\{[^}]*\}/)) {
        seg = substr($0, RSTART, RLENGTH)
        if (match(seg, key)) {
          rest = substr(seg, RSTART + RLENGTH)
          sub(/^"/, "", rest)
          sub(/".*$/, "", rest)
          print rest
          exit
        }
      }
    }
  ' "$1"
}

# k6_log_lines <k6 stdout> <k6 stderr>：把 k6 的两个日志文件拼成行流（缺文件时留空而不是报错）。
# 失败取证行的解析在下游 awk 里完成；行格式见 scripts/load/lib.js：
#   LOADHARNESS_FAILURE|<status>|<path>|<bodySnippet>
# k6 的 console.log 走 stderr，并被日志层包了一层 time=… level=… msg="…" source=console，
# 因此按标记截取、再去掉日志层收尾。
k6_log_lines() {
  cat "$1" 2>/dev/null || true
  cat "$2" 2>/dev/null || true
}

# ---------------------------------------------------------------------------
# 1. 构建 harness（dev-only 命令；用临时输出路径，不污染 apps/server/bin）
#    先采集构建工作区的来源标识，再用 -ldflags 注入二进制：握手行与 /stats 因此带上
#    「这份二进制由哪个 commit / 分支编译」，报告可与包装脚本的采集值互相核对。
#    采集在构建命令之前完成：报告描述的是「被编译进去的那份源码状态」，
#    而注入必须发生在编译之前；go build 不修改工作区，故与构建后采集等价。
# ---------------------------------------------------------------------------
collect_git_provenance
build_ldflags=""
if [ -n "$git_commit" ]; then build_ldflags="$build_ldflags -X main.buildCommit=$git_commit"; fi
if [ -n "$git_branch" ]; then build_ldflags="$build_ldflags -X main.buildBranch=$git_branch"; fi
case "$git_dirty_json" in
true) build_ldflags="$build_ldflags -X main.buildDirty=true" ;;
false) build_ldflags="$build_ldflags -X main.buildDirty=false" ;;
*) : ;;
esac

echo "==> 构建压测 harness（dev-only，不进发布产物）"
if [ -n "$build_ldflags" ]; then
  (cd "$server_root" && go build -ldflags "${build_ldflags# }" -o "$harness_bin" ./cmd/loadharness) ||
    fail "构建 cmd/loadharness 失败。" 3
else
  (cd "$server_root" && go build -o "$harness_bin" ./cmd/loadharness) ||
    fail "构建 cmd/loadharness 失败。" 3
fi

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

# 握手行落盘一份：stats_field 按单行 JSON 取标量，报告与 k6 环境变量都从这里取播种参数。
printf '%s\n' "$handshake" >"$temp_dir/handshake.json"
handshake_file="$temp_dir/handshake.json"
# 播种参数（与 run.ps1 同源）：必须连同 baseUrl / 令牌一起注入 k6。
# 少了它们，lib.js 会退回自己的默认值——改了 harness 的 -small-objects / -big-bytes 等参数时，
# 场景就会按默认口径跑（读写键池错位），报告数字与实测条件不符。
seed_hosted="$(stat_string "$handshake_file" hosted)"
seed_proxy="$(stat_string "$handshake_file" proxy)"
seed_group="$(stat_string "$handshake_file" group)"
seed_small_objects="$(stat_number "$handshake_file" smallObjects)"
seed_small_bytes="$(stat_number "$handshake_file" smallBytes)"
seed_big_path="$(stat_string "$handshake_file" bigPath)"
seed_big_bytes="$(stat_number "$handshake_file" bigBytes)"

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
# 播种参数逐个注入（与 run.ps1 同源）：取不到的跳过，让 lib.js 用默认值兜底。
for pair in \
  "HOSTED_REPO:$seed_hosted" \
  "PROXY_REPO:$seed_proxy" \
  "GROUP_REPO:$seed_group" \
  "SMALL_OBJECTS:$seed_small_objects" \
  "SMALL_BYTES:$seed_small_bytes" \
  "BIG_PATH:$seed_big_path" \
  "BIG_BYTES:$seed_big_bytes"; do
  seed_key="${pair%%:*}"
  seed_value="${pair#*:}"
  if [ -n "$seed_value" ] && [ "$seed_value" != "null" ]; then
    k6_args+=(-e "$seed_key=$seed_value")
  fi
done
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

# 关停 harness 并记录结果（是否走到强杀）：等待预算 30s > harness 自身的 20s 优雅关停预算。
# 放在写报告之前，报告才带得上本次收尾的真实结果。
stop_harness
harness_stopped_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

# ---------------------------------------------------------------------------
# 4. 汇总报告
# ---------------------------------------------------------------------------
if [ ! -s "$k6_report_path" ]; then
  fail "k6 未产出结构化结果（$k6_report_path）。" 3
fi

stats_before="$temp_dir/stats.before.json"
stats_after="$temp_dir/stats.after.json"
upstream_before="$(stat_number "$stats_before" getsTotal)"
upstream_after="$(stat_number "$stats_after" getsTotal)"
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
# JSON 数组的收尾逗号：awk 逐行拼装时只能每行都带逗号，最后一行由 sed 去掉。
fetch_lines="$(printf '%s\n' "$fetch_lines" | sed '$s/,$//')"

upstream_fetches=null
if [ "$upstream_before" != "null" ] && [ "$upstream_after" != "null" ]; then
  upstream_fetches=$((upstream_after - upstream_before))
fi

# 失败取证：k6 侧的非 2xx 结构化行 → 按 (status, path, bodySnippet) 三元组聚合。
# 字段值已由 k6 侧脱敏（见 lib.js 的 sanitizeSnippet），这里再过一遍本脚本的路径脱敏
# （报告不得含本机绝对路径），并中和 JSON 分隔符。
k6_log_lines "$k6_out" "$k6_err" | awk '
    {
      pos = index($0, "LOADHARNESS_FAILURE|")
      if (pos == 0) next
      rest = substr($0, pos + length("LOADHARNESS_FAILURE|"))
      sub(/" source=console[ \t]*$/, "", rest)
      sub(/"$/, "", rest)
      # 标记之后是三个字段：状态码 / 路径 / 响应体片段。第三段整段保留
      # （正常不含竖线；异常时把多出来的竖线并回片段，而不是让字段错位）。
      n = split(rest, fields, "|")
      if (n < 3) next
      status = fields[1]
      if (status !~ /^[0-9]+$/) next
      body = fields[3]
      for (i = 4; i <= n; i++) body = body "|" fields[i]
      # 中和 JSON / 分隔符：单引号用 %c 生成，避免在 shell 单引号串里出现撇号。
      gsub(/"/, sprintf("%c", 39), body)
      gsub(/"/, sprintf("%c", 39), fields[2])
      gsub(/\\/, "/", body)
      gsub(/\\/, "/", fields[2])
      gsub(/[\r\n\t]/, " ", body)
      printf "%s\t%s\t%s\n", status, fields[2], body
    }
  ' | scrub_paths_stream >"$temp_dir/failures.tsv" || true

failure_lines="$(awk -F'\t' -v summary="$temp_dir/failures.summary" '
    {
      key = $1 "|" $2 "|" $3
      if (!(key in seen)) {
        seen[key] = ++n
        order[n] = key
        status[key] = $1
        path[key] = $2
        body[key] = $3
        count[key] = 0
      }
      count[key]++
    }
    END {
      for (i = 1; i <= n; i++) {
        k = order[i]
        printf "        {\"status\": %s, \"path\": \"%s\", \"bodySnippet\": \"%s\", \"count\": %d},\n", status[k], path[k], body[k], count[k]
        printf "      %s %s ×%d\n", status[k], path[k], count[k] > summary
        if (body[k] != "") printf "        片段：%s\n", body[k] > summary
      }
    }
  ' "$temp_dir/failures.tsv")"
failure_count="$(grep -c . "$temp_dir/failures.tsv" 2>/dev/null || true)"
case "$failure_count" in "" | *[!0-9]*) failure_count=0 ;; esac
# JSON 数组的收尾逗号：逐行拼装时每行都带逗号，最后一行去掉。
failure_lines="$(printf '%s\n' "$failure_lines" | sed '$s/,$//')"

# 判定：单飞场景同键 N 并发只应回源一次；冷热 / 聚合场景回源次数应等于键池大小。
# 逐行写进 JSONL 文件再拼装：每条判定一行真换行，避免用 printf 拼字面 "\n" 拼出非法 JSON。
verdict_file="$temp_dir/verdicts.jsonl"
: >"$verdict_file"
verdict_failed=0
if [ "$upstream_fetches" != "null" ]; then
  if [ "$scenario" = "proxy-singleflight" ]; then
    ok=false
    if [ "$upstream_fetches" -eq 1 ]; then ok=true; fi
    if [ "$ok" = false ]; then verdict_failed=1; fi
    printf '        {"name": "同键 N 并发只回源一次", "expected": 1, "actual": %s, "ok": %s}\n' \
      "$upstream_fetches" "$ok" >>"$verdict_file"
  fi
  if [ "$scenario" = "proxy-cold-hot" ] || [ "$scenario" = "group-read" ]; then
    ok=false
    if [ "$upstream_fetches" -eq "$pool" ]; then ok=true; fi
    if [ "$ok" = false ]; then verdict_failed=1; fi
    printf '        {"name": "冷键数（= 键池大小）与回源次数一致", "expected": %s, "actual": %s, "ok": %s}\n' \
      "$pool" "$upstream_fetches" "$ok" >>"$verdict_file"
  fi
fi
verdict_lines="$(awk 'BEGIN { first = 1 } { if (!first) printf ",\n"; printf "%s", $0; first = 0 } END { if (!first) printf "\n" }' "$verdict_file")"

# first_in_flight <metrics 文件>：取文件里第一条在途并发样本值；缺失时输出 null。
first_in_flight() {
  local value
  value="$(awk '/^jianartifact_protocol_requests_in_flight /{ print $2; exit }' "$1" 2>/dev/null || true)"
  case "$value" in
  "" | *[!0-9.\-]*) printf 'null' ;;
  *) printf '%s' "$value" ;;
  esac
}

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
base_heap="$(stat_number "$stats_after" baseHeapAllocBytes)"
peak_heap="$(stat_number "$stats_after" peakHeapAllocBytes)"
heap_growth=null
if [ "$base_heap" != "null" ] && [ "$peak_heap" != "null" ]; then
  heap_growth=$((peak_heap - base_heap))
fi

# 吞吐分母：测量窗口 = k6 报告里的 window.seconds（sum(iteration_duration)/VUS）。
# 两脚本同一定义；取不到时退回 k6 全程（wall_clock_seconds）并在报告里标明来源，不静默换口径。
window_seconds="$(json_get "$k6_report_path" window.seconds)"
window_source="k6_iteration_duration"
case "$window_seconds" in
"" | "null")
  window_seconds="$wall_clock_seconds"
  window_source="fallback_wall_clock"
  ;;
esac
if [ "$window_seconds" = "0" ]; then
  window_seconds="$wall_clock_seconds"
  window_source="fallback_wall_clock"
fi
window_definition="$(json_get "$k6_report_path" window.definition)"
window_definition="${window_definition//\"/\\\"}"
if [ -z "$window_definition" ]; then
  window_definition="测量窗口 = sum(iteration_duration)/VUS；本次 k6 报告未提供该字段，已退回 k6 全程口径"
fi
ops_per_sec=null
mb_per_sec=null
wall_clock_ops_per_sec=null
if awk -v s="$window_seconds" 'BEGIN { exit !(s > 0) }'; then
  ops_per_sec="$(awk -v o="$operations" -v s="$window_seconds" 'BEGIN { printf "%.3f", o / s }')"
  mb_per_sec="$(awk -v b="$transferred_bytes" -v s="$window_seconds" 'BEGIN { printf "%.3f", b / s / 1048576 }')"
fi
if [ "$wall_clock_seconds" -gt 0 ]; then
  wall_clock_ops_per_sec="$(awk -v o="$operations" -v s="$wall_clock_seconds" 'BEGIN { printf "%.3f", o / s }')"
fi

# 预热口径取自 k6 报告（按场景取真值：单飞不预热、proxy / group 只预热 hosted 成员）。
warmup_performed="$(json_get "$k6_report_path" warmup.performed)"
warmup_excluded="$(json_get "$k6_report_path" warmup.excluded)"
warmup_detail="$(json_get "$k6_report_path" warmup.detail)"
warmup_detail="${warmup_detail//\"/\\\"}"
case "$warmup_performed" in "" | "null") warmup_performed=null ;; esac
case "$warmup_excluded" in "" | "null") warmup_excluded=null ;; esac

# 退出码语义（两脚本一致，见 docs/OPERATIONS.md §8.3）：
# 0 成功；1 k6 自身失败；2 参数 / 环境错误；3 装置启动失败；4 判定不通过；5 报告自检失败。
# 判定不通过 = 错误率 > 0 或存在 ok=false 的判定（退出码仍可信，报告照常写出）。
error_rate="$(json_number "$k6_report_path" rates.errors)"
wrapper_exit="$exit_code"
if [ "$wrapper_exit" -eq 0 ]; then
  if [ "$verdict_failed" -ne 0 ] || { [ "$error_rate" != "null" ] && awk -v r="$error_rate" 'BEGIN { exit !(r > 0) }'; }; then
    wrapper_exit=4
  fi
fi

latency_block="$(json_section "$k6_report_path" metrics)"
decisions_block="$(json_section "$k6_report_path" notes)"
reference_block="$(json_section "$k6_report_path" reference)"
latency_lines="$(printf '%s' "$latency_block" | sed '$s/,$//')"
decisions_lines="$(printf '%s' "$decisions_block" | sed '$s/,$//')"
reference_lines="$(printf '%s' "$reference_block" | sed '$s/,$//')"
# 段缺失时给合法兜底：报告必须始终是合法 JSON。
if [ -z "$latency_lines" ]; then latency_lines="{}"; fi
if [ -z "$decisions_lines" ]; then decisions_lines="[]"; fi
if [ -z "$reference_lines" ]; then reference_lines="[]"; fi
# harness stderr 尾部进报告前先脱敏（去掉本机绝对路径）。
harness_err_tail="$(scrub_paths "$(tail -3 "$harness_err" 2>/dev/null || true)")"
# 报告生成时刻只取一次：顶层 generatedAt 与 timeline.reportGeneratedAt 同源同值。
generated_at="$(date -u +%Y-%m-%dT%H:%M:%SZ)"

{
  printf '{\n'
  printf '  "scenario": "%s",\n' "$scenario"
  printf '  "generatedAt": "%s",\n' "$generated_at"
  printf '  "startedAt": "%s",\n' "$(iso_from_epoch "$k6_started_epoch")"
  printf '  "finishedAt": "%s",\n' "$(iso_from_epoch "$k6_finished_epoch")"
  printf '  "wrapperStartedAt": "%s",\n' "$wrapper_started_at"
  printf '  "wallClockSeconds": %s,\n' "$wall_clock_seconds"
  printf '  "k6ExitCode": %s,\n' "$exit_code"
  printf '  "exitCode": %s,\n' "$wrapper_exit"
  printf '  "exitCodeNote": "0 成功；1 k6 失败；2 参数/环境错误；3 装置启动失败；4 判定不通过；5 报告自检失败（自检在本报告写盘后进行，故本字段不含 5）",\n'
  printf '  "coldHot": "%s",\n' "$scenario_cold_hot"
  printf '  "phases": %s,\n' "$scenario_phases"
  printf '  "parameters": {"vus": %s, "duration": "%s", "pool": %s, "bigBytes": %s, "smallObjects": %s, "smallBytes": %s, "upstreamDelayMillis": %s, "upstreamPayloadBytes": %s, "warmupPerformed": %s, "warmupExcluded": %s, "warmupDetail": "%s"},\n' \
    "$vus" "$duration" "$pool" \
    "$seed_big_bytes" \
    "$seed_small_objects" \
    "$seed_small_bytes" \
    "$(stat_number "$stats_after" delayMillis)" \
    "$(stat_number "$stats_after" payloadBytes)" \
    "$warmup_performed" "$warmup_excluded" "$warmup_detail"
  printf '  "environment": {"goVersion": "%s", "goToolchain": "%s", "gomaxprocs": %s, "numCpu": %s, "cpu": {"model": null, "logicalProcessors": %s}, "os": "%s", "k6Version": "%s", "harnessVersion": "loadharness", "harnessRunId": "%s"},\n' \
    "$(stat_string "$stats_after" goVersion)" \
    "$(printf '%s' "$go_version" | sed 's/"/\\"/g')" \
    "$(stat_number "$stats_after" gomaxprocs)" \
    "$(stat_number "$stats_after" numCpu)" \
    "$(stat_number "$stats_after" numCpu)" \
    "$(uname -srm | sed 's/"/\\"/g')" \
    "$(printf '%s' "$k6_version" | sed 's/"/\\"/g')" \
    "$run_id"
  # 构建溯源：这份报告的数字由哪份源码编译出来的 harness 产出。
  # harnessBuild* 是包装脚本在构建工作区采集的真值；harnessSelfReported* 是 harness 经
  # -ldflags 注入后自己回报的同一组值（握手行 build 字段），两者不一致即说明注入未生效。
  printf '  "provenance": {"harnessBuildCommit": %s, "harnessBuildBranch": %s, "harnessBuildDirty": %s, "harnessBuildDirtyEntries": %s, "harnessSelfReportedCommit": %s, "harnessSelfReportedBranch": %s, "harnessSelfReportedDirty": %s, "note": "来源标识在构建 harness 前从构建工作区（apps/server 所属仓库）采集；dirty 含未跟踪文件，只记条数不记文件名。git 不可用或非工作区时字段为 null。harnessSelfReported* 取自握手行，是 -ldflags 注入的同一组值，用于核对注入是否生效"},\n' \
    "$(json_literal "$git_commit")" \
    "$(json_literal "$git_branch")" \
    "$git_dirty_json" \
    "$git_dirty_entries_json" \
    "$(json_literal "$(build_field "$handshake_file" commit)")" \
    "$(json_literal "$(build_field "$handshake_file" branch)")" \
    "$(json_literal "$(build_field "$handshake_file" dirty)")"
  # 运行时间线：按发生顺序汇总本次运行的时间点（UTC）与两种时长口径。
  # wrapperStartedAt / k6StartedAt / k6FinishedAt / reportGeneratedAt / wallClockSeconds 与顶层
  # 同名字段同源同值（别名，便于一次性读取）；harnessStartedAt 取自 harness 自检快照，
  # harnessStoppedAt 由包装脚本在关停后记录。
  printf '  "timeline": {"wrapperStartedAt": "%s", "harnessStartedAt": "%s", "k6StartedAt": "%s", "k6FinishedAt": "%s", "harnessStoppedAt": "%s", "reportGeneratedAt": "%s", "wallClockSeconds": %s, "measurementWindowSeconds": %s, "note": "时间线为 UTC；wallClockSeconds 是 k6 进程运行区间（含启动与 setup 预热），measurementWindowSeconds 是吞吐分母口径（sum(iteration_duration)/VUS），两者不可混用"},\n' \
    "$wrapper_started_at" \
    "$(stat_string "$stats_after" startedAt)" \
    "$(iso_from_epoch "$k6_started_epoch")" \
    "$(iso_from_epoch "$k6_finished_epoch")" \
    "$harness_stopped_at" \
    "$generated_at" \
    "$wall_clock_seconds" \
    "$window_seconds"
  printf '  "throughput": {"operations": %s, "operationsPerSec": %s, "transferredBytes": %s, "megabytesPerSec": %s, "windowSeconds": %s, "windowSource": "%s", "windowDefinition": "%s", "wallClockSeconds": %s, "wallClockOperationsPerSec": %s, "wallClockDefinition": "k6 进程运行区间，含进程启动与 setup 预热段，故吞吐偏低；两脚本同一定义"},\n' \
    "$operations" "$ops_per_sec" "$transferred_bytes" "$mb_per_sec" \
    "$window_seconds" "$window_source" "$window_definition" \
    "$wall_clock_seconds" "$wall_clock_ops_per_sec"
  printf '  "latency": %s,\n' "$latency_lines"
  printf '  "errorRate": %s,\n' "$error_rate"
  printf '  "errorRateUnit": "0..1 之间的分数（不是百分比）",\n'
  # 装置装配差异随报告一起走：这份数字「代表什么」不能只留在脚本注释里（C5）。
  # 与 apps/server/cmd/loadharness/main.go 的包注释、docs/OPERATIONS.md §8.4 同源维护。
  printf '  "assemblyNotes": [\n'
  printf '    "写路径钩子已按生产接齐：发布账号策略（FR-109）、仓库存储配额（FR-41，含提交点复检与早拒计数）、审计（FR-38，含同事务操作审计）",\n'
  printf '    "未装配：写入冻结（FR-135，未冻结时是空操作）、管理面安全审计、主机名白名单、回源令牌（FR-130）、blob 可写就绪自检",\n'
  printf '    "未装配仪表盘 RecordProtocol 与 FR-142 下载计量 RecordDownload：二者是内存累计 + 定时落库（非同步写库），对延迟影响很小，但生产每次协议请求会多一次互斥锁 + 计数，故本报告延迟略偏乐观",\n'
  printf '    "协议路由只挂 Raw（含 Maven 包装）到 /repository 前缀，未挂 npm / OCI / cargo / pypi / goproxy / nuget",\n'
  printf '    "harness 为 dev-only 进程内装配，数据面走真实 SQLite 与 blob，但仓库 / ACL / 令牌由进程内直接播种"\n'
  printf '  ],\n'
  printf '  "failureStatus": {"metric": "error_status_code", "count": %s, "min": %s, "max": %s, "note": "失败请求的状态码：count 为失败次数（0 即全部成功），min / max 为失败状态码区间；无失败样本时 count 为 0 而 min / max 为 null"},\n' \
    "$(json_number "$k6_report_path" metrics.error_status_code.count)" \
    "$(json_number "$k6_report_path" metrics.error_status_code.min)" \
    "$(json_number "$k6_report_path" metrics.error_status_code.max)"
  # 非 2xx 的响应体取证：下次再出现 500 / 404 时，报告直接给出服务端错误文案。
  printf '  "failures": [\n'
  printf '%s\n' "$failure_lines"
  printf '  ],\n'
  printf '  "failuresNote": "非 2xx 时由 k6 侧输出 LOADHARNESS_FAILURE 行（见 scripts/load/lib.js），包装脚本聚合成该数组：count 是三元组被记录的条数（k6 侧按 VU 去重，每 VU 每种组合最多一条，故并发下可能小于真实次数——真实失败总数以 failureStatus.count 与 errorRate 为准）；bodySnippet 是响应体头部（截断到 500 字符，已去掉本机路径与凭据痕迹，二进制正文按 UTF-8 解码，无正文时为空串）；全部成功时该数组为空",\n'
  printf '  "memory": {"baseHeapAllocBytes": %s, "peakHeapAllocBytes": %s, "growthBytes": %s, "sysBytes": %s, "gcCount": %s, "goroutines": %s, "note": "堆峰值由 harness 进程自采（200ms 一次）；增长 = 峰值 - 采样基线（基线取自播种后一次 GC）"},\n' \
    "$base_heap" "$peak_heap" "$heap_growth" \
    "$(stat_number "$stats_after" sysBytes)" \
    "$(stat_number "$stats_after" gcCount)" \
    "$(stat_number "$stats_after" goroutines)"
  printf '  "upstream": {"getsTotalBefore": %s, "getsTotalAfter": %s, "fetches": %s, "fetchesByPath": [\n' \
    "$upstream_before" "$upstream_after" "$upstream_fetches"
  printf '%s\n' "$fetch_lines"
  printf '  ], "headsTotal": %s},\n' "$(stat_number "$stats_after" headsTotal)"
  printf '  "metricsSnapshot": {"samples": %s, "sampleIntervalMillis": 5, "sampleBatchPerRound": %s, "inFlightPeak": %s, "heapBytesPeakSampled": %s,\n' \
    "$sample_count" "$metrics_per_round" "$in_flight_peak" "$heap_peak"
  printf '    "before": {"inFlight": %s, "protocolRequests": [\n' \
    "$(first_in_flight "$metrics_first")"
  emit_prometheus_records "$metrics_first" records
  printf '      ], "durationSummaries": [\n'
  emit_prometheus_records "$metrics_first" summaries
  printf '      ]},\n'
  printf '    "after": {"inFlight": %s, "protocolRequests": [\n' \
    "$(first_in_flight "$metrics_last")"
  emit_prometheus_records "$metrics_last" records
  printf '      ], "durationSummaries": [\n'
  emit_prometheus_records "$metrics_last" summaries
  printf '      ], "durationCounts": [\n'
  emit_prometheus_records "$metrics_last" counts
  printf '      ]},\n'
  printf '    "note": "直方图 _bucket 为累计桶、单位秒；avgMillis 由 _sum/_count 推导"},\n'
  printf '  "verdicts": [\n'
  printf '%s\n' "$verdict_lines"
  printf '  ],\n'
  printf '  "decisions": %s,\n' "$decisions_lines"
  printf '  "reference": %s,\n' "$reference_lines"
  printf '  "artifacts": {"k6Report": "%s", "reportFile": "%s", "harnessStderrTail": %s,\n' \
    "$(basename "$k6_report_path")" "$(basename "$final_report_path")" \
    "$(printf '%s\n' "$harness_err_tail" | json_lines_array)"
  printf '    "shutdown": {"requested": %s, "waitedMillis": %s, "budgetMillis": %s, "forced": %s, "note": "先 POST 关停端点，超预算则强杀；限制预算必须大于 harness 自身的 20s 优雅关停预算"}}\n' \
    "$shutdown_requested" "$shutdown_waited_millis" "$((shutdown_wait_quarters * 250))" "$shutdown_forced"
  printf '}\n'
} >"$final_report_path"

# 报告自检：写出的文件必须是合法 JSON，否则视为装置缺陷（退出码 5），不把坏报告当证据。
json_validator="$(pick_json_validator)"
json_self_check_ok=0
if [ -n "$json_validator" ]; then
  if json_check "$json_validator" "$final_report_path"; then
    json_self_check_ok=1
  fi
else
  echo "提示：未找到可用的 JSON 解析器（依次尝试 jq / python3 / node），本次报告未校验合法性。" >&2
fi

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
echo "    吞吐：$ops_per_sec ops/s，$mb_per_sec MB/s（测量窗口 ${window_seconds}s，来源 $window_source）"
echo "    参考口径（k6 全程 ${wall_clock_seconds}s）：$wall_clock_ops_per_sec ops/s"
echo "    错误率：$error_rate"
echo "    /metrics 在途并发峰值：$in_flight_peak（采样 $sample_count 次）"
echo "    堆峰值 ${peak_heap} 字节，采样基线 ${base_heap} 字节，增长 $heap_growth 字节"
echo "    桩上游回源次数：$upstream_fetches"
while IFS= read -r line; do
  if [ -n "$line" ]; then echo "    判定：$line"; fi
done <"$verdict_file"
echo "    收尾：优雅关停请求=$shutdown_requested，等待 ${shutdown_waited_millis}ms，强杀=$shutdown_forced"
if [ "$failure_count" -gt 0 ]; then
  # 失败取证：k6 的原文已在上方 stderr 里，这里给一条汇总，避免被压测输出淹没。
  echo "    失败取证：$failure_count 条（status / path / 次数 / 响应体片段）"
  cat "$temp_dir/failures.summary" 2>/dev/null || true
fi
if [ "$json_self_check_ok" -eq 1 ]; then
  echo "    JSON 自检通过（$json_validator）：$(basename "$final_report_path")"
fi
echo "==> 报告：$final_report_path"
if [ "$exit_code" -ne 0 ]; then
  echo "k6 退出码 $exit_code：请查看上方 k6 输出。" >&2
fi
if [ "$json_self_check_ok" -eq 0 ] && [ -n "$json_validator" ]; then
  echo "错误：报告不是合法 JSON（自检工具 $json_validator）：$final_report_path" >&2
  exit 5
fi
if [ "$wrapper_exit" -eq 4 ]; then
  echo "判定不通过（退出码 4）：错误率或 verdicts 未全通过，详见上方摘要与报告。" >&2
fi

exit "$wrapper_exit"
