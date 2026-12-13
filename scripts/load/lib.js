// k6 压测脚本共享助手。
//
// 约定：
//   - 一切参数来自 __ENV（由 scripts/load/run.ps1 / run.sh 注入）；缺省值只用于本机手动
//     试跑，正式基线必须以包装脚本的参数为准。
//   - **预热（如有）一律放在 setup() 内**：setup 的请求不进入本文件定义的任何 Trend / Counter，
//     因此测量区间天然不含预热；k6 内建 http_* 指标会包含 setup 请求，报告只用自建指标。
//     个别场景刻意不预热（proxy 单飞：预热目标键会毁掉冷态前提），其真实口径写在 meta.warmup。
//   - **吞吐分母是测量窗口**：window.seconds = sum(iteration_duration)/VUS（见 measurementWindow），
//     不是 k6 进程运行区间；包装脚本按同一条定义取数。
//   - 不设 thresholds：本轮只产出基线，不用阈值卡人（阈值门禁留给后续窗口）。
//   - 自定义 Trend 一律不带标签：报告按「指标 = 一个阶段」的口径取数，
//     避免标签分组把同一个阶段拆成多份、报告取数时得拼装。
import http from "k6/http";
import { check } from "k6";

// 目标服务基址（harness 的协议地址）。
export const BASE_URL = __ENV.BASE_URL || "http://127.0.0.1:19090";
// 压测令牌（harness 启动时打印在握手行的 token 字段）。
export const TOKEN = __ENV.TOKEN || "";
// 自检端点：单飞场景据此取本次运行的 runId。
export const STATS_URL = __ENV.STATS_URL || `${BASE_URL}/__loadharness/stats`;

// 并发度与时长。
export const VUS = Number(__ENV.VUS || 16);
export const DURATION = __ENV.DURATION || "30s";
// 预热轮次（每个场景在 setup 内对代表路径各跑几轮）。
export const WARMUP = Number(__ENV.WARMUP || 3);

// 仓库名与预置制品规模（与 harness 的播种口径一致，可由握手行覆盖）。
export const HOSTED_REPO = __ENV.HOSTED_REPO || "load-hosted";
export const PROXY_REPO = __ENV.PROXY_REPO || "load-proxy";
export const GROUP_REPO = __ENV.GROUP_REPO || "load-group";
export const SMALL_OBJECTS = Number(__ENV.SMALL_OBJECTS || 64);
export const SMALL_BYTES = Number(__ENV.SMALL_BYTES || 4096);
export const BIG_PATH = __ENV.BIG_PATH || "big/seed.bin";
export const BIG_BYTES = Number(__ENV.BIG_BYTES || 67108864);

// 场景内复用的键池大小：控制冷键数量与仓库规模，避免长时间压测把磁盘写爆。
export const POOL = Number(__ENV.POOL || 32);
// hosted 混合读写里写操作占比与写键池大小（写键池固定，覆盖写不新增资产）。
export const WRITE_RATIO = Number(__ENV.WRITE_RATIO || 0.3);
export const WRITE_KEYS = Number(__ENV.WRITE_KEYS || 16);

// 报告落盘路径（相对 k6 工作目录；由包装脚本设置，未设置时只打印文本摘要）。
export const REPORT_PATH = __ENV.K6_REPORT_PATH || "";

// 令牌是访问私有仓库的必要条件：缺失时直接中止并给出中文提示，
// 避免跑完一整轮才发现满屏 401。
if (!TOKEN) {
  throw new Error(
    "缺少令牌：请用 scripts/load/run.ps1（或 run.sh）启动 harness 后复跑；" +
      "手动执行时用 k6 run -e TOKEN=<握手行 token> 注入。",
  );
}

// authHeaders 返回带 Authorization 的请求头；extra 可追加额外头。
export function authHeaders(extra) {
  return Object.assign({ Authorization: `Bearer ${TOKEN}` }, extra || {});
}

// repoURL 拼装 /repository/<仓库>/<路径> 的完整地址。
export function repoURL(repo, path) {
  return `${BASE_URL}/repository/${repo}/${path}`;
}

// requestParams 组装请求参数：请求头 + 可选标签 + 可选响应体类型。
export function requestParams(options) {
  const params = { headers: authHeaders(options && options.headers) };
  if (options && options.tags) {
    params.tags = options.tags;
  }
  if (options && options.responseType) {
    params.responseType = options.responseType;
  }
  return params;
}

// getAsset 拉取一件制品；responseType 为 "binary" 时 res.body 是 ArrayBuffer。
export function getAsset(repo, path, options) {
  return http.get(repoURL(repo, path), requestParams(options));
}

