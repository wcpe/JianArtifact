// 场景①：hosted 小文件并发混合读写（FR-150）。
//
// 负载形态：固定并发（constant-vus）闭环打满——每个迭代按 WRITE_RATIO 决定读还是写，
// 写走固定写键池（覆盖写，不新增资产，仓库规模稳定），读走预置小文件池。
// 测量区间：default 函数内的请求；预热在 setup() 内完成并被显式剔除。
import { Counter, Rate, Trend } from "k6/metrics";
import exec from "k6/execution";

import {
  DURATION,
  HOSTED_REPO,
  SMALL_BYTES,
  SMALL_OBJECTS,
  VUS,
  WARMUP,
  WRITE_KEYS,
  WRITE_RATIO,
  checkOK,
  defaultOptions,
  getAsset,
  handleSummaryFactory,
  putAsset,
  smallPath,
  trackResult,
  writePath,
} from "../lib.js";

// 读 / 写分列两个 Trend：混在一起会让 p95 无法归因。
const readLatency = new Trend("read_ms", true);
const writeLatency = new Trend("write_ms", true);
const readBytes = new Counter("read_bytes_total");
const writeBytes = new Counter("write_bytes_total");
const errors = new Rate("errors");
// 失败请求的状态码：只统计失败样本，用来区分「上游 5xx」与「鉴权 4xx」。
// 用 Trend 而不是带标签的 Counter：k6 只在定义了阈值时才为带标签样本建子指标，
// 标签分布读不到；Trend 的 min / max 直接给出失败状态码区间。
const errorStatus = new Trend("error_status_code", false);

const scenarioName = "hosted-mixed";

export const options = defaultOptions(scenarioName, {
  executor: "constant-vus",
  vus: VUS,
  duration: DURATION,
});

// setup 只做预热：拉一遍读池与写池的代表路径，把连接、进程内缓存与 SQLite 页缓存
// 带进稳定态。setup 的请求不会进入上面的自建指标，因此明确被剔除在测量区间之外。
export function setup() {
  for (let i = 0; i < WARMUP; i += 1) {
    getAsset(HOSTED_REPO, smallPath(i), { tags: { phase: "warmup" } });
    putAsset(HOSTED_REPO, writePath(0, i), "warmup-payload", { tags: { phase: "warmup" } });
  }
  return { startedAt: new Date().toISOString() };
}

export default function () {
  // 按写入比例决定本次迭代的动作；写键池按 VU 与迭代序号轮转，保证并发写落在不同键上。
  if (Math.random() < WRITE_RATIO) {
    const payload = "x".repeat(SMALL_BYTES);
    const response = putAsset(HOSTED_REPO, writePath(__VU, __ITER), payload);
    const ok = checkOK(response, "PUT 小文件", 201);
    trackResult(errors, errorStatus, response, ok);
    if (ok) {
      writeLatency.add(response.timings.duration);
      writeBytes.add(payload.length);
    }
    return;
  }
  // 读池按场景级迭代序号轮转：所有 VU 共享同一序号流，读请求因此均匀铺满整个池。
  const index = (exec.scenario.iterationInTest * 7) % SMALL_OBJECTS;
  const response = getAsset(HOSTED_REPO, smallPath(index));
  const ok = checkOK(response, "GET 小文件", 200);
  trackResult(errors, errorStatus, response, ok);
  if (ok) {
    readLatency.add(response.timings.duration);
    readBytes.add(response.body ? response.body.length : 0);
  }
}

export const handleSummary = handleSummaryFactory({
  scenario: scenarioName,
  phases: ["read", "write"],
  params: {
    vus: VUS,
    duration: DURATION,
    readPoolObjects: SMALL_OBJECTS,
    readObjectBytes: SMALL_BYTES,
    writeRatio: WRITE_RATIO,
    writeKeyPoolPerVu: WRITE_KEYS,
    warmupRounds: WARMUP,
  },
  metrics: ["error_status_code", "read_ms", "write_ms"],
  counters: ["read_bytes_total", "write_bytes_total"],
  rates: ["errors"],
  warmup: {
    performed: true,
    excluded: true,
    detail: "预热在 setup() 内拉一遍读池与写池的代表路径，不进入任何自建指标",
  },
  notes: [
    "写路径为覆盖写固定键池（每 VU 各若干键），仓库资产数稳定、不随时间线性增长",
    "读路径每次迭代取预置小文件池中的一件；不设 sleep，闭环打满即该并发度下的上限吞吐",
  ],
});
