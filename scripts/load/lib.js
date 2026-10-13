// k6 压测脚本共享助手（FR-150）。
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

// trackResult 记录一次请求结果：错误率进 errors（Rate），失败请求的状态码进 errorStatus（Trend）。
// 只报错误率无法区分「上游 502」与「鉴权 401」，失败状态码是报告里唯一的排障入口。
// errorStatus 只统计失败样本，全部成功时它的 count 为 0、min / max 为空。
export function trackResult(errors, errorStatus, response, ok) {
  errors.add(!ok);
  if (!ok && errorStatus) {
    errorStatus.add(response && response.status ? response.status : 0);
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
  // 测量区间内的操作总数：包装脚本据此算吞吐（ops/s）。
  let operations = 0;
  for (const name of Object.keys(metrics)) {
    operations += metrics[name].count || 0;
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