// putAsset 发布一件制品（body 可为字符串 / ArrayBuffer / 共享数组视图）。
export function putAsset(repo, path, body, options) {
  const headers = { "Content-Type": "application/octet-stream" };
  return http.put(
    repoURL(repo, path),
    body,
    requestParams(Object.assign({ headers }, options || {})),
  );
}

// smallPath 返回预置小文件池中的第 i 件制品路径。
export function smallPath(i) {
  return `small/${String(i % SMALL_OBJECTS).padStart(4, "0")}.bin`;
}

// writePath 返回写键池中的第 i 个路径（固定键池 = 覆盖写，不新增资产）。
export function writePath(vu, key) {
  return `write/vu-${vu}-${key % WRITE_KEYS}.bin`;
}

// proxyKey 返回 proxy 冷 / 热场景键池中的第 i 个键。
export function proxyKey(i) {
  return `pool/obj-${String(i % POOL).padStart(4, "0")}.bin`;
}

// defaultOptions 生成场景通用 options：
//   - 关闭 thresholds（本轮不出阈值结论）；
//   - 固定 summaryTrendStats，使 handleSummary 能取到 p50 / p95 / p99；
//   - gracefulStop 归到场景配置内（顶层写 gracefulStop 不是合法字段，k6 会告警并忽略）：
//     留出 10 秒让在途大文件请求收尾，避免把中断当成错误计入报告。
export function defaultOptions(scenarioName, scenarioConfig) {
  const scenarios = {};
  const config = Object.assign({ gracefulStop: "10s" }, scenarioConfig);
  scenarios[scenarioName] = config;
  return {
    scenarios,
    thresholds: {},
    summaryTrendStats: ["avg", "min", "med", "p(50)", "p(95)", "p(99)", "max", "count"],
  };
}

// checkOK 记录一次状态码断言并返回是否通过。
export function checkOK(response, name, expected) {
  const want = expected || 200;
  return check(response, { [`${name} 返回 ${want}`]: (r) => r.status === want });
}

// ---------------------------------------------------------------------------
// 非 2xx 失败取证：把响应体头部记进报告，必要时能直接看到服务端的错误文案
//
// 背景：一次基线里出现过 1×500 与 1×404，报告只留下状态码区间，服务端错误文案没进任何日志，
// 事后无法归因。本模块让「下一次出现」自带证据。
//
// 为什么走一行结构化日志、而不是直接写进 k6 报告字段：handleSummary 只能看到聚合指标，
// 自由文本没有跨 VU 通道——带标签的文本既不会出现在 data.metrics（实测：无 thresholds 时
// 标签子指标为空；声明 thresholds 也只生成一条按阈值标签集命名的子指标），Counter / Trend
// 又只能聚合数字。于是每个 VU 在首次遇到某类失败时打印一行固定格式，由
// scripts/load/run.ps1 与 run.sh 收集、聚合后写进报告的 failures 数组（两脚本同名同语义）。
//
// 行格式（各字段已脱敏、单行、不含引号与竖线，最朴素的解析器也能切开）：
//   LOADHARNESS_FAILURE|<status>|<path>|<bodySnippet>
export const FAILURE_LINE_PREFIX = "LOADHARNESS_FAILURE";
// 正文片段上限（字符）：够看出服务端错误文案，又不把报告撑大。
export const FAILURE_SNIPPET_LIMIT = 500;
// 每个 VU 最多记录多少类失败：失败极罕见，真出问题时也不该让日志淹没压测输出。
const FAILURE_KINDS_PER_VU = 8;

// 已记录过的失败（模块级变量 = 每个 VU 各一份）：键为 status|path|bodySnippet。
const reportedFailures = {};

