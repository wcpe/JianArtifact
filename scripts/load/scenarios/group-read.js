// 场景⑤：group 聚合读（FR-150）。
//
// 负载形态：固定并发（constant-vus）闭环，在同一个 group 仓库上交替读两类路径：
//   - hosted 成员路径（预置小文件池）：成员本地命中，代表聚合读的「直通」分支；
//   - proxy 成员路径（pool 键池）：首次需回源，之后走缓存 —— 前池大小个迭代是冷的。
// 报告按三个分支各记一个 Trend，避免把 hosted 直通与 proxy 回源混成一条分布。
// hosted 成员键按 hosted 分支自己的序号轮转，覆盖**全部**播种键（见 default 内注释）。
//
// 口径说明：group 读的缓存结果恒为 unknown（既有语义：首个命中成员在解析层无法可靠判定，
// 见 domain 的 sealCacheOutcome），因此本场景在 /metrics 里只会看到 cache_result=unknown，
// 这不是缺陷、也不影响延迟分布。
import { Counter, Rate, Trend } from "k6/metrics";
import exec from "k6/execution";

import {
  DURATION,
  GROUP_REPO,
  POOL,
  SMALL_OBJECTS,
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

const hostedLatency = new Trend("group_hosted_ms", true);
const proxyColdLatency = new Trend("group_proxy_cold_ms", true);
const proxyHotLatency = new Trend("group_proxy_hot_ms", true);
const groupBytes = new Counter("group_bytes_total");
const coldIterations = new Counter("group_proxy_cold_iterations");
const errors = new Rate("errors");
// 失败请求的状态码：只统计失败样本，用来区分「上游 5xx」与「鉴权 4xx」。
// 用 Trend 而不是带标签的 Counter：k6 只在定义了阈值时才为带标签样本建子指标，
// 标签分布读不到；Trend 的 min / max 直接给出失败状态码区间。
const errorStatus = new Trend("error_status_code", false);

const scenarioName = "group-read";

export const options = defaultOptions(scenarioName, {
  executor: "constant-vus",
  vus: VUS,
  duration: DURATION,
});

// setup 预热只拉 hosted 成员（预置小文件）：group 的 proxy 成员路径必须保持冷态，
// 否则「聚合读里首次回源的分支」会被预热抹掉。
export function setup() {
  for (let i = 0; i < WARMUP; i += 1) {
    getAsset(GROUP_REPO, smallPath(i), { tags: { phase: "warmup" } });
  }
  return { pool: POOL };
}

export default function () {
  const index = exec.scenario.iterationInTest;
  // 交替读 hosted 成员与 proxy 成员：两类路径各占一半迭代。
  if (index % 2 === 0) {
    // hosted 成员路径按「hosted 分支自己的序号」轮转取键。
    // 这里不能用场景迭代序号取模：hosted 分支只在偶数迭代执行，index % SMALL_OBJECTS
    // 只会命中池内偶数下标 —— 64 件制品里只读到 32 件，键池取样偏差一半
    // （与其它场景「轮转读遍整个池」的口径不一致）。按分支序号取模对任意池大小都覆盖全部键。
    const hostedIndex = Math.floor(index / 2) % SMALL_OBJECTS;
    const response = getAsset(GROUP_REPO, smallPath(hostedIndex));
    const ok = checkOK(response, "GET group（hosted 成员）", 200);
    trackResult(errors, errorStatus, response, ok);
    if (ok) {
      hostedLatency.add(response.timings.duration);
      groupBytes.add(response.body ? response.body.length : 0);
    }
    return;
  }
  const proxyIndex = Math.floor(index / 2) % POOL;
  const response = getAsset(GROUP_REPO, proxyKey(proxyIndex));
  const ok = checkOK(response, "GET group（proxy 成员）", 200);
  trackResult(errors, errorStatus, response, ok);
  if (!ok) {
    return;
  }
  const proxyPass = Math.floor(index / 2);
  if (proxyPass < POOL) {
    // 池内每个键的首次聚合读：需要经成员回源，是本场景的冷分支。
    proxyColdLatency.add(response.timings.duration);
    coldIterations.add(1);
    return;
  }
  proxyHotLatency.add(response.timings.duration);
  groupBytes.add(response.body ? response.body.length : 0);
}

export const handleSummary = handleSummaryFactory({
  scenario: scenarioName,
  phases: ["hosted-member", "proxy-member-cold", "proxy-member-hot"],
  params: {
    vus: VUS,
    duration: DURATION,
    pool: POOL,
    hostedPoolObjects: SMALL_OBJECTS,
    warmupRounds: WARMUP,
    expectedUpstreamFetches: POOL,
  },
  metrics: ["error_status_code", "group_hosted_ms", "group_proxy_cold_ms", "group_proxy_hot_ms"],
  counters: ["group_bytes_total", "group_proxy_cold_iterations"],
  rates: ["errors"],
  warmup: {
    performed: true,
    excluded: true,
    detail: "预热只拉 hosted 成员路径（proxy 成员保持冷态）；预热请求不进入任何自建指标",
  },
  notes: [
    "group 读的 cache_result 恒为 unknown（既有语义），不影响延迟分布口径",
    "冷分支 = proxy 成员池内每个键的首次聚合读，预期回源次数等于池大小",
    "预热只覆盖 hosted 成员路径，proxy 成员路径保持冷态以保留冷分支样本",
    "hosted 成员键按本分支自己的序号轮转：覆盖全部播种键（改前用场景迭代序号取模，" +
      "只命中偶数下标 = 半个池）；hosted 分支样本总数不变，但单键重复次数减半、" +
      "覆盖面由半池变为整池，其延迟分布与字节量因此代表整个池而不是其中一半",
  ],
});
