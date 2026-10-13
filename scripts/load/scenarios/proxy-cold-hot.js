// 场景③：proxy 冷回源 vs 热命中（FR-150）。
//
// 负载形态：固定并发（constant-vus）闭环，键取固定池（pool/obj-0000.bin…）。
// 阶段判定：场景级迭代序号 < 池大小时，该迭代落在「池内每个键的第一次拉取」上 = 冷回源；
// 其余迭代都是已缓存键的重复拉取 = 热命中。冷键在本次迭代内紧接着再拉一次，作为热侧对照样本。
// 冷 / 热各记一个 Trend，报告据此给出同一并发度下的两条延迟分布。
//
// 上游回源次数由 harness 的桩上游计数给出（报告里的 upstreamFetches）：
// 本场景的预期值等于池大小（每个冷键恰好 1 次回源），热迭代不应产生任何回源。
import { Counter, Rate, Trend } from "k6/metrics";
import exec from "k6/execution";

import {
  DURATION,
  HOSTED_REPO,
  POOL,
  PROXY_REPO,
  VUS,
  WARMUP,
  checkOK,
  defaultOptions,
  getAsset,
  handleSummaryFactory,
  proxyKey,
  smallPath,
  trackResult,
} from "../lib.js";

const coldLatency = new Trend("cold_ms", true);
const hotLatency = new Trend("hot_ms", true);
const coldIterations = new Counter("cold_iterations");
const hotIterations = new Counter("hot_iterations");
const hotBytes = new Counter("hot_bytes_total");
const errors = new Rate("errors");
// 失败请求的状态码：只统计失败样本，用来区分「上游 5xx」与「鉴权 4xx」。
// 用 Trend 而不是带标签的 Counter：k6 只在定义了阈值时才为带标签样本建子指标，
// 标签分布读不到；Trend 的 min / max 直接给出失败状态码区间。
const errorStatus = new Trend("error_status_code", false);

const scenarioName = "proxy-cold-hot";

export const options = defaultOptions(scenarioName, {
  executor: "constant-vus",
  vus: VUS,
  duration: DURATION,
});

// setup 预热：**不能**预热 proxy 池内任何键——预热即等于替被测对象做掉了冷回源，
// 冷阶段会退化成热命中。热身改为拉预置小文件（走 hosted，不触碰上游），
// 这样「桩上游回源次数 == 池大小」才是干净的单飞 / 缓存证据。
export function setup() {
  for (let i = 0; i < WARMUP; i += 1) {
    getAsset(HOSTED_REPO, smallPath(i), { tags: { phase: "warmup" } });
  }
  return { pool: POOL };
}

// fetchKey 拉取一个键并按命中阶段记账；cold 为真时记冷回源样本，否则记热命中样本。
function fetchKey(key, cold) {
  const response = getAsset(PROXY_REPO, key);
  const ok = checkOK(response, cold ? "GET 冷回源" : "GET 热命中", 200);
  trackResult(errors, errorStatus, response, ok);
  if (!ok) {
    return false;
  }
  if (cold) {
    coldLatency.add(response.timings.duration);
    coldIterations.add(1);
    return true;
  }
  hotLatency.add(response.timings.duration);
  hotIterations.add(1);
  hotBytes.add(response.body ? response.body.length : 0);
  return true;
}

export default function () {
  // iterationInTest 是场景级共享序号：前 POOL 个迭代恰好覆盖池内每个键的首次拉取。
  const index = exec.scenario.iterationInTest % POOL;
  const key = proxyKey(index);
  const cold = exec.scenario.iterationInTest < POOL;
  if (fetchKey(key, cold) && cold) {
    // 冷键的第二次拉取：同一并发度下的热命中对照样本。
    fetchKey(key, false);
  }
}

export const handleSummary = handleSummaryFactory({
  scenario: scenarioName,
  phases: ["cold", "hot"],
  params: {
    vus: VUS,
    duration: DURATION,
    pool: POOL,
    warmupRounds: WARMUP,
    expectedUpstreamFetches: POOL,
  },
  metrics: ["error_status_code", "cold_ms", "hot_ms"],
  counters: ["cold_iterations", "hot_iterations", "hot_bytes_total"],
  rates: ["errors"],
  warmup: {
    performed: true,
    excluded: true,
    detail: "预热只拉 hosted 预置小文件（不触碰 proxy 键池）；预热请求不进入任何自建指标",
  },
  notes: [
    "冷键数 = 池大小：池内每个键的首次拉取恰好构成一次冷回源，后续重复拉取即热命中",
    "预期回源次数等于池大小；热迭代若产生回源即说明缓存未生效（报告给出桩上游实测计数）",
    "冷 / 热是同一次运行内的对照，不跨机比较",
  ],
});