// sanitizeSnippet 把响应体整理成可安全落进报告的单行片段：
//   - 换行 / 制表符折叠成空格，其它控制字符去掉，避免把结构化行拆开；
//   - 反斜杠归一成斜杠，再抹掉绝对路径（报告与脚本都不得出现本机路径；
//     k6 的日志层本身也会吞掉反斜杠，先归一更稳）；
//   - 凭据痕迹（Bearer 令牌、JWT、token=/password: 之类赋值）统一替换为占位符；
//   - 引号与竖线是传输分隔符，替换成视觉等价的安全字符；
//   - 截断到 FAILURE_SNIPPET_LIMIT 个字符。
export function sanitizeSnippet(text) {
  let out = typeof text === "string" ? text : "";
  out = out.replace(/[\r\n\t]/g, " ");
  // eslint-disable-next-line no-control-regex
  out = out.replace(/[\u0000-\u0008\u000b\u000c\u000e-\u001f\u007f]/g, "");
  out = out.replace(/\\/g, "/");
  // 盘符规则要求前面不是字母数字（用捕获组代替 lookbehind：goja 的正则不支持后者），
  // 否则会把 URL 里的 "http:/" 误判成盘符路径。
  out = out.replace(/(^|[^A-Za-z0-9])([A-Za-z]:\/[^\s"']*)/g, "$1<本机路径>");
  out = out.replace(/\/(?:home|Users|tmp|private\/var|var\/folders)\/[^\s"']*/g, "<本机路径>");
  out = out.replace(/\bBearer\s+\S+/gi, "Bearer <已脱敏>");
  out = out.replace(/\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{4,}/g, "<已脱敏>");
  out = out.replace(/(token|secret|password|authorization)\s*[=:]\s*\S+/gi, "$1=<已脱敏>");
  out = out.replace(/\|/g, "｜").replace(/"/g, "'");
  out = out.replace(/\s+/g, " ").trim();
  if (out.length > FAILURE_SNIPPET_LIMIT) {
    out = `${out.slice(0, FAILURE_SNIPPET_LIMIT - 1)}…`;
  }
  return out;
}

// snippetOf 取响应体的头部文本：k6 里 body 默认是字符串，
// responseType: "binary" 时是 ArrayBuffer（取头部字节按 UTF-8 解码）。
function snippetOf(response) {
  const body = response ? response.body : null;
  if (typeof body === "string") {
    return body;
  }
  if (body && typeof body.byteLength === "number") {
    let bytes = new Uint8Array(body);
    if (bytes.length > FAILURE_SNIPPET_LIMIT * 2) {
      bytes = bytes.subarray(0, FAILURE_SNIPPET_LIMIT * 2);
    }
    try {
      return new TextDecoder().decode(bytes);
    } catch (err) {
      // 解码器不可用时退回逐字节转换：只影响非 ASCII 文案的可读性。
      let text = "";
      for (let i = 0; i < bytes.length; i += 1) {
        text += String.fromCharCode(bytes[i]);
      }
      return text;
    }
  }
  return "";
}

// failurePathOf 从响应 URL 里取出请求路径（去掉协议与主机）：
// 报告只需要「哪个接口/哪件制品」，主机名与端口不入报告。
function failurePathOf(response) {
  const url = response && response.url ? String(response.url) : "";
  const match = /^[A-Za-z][A-Za-z0-9+.-]*:\/\/[^/]*(\/.*)$/.exec(url);
  return sanitizeSnippet(match ? match[1] : url);
}

// recordFailure 记录一次非 2xx 失败：每个 VU 对同一 (status, path, bodySnippet) 只打一行
// （模块级状态即 VU 级状态），因此报告的 failures[].count 是「被记录的行数」，
// 并发下可能小于真实失败次数——真实失败总数以 errorStatus / errorRate 为准。
export function recordFailure(response) {
  const status = response && response.status ? response.status : 0;
  if (status >= 200 && status < 300) {
    return;
  }
  const path = failurePathOf(response);
  const bodySnippet = sanitizeSnippet(snippetOf(response));
  const key = `${status}|${path}|${bodySnippet}`;
  if (reportedFailures[key]) {
    return;
  }
  if (Object.keys(reportedFailures).length >= FAILURE_KINDS_PER_VU) {
    return;
  }
  reportedFailures[key] = true;
  // 失败原样进压测日志（stderr）：包装脚本按前缀收集，操作者也能当场看到。
  console.log(`${FAILURE_LINE_PREFIX}|${status}|${path}|${bodySnippet}`);
}

// trackResult 记录一次请求结果：错误率进 errors（Rate），失败请求的状态码进 errorStatus（Trend）。
// 只报错误率无法区分「上游 502」与「鉴权 401」，失败状态码是报告里唯一的排障入口。
// errorStatus 只统计失败样本，全部成功时它的 count 为 0、min / max 为空。
// 非 2xx 的失败顺带交给 recordFailure 取证（响应体头部进报告），因此各场景不必各自接线。
export function trackResult(errors, errorStatus, response, ok) {
  errors.add(!ok);
  if (!ok && errorStatus) {
    errorStatus.add(response && response.status ? response.status : 0);
  }
  if (!ok) {
    recordFailure(response);
  }
}

// pickNumber 返回第一个有限数值：分位值依赖 summaryTrendStats，被 K6_SUMMARY_TREND_STATS
// 覆盖时 p(50) / p(95) / p(99) 会缺席（handleSummary 直接读 undefined.toFixed 会抛错），
// 这里按语义就近回退到其它统计量，取不到则给 null，由渲染层显示「不适用」。
function pickNumber(...values) {
  for (const value of values) {
    if (typeof value === "number" && Number.isFinite(value)) {
      return value;
    }
  }
  return null;
}

// trendValues 从 handleSummary 的 data 中取出某个 Trend 的统计值。
function trendValues(data, name) {
  const metric = data.metrics[name];
  if (!metric || !metric.values) {
    return null;
  }
  const v = metric.values;
  return {
    count: pickNumber(v.count),
    rate: pickNumber(v.rate),
    avg: pickNumber(v.avg),
    min: pickNumber(v.min),
    max: pickNumber(v.max),
    // p(50) 优先取 p(50)，退回中位数 / 平均值；p(95) / p(99) 缺席时退回最大值，
    // 并在报告的 notes 里注明「已降级」，避免把回退值当成真分位。
    p50: pickNumber(v["p(50)"], v.med, v.avg, v.min, v.max),
    p95: pickNumber(v["p(95)"], v.max, v["p(50)"], v.med, v.avg),
    p99: pickNumber(v["p(99)"], v.max, v["p(95)"], v.avg),
  };
}

// measurementWindow 计算**测量窗口**（秒）：sum(iteration_duration) / VUS。
//
// 为什么不用「k6 进程运行区间」：那个口径含 k6 启动、VU 初始化与 setup() 预热段，
// 单飞这类总时长很短的场景里偏差可达数倍（旧基线 9.217 ops/s 与实际负载期差约 5 倍）。
// 闭合模型（constant-vus / per-vu-iterations）下 VU 全程占用，各 VU 迭代耗时之和 ÷ 并发度
// 即负载窗口的上界近似；iteration_duration 只覆盖 default 函数的迭代，天然排除 setup 预热。
// 两个包装脚本用同一条定义（读本字段），差异只在取不到窗口时的回退提示。
function measurementWindow(data) {
  const metric = data.metrics.iteration_duration;
  const values = metric && metric.values ? metric.values : null;
  const count = values ? pickNumber(values.count) : null;
  const avg = values ? pickNumber(values.avg) : null;
  const vus = VUS > 0 ? VUS : null;
  const seconds = count !== null && avg !== null && vus ? (count * avg) / vus / 1000 : null;
  return {
    method: "sum(iteration_duration)/vus",
    source: seconds === null ? "unavailable" : "iteration_duration",
    seconds,
    iterationCount: count,
    iterationAvgMillis: avg,
    vus,
    definition:
      "测量窗口 = sum(iteration_duration)/VUS：闭合模型下近似等于负载窗口，" +
      "剔除 k6 启动与 setup() 预热段；与 wallClockSeconds（k6 全程）不同，不可混用",
  };
}

// counterValues 从 handleSummary 的 data 中取出某个 Counter / Rate 的取值。
function scalarValue(data, name) {
  const metric = data.metrics[name];
  if (!metric || !metric.values) {
    return null;
  }
  const v = metric.values;
  if (v.count !== undefined) {
    return v.count;
  }
  if (v.rate !== undefined) {
    return v.rate;
  }
  return v.value !== undefined ? v.value : null;
}

// 默认预热口径：预热在 setup() 内完成并被剔除。
// 场景与默认不同时（不预热 / 只预热部分成员）必须在自己的 meta.warmup 里写实情，
// 否则报告会替场景写一句不成立的说明（单飞场景刻意不预热，proxy / group 只预热 hosted 成员）。
const DEFAULT_WARMUP = {
  performed: true,
  excluded: true,
  detail: "预热在 setup() 内完成，不进入任何自建指标",
};

// 零样本 Trend 的显式补值：error_status_code 只统计失败请求，**零失败时 k6 不会采集这个
// 指标**（没有样本），报告里直接缺席会让 failureStatus 变成三个 null。它其实是有意义的零值
// （0 次失败），这里显式补上 count=0、其余为 null；其余 Trend 缺席说明场景没跑起来，不补零。
const FAILURE_STATUS_METRIC = "error_status_code";
const EMPTY_TRENDS = {
  [FAILURE_STATUS_METRIC]: {
    count: 0,
    rate: null,
    avg: null,
    min: null,
    max: null,
    p50: null,
    p95: null,
    p99: null,
  },
};

// finalize 把 k6 的原始 data 整理为结构化结果：
// 报告只认这里的 metrics / counters，k6 内建 http_* 只作参考（含 setup 预热请求）。
export function finalize(data, meta) {
  const metrics = {};
  for (const name of meta.metrics || []) {
    const values = trendValues(data, name) || EMPTY_TRENDS[name] || null;
    if (values) {
      metrics[name] = values;
    }
  }
  const counters = {};
  for (const name of meta.counters || []) {
    const value = scalarValue(data, name);
    if (value !== null) {
      counters[name] = value;
    }
  }
  const rates = {};
  for (const name of meta.rates || []) {
    const value = scalarValue(data, name);
    if (value !== null) {
      rates[name] = value;
    }
  }
  // 测量区间内的操作总数只取各阶段的耗时样本；失败状态码是同一请求的附加诊断。
  let operations = 0;
  for (const name of Object.keys(metrics)) {
    if (name !== FAILURE_STATUS_METRIC) {
      operations += metrics[name].count || 0;
    }
  }
  const httpReqs = data.metrics.http_reqs;
  const failed = data.metrics.http_req_failed;
  const notes = (meta.notes || []).slice();
  // 分位缺失（summaryTrendStats 被覆盖）时如实注明：报告里的分位是回退值或空值。
  // 失败状态码指标不参与该检查：它零样本时本来就没有分位（见 EMPTY_TRENDS），不是降级。
  const missing = [];
  for (const name of Object.keys(metrics)) {
    if (name === FAILURE_STATUS_METRIC) {
      continue;
    }
    for (const key of ["p50", "p95", "p99"]) {
      if (metrics[name][key] === null) {
        missing.push(`${name}.${key}`);
      }
    }
  }
  if (missing.length > 0) {
    notes.push(
      `分位降级：${missing.join("、")} 取不到值（summaryTrendStats 被覆盖？），` +
        `报告中该项为就近回退值或 null，不作为分位结论`,
    );
  }
  return {
    scenario: meta.scenario,
    phases: meta.phases,
    params: meta.params,
    // 预热口径按场景取真值：单飞不预热、proxy / group 只预热 hosted 成员。
    warmup: meta.warmup ? meta.warmup : DEFAULT_WARMUP,
    // 吞吐分母口径（测量窗口），包装脚本读 window.seconds。
    window: measurementWindow(data),
    notes,
    metrics,
    counters,
    rates,
    operations,
    reference: {
      http_reqs: httpReqs ? httpReqs.values.count : null,
      http_req_failed_rate: failed ? failed.values.rate : null,
      wallClockNote: "wallClockSeconds 由包装脚本按 k6 进程运行区间测量，含启动与预热，仅作参考",
      note: "k6 内建 http_* 指标包含 setup 预热请求，仅供参考；报告口径以 metrics/counters/rates 为准",
    },
  };
}

// formatNumber 渲染一个可能缺失的统计量：缺失显示「不适用」，不抛错。
function formatNumber(value, digits) {
  return typeof value === "number" && Number.isFinite(value) ? value.toFixed(digits) : "不适用";
}

// formatText 生成简要的中文文本摘要，随 stdout 输出（不依赖外部 jslib）。
export function formatText(report) {
  const lines = [`场景 ${report.scenario}：阶段 ${report.phases.join(" / ")}`];
  for (const name of Object.keys(report.metrics)) {
    const m = report.metrics[name];
    lines.push(
      `  ${name}: count=${m.count} p50=${formatNumber(m.p50, 2)}ms ` +
        `p95=${formatNumber(m.p95, 2)}ms p99=${formatNumber(m.p99, 2)}ms max=${formatNumber(m.max, 2)}ms`,
    );
  }
  for (const name of Object.keys(report.counters)) {
    lines.push(`  ${name}: ${report.counters[name]}`);
  }
  for (const name of Object.keys(report.rates)) {
    lines.push(`  ${name}: ${(report.rates[name] * 100).toFixed(3)}%`);
  }
  if (report.window && report.window.seconds !== null) {
    lines.push(`  测量窗口：${formatNumber(report.window.seconds, 3)}s（${report.window.method}）`);
  }
  for (const note of report.notes) {
    lines.push(`  说明：${note}`);
  }
  return `${lines.join("\n")}\n`;
}

// handleSummaryFactory 生成场景的 handleSummary：stdout 打文本摘要，
// K6_REPORT_PATH 存在时另写一份结构化 JSON 供包装脚本合并进最终报告。
export function handleSummaryFactory(meta) {
  return function handleSummary(data) {
    const report = finalize(data, meta);
    const outputs = { stdout: formatText(report) };
    if (REPORT_PATH) {
      outputs[REPORT_PATH] = JSON.stringify(report, null, 2);
    }
    return outputs;
  };
}
