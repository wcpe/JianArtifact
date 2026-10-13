// 场景④：proxy 同键并发首拉（single-flight 合并，FR-150）。
//
// 负载形态：per-vu-iterations，每个 VU 只跑一个迭代、只发一次请求 —— 于是全部并发
// 同时压在**同一个从未被拉取过的新键**上。被测条件成立的前提有两个，缺一不可：
//   1. 键必须是冷的：键名里带本次运行的 runId（取自 harness 自检端点），
//      换一次 harness 运行就是新键；用已经热过的键做并发首拉只能证明「缓存有效」，
//      证明不了「并发回源被合并」；
//   2. 冷回源窗口必须宽于并发请求的到达间隔：harness 的 -upstream-delay 就是为此设的
//      （包装脚本对本场景默认加大到 300ms）。
// 证据口径：harness 桩上游按路径记账，报告给出「该键的 GET 命中数 == 1」，
// 同时给出并发请求总数（应为 VUS）。
//
// 预热：本场景**刻意不预热**——预热目标键恰好会毁掉被测条件。首字节链路与连接
// 建立抖动由包装脚本在 k6 之前的就绪探测吸收。
import { Counter, Rate, Trend } from "k6/metrics";

import {
  PROXY_REPO,
  STATS_URL,
  VUS,
  checkOK,
  defaultOptions,
  getAsset,
  handleSummaryFactory,
  trackResult,
} from "../lib.js";

import http from "k6/http";

const sfLatency = new Trend("sf_ms", true);
const sfRequests = new Counter("sf_requests");
const errors = new Rate("errors");
// 失败请求的状态码：只统计失败样本，用来区分「上游 5xx」与「鉴权 4xx」。
// 用 Trend 而不是带标签的 Counter：k6 只在定义了阈值时才为带标签样本建子指标，
// 标签分布读不到；Trend 的 min / max 直接给出失败状态码区间。
const errorStatus = new Trend("error_status_code", false);

const scenarioName = "proxy-singleflight";

export const options = defaultOptions(scenarioName, {
  executor: "per-vu-iterations",
  vus: VUS,
  iterations: 1,
  maxDuration: "2m",
});

// setup 取本次运行的 runId，据此构造一个全新键。setup 只打自检端点，不触碰协议读路径。
export function setup() {
  const stats = http.get(STATS_URL);
  if (stats.status !== 200) {
    throw new Error(`读取 ${STATS_URL} 失败（状态码 ${stats.status}）：无法取得本次运行标识`);
  }
  const runId = stats.json("runId");
  return { key: `sf/shared-${runId}.bin`, runId };
}

export default function (data) {
  const response = getAsset(PROXY_REPO, data.key);
  const ok = checkOK(response, "GET 同键并发首拉", 200);
  trackResult(errors, errorStatus, response, ok);
  sfRequests.add(1);
  if (ok) {
    sfLatency.add(response.timings.duration);
  }
}

export const handleSummary = handleSummaryFactory({
  scenario: scenarioName,
  phases: ["singleflight-first-pull"],
  params: {
    vus: VUS,
    iterationsPerVu: 1,
    keyPattern: "sf/shared-<runId>.bin",
    expectedConcurrentRequests: VUS,
    expectedUpstreamFetches: 1,
  },
  metrics: ["error_status_code", "sf_ms"],
  counters: ["sf_requests"],
  rates: ["errors"],
  warmup: {
    performed: false,
    excluded: false,
    detail: "本场景刻意不预热：预热目标键会把键做热，被测的冷回源条件随之消失",
  },
  notes: [
    "每个 VU 只发一次请求，全部并发压在同一冷键上；键名含 runId，保证每次运行都是新键",
    "判定条件是 harness 桩上游对该键的 GET 命中数恰为 1（同键 N 并发只回源一次）",
    "本场景不预热：预热目标键会让键变热，被测条件随之消失",
  ],
});
