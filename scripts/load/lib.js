// k6 压测脚本共享助手（FR-150）。
//
// 约定：
//   - 一切参数来自 __ENV（由 scripts/load/run.ps1 / run.sh 注入）；缺省值只用于本机手动
//     试跑，正式基线必须以包装脚本的参数为准。
//   - **预热一律放在 setup() 内**：setup 的请求不进入本文件定义的任何 Trend / Counter，
//     因此测量区间天然不含预热；k6 内建 http_* 指标会包含 setup 请求，报告只用自建指标。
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

// trendValues 从 handleSummary 的 data 中取出某个 Trend 的统计值。
function trendValues(data, name) {
  const metric = data.metrics[name];
  if (!metric || !metric.values) {
    return null;
  }
  const v = metric.values;
  return {
    count: v.count,
    rate: v.rate,
    avg: v.avg,
    min: v.min,
    max: v.max,
    p50: v["p(50)"] !== undefined ? v["p(50)"] : v.med,
    p95: v["p(95)"],
    p99: v["p(99)"],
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

// finalize 把 k6 的原始 data 整理为结构化结果：
// 报告只认这里的 metrics / counters，k6 内建 http_* 只作参考（含 setup 预热请求）。
export function finalize(data, meta) {
  const metrics = {};
  for (const name of meta.metrics || []) {
    const values = trendValues(data, name);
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
  return {
    scenario: meta.scenario,
    phases: meta.phases,
    params: meta.params,
    // 预热已剔除：真正被计数的请求只来自 default 函数。
    warmup: { excluded: true, detail: "预热在 setup() 内完成，不进入本报告的任何自建指标" },
    notes: meta.notes || [],
    metrics,
    counters,
    rates,
    operations,
    reference: {
      http_reqs: httpReqs ? httpReqs.values.count : null,
      http_req_failed_rate: failed ? failed.values.rate : null,
      note: "k6 内建 http_* 指标包含 setup 预热请求，仅供参考；报告口径以 metrics/counters/rates 为准",
    },
  };
}

// formatText 生成简要的中文文本摘要，随 stdout 输出（不依赖外部 jslib）。
export function formatText(report) {
  const lines = [`场景 ${report.scenario}：阶段 ${report.phases.join(" / ")}`];
  for (const name of Object.keys(report.metrics)) {
    const m = report.metrics[name];
    lines.push(
      `  ${name}: count=${m.count} p50=${m.p50.toFixed(2)}ms p95=${m.p95.toFixed(2)}ms ` +
        `p99=${m.p99.toFixed(2)}ms max=${m.max.toFixed(2)}ms`,
    );
  }
  for (const name of Object.keys(report.counters)) {
    lines.push(`  ${name}: ${report.counters[name]}`);
  }
  for (const name of Object.keys(report.rates)) {
    lines.push(`  ${name}: ${(report.rates[name] * 100).toFixed(3)}%`);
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
