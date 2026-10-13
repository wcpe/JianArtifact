// 场景②：hosted 大文件流式上传 / 下载（FR-150）。
//
// 负载形态：固定并发（constant-vus）闭环，每迭代交替一次大文件上传与一次大文件下载，
// 两端都消费完整正文（下载用 responseType: "binary" 并按 byteLength 记录字节数）。
// 关注点：服务端内存与文件大小解耦——报告取 harness 进程自身的堆峰值（含基线差值）。
//
// k6 侧内存说明：k6 必然把响应体读进内存，且请求体需要一份完整字节。
// 上传正文用 SharedArray 在 VU 间共享（只保留一份副本），默认 VUS 取 2 以控制 k6 自身占用；
// 因此本场景的并发度低于其它场景，属测量装置限制，不是被测上限。
import { Counter, Rate, Trend } from "k6/metrics";
import { SharedArray } from "k6/data";
import { check } from "k6";
import {
  BIG_BYTES,
  BIG_PATH,
  DURATION,
  HOSTED_REPO,
  VUS,
  WARMUP,
  checkOK,
  defaultOptions,
  getAsset,
  handleSummaryFactory,
  putAsset,
  trackResult,
} from "../lib.js";

const uploadLatency = new Trend("upload_ms", true);
const downloadLatency = new Trend("download_ms", true);
const uploadBytes = new Counter("upload_bytes_total");
const downloadBytes = new Counter("download_bytes_total");
const errors = new Rate("errors");
// 失败请求的状态码：只统计失败样本，用来区分「上游 5xx」与「鉴权 4xx」。
// 用 Trend 而不是带标签的 Counter：k6 只在定义了阈值时才为带标签样本建子指标，
// 标签分布读不到；Trend 的 min / max 直接给出失败状态码区间。
const errorStatus = new Trend("error_status_code", false);

const scenarioName = "hosted-large";

// 上传正文：确定性字节，跨 VU 共享一份副本。
// 这里**必须**用字符串：SharedArray 的数据要经序列化分发给各 VU，放 Uint8Array 会被摊成
// 逐元素对象（8M 级属性）而挂在 VU 初始化阶段——实测 8MiB 即卡死不返回。
// 各 VU 上传同一份内容到各自的键：blob 内容寻址会去重，磁盘占用不随并发线性增长。
const bigBody = new SharedArray("big-body", () => ["x".repeat(BIG_BYTES)])[0];

export const options = defaultOptions(scenarioName, {
  executor: "constant-vus",
  vus: VUS,
  duration: DURATION,
});

// setup 预热：先各跑一轮上传与下载，把 blob 目录、页缓存与连接带到稳定态并剔除出测量区间。
export function setup() {
  for (let i = 0; i < WARMUP; i += 1) {
    putAsset(HOSTED_REPO, "big/warmup.bin", bigBody, { tags: { phase: "warmup" } });
    getAsset(HOSTED_REPO, BIG_PATH, { tags: { phase: "warmup" }, responseType: "binary" });
  }
  return { bigBytes: BIG_BYTES };
}

export default function () {
  // 交替上传 / 下载：偶数迭代上传到本 VU 的固定键（覆盖写，磁盘占用与并发度同阶），
  // 奇数迭代从预置大文件下载整份正文。
  if (__ITER % 2 === 0) {
    const path = `big/vu-${__VU}.bin`;
    const response = putAsset(HOSTED_REPO, path, bigBody);
    const ok = checkOK(response, "PUT 大文件", 201);
    trackResult(errors, errorStatus, response, ok);
    if (ok) {
      uploadLatency.add(response.timings.duration);
      uploadBytes.add(BIG_BYTES);
    }
    return;
  }
  const response = getAsset(HOSTED_REPO, BIG_PATH, { responseType: "binary" });
  const statusOK = checkOK(response, "GET 大文件", 200);
  // 截断的正文同样可能带 200：必须按预置大小核对正文长度，
  // 否则「下载成功」可能只是拿到一段被截断的字节（也把 k6 侧接收量记账记成假的）。
  const sizeOK = check(response, {
    下载正文长度与预置大小一致: (r) => Boolean(r.body && r.body.byteLength === BIG_BYTES),
  });
  const ok = statusOK && sizeOK;
  trackResult(errors, errorStatus, response, ok);
  if (ok) {
    downloadLatency.add(response.timings.duration);
    downloadBytes.add(response.body ? response.body.byteLength : 0);
  }
}

export const handleSummary = handleSummaryFactory({
  scenario: scenarioName,
  phases: ["upload-big", "download-big"],
  params: {
    vus: VUS,
    duration: DURATION,
    bigBytes: BIG_BYTES,
    bigPath: BIG_PATH,
    warmupRounds: WARMUP,
  },
  metrics: ["error_status_code", "upload_ms", "download_ms"],
  counters: ["upload_bytes_total", "download_bytes_total"],
  rates: ["errors"],
  warmup: {
    performed: true,
    excluded: true,
    detail: "预热在 setup() 内对上传与下载各跑一轮，不进入任何自建指标",
  },
  notes: [
    "下载以 responseType=binary 消费完整正文并按 byteLength 记账，不用 Content-Length 估算",
    "并发度默认取 2：k6 必须把整份正文读进内存，并发再高会先撞到测量装置自身的内存上限",
    "服务端内存证据取 harness 进程的堆峰值与采样基线差值（见 /__loadharness/stats 的 memory 字段）",
  ],
});
