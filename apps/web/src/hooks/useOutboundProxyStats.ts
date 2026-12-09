// 受管 mihomo 出站代理的观测数据钩子：实时指标轮询 + 分钟级流量趋势。
//
// 为什么单开文件而不是塞进 useAsync：
// useAsync 的语义是「一次取数 + 缓存 + 手动 reload」。实时流量要的是**按秒的自
// 轮询**，且必须满足三条它不提供的约束：
//  1. 后台标签页不轮询（浏览器会把 setInterval 降到 1 次/分钟，等于白拉，还耗后端
//     mihomo 管理 API 的调用配额）；
//  2. 上一轮没回来就不叠加下一轮（mihomo 管理 API 是本地直连，但代理实例可能正忙，
//     叠起来的请求会互相拖慢，读到的还是同一份累计值）；
//  3. 组件卸载 / 代理切换时立刻停表并把在途结果丢弃（否则旧代理的数字会盖到新代理上）。
//
// 累计口径提醒：mihomo 的 upload/download 是**进程生命周期内累计**，会随重启归零。
// 因此本钩子额外按相邻两次采样的差值算出**瞬时速率**（字节/秒）；差值出现负数即判定
// 为实例重启，该点速率记 0 而不是把负值画进图里。

import { useCallback, useEffect, useRef, useState } from "react";

import { getOutboundProxyStats, getOutboundProxyTraffic } from "../api/endpoints";
import type { OutboundProxyStats, OutboundProxyTraffic } from "../api/types";

/** 实时指标轮询间隔。5s 是「看得出在动」与「别把管理 API 打满」的折中。 */
export const OUTBOUND_STATS_POLL_MS = 5000;

/** 趋势图的时间窗选项（分钟）。 */
export const TRAFFIC_RANGES = [
  { value: "1h", minutes: 60 },
  { value: "6h", minutes: 360 },
  { value: "24h", minutes: 1440 },
] as const;

export type TrafficRange = (typeof TRAFFIC_RANGES)[number]["value"];

export interface TrafficRate {
  /** 采样时刻（毫秒时间戳）。 */
  at: number;
  uploadBps: number;
  downloadBps: number;
}

export interface OutboundStatsState {
  stats: OutboundProxyStats | null;
  /** 相邻采样差分得到的瞬时速率序列（最多保留 RATE_HISTORY 个点）。 */
  rates: TrafficRate[];
  loading: boolean;
  error: Error | null;
}

/** 速率序列保留的点数上限：5s × 60 = 5 分钟滚动窗口，够看出「是不是在传」。 */
const RATE_HISTORY = 60;

/**
 * 轮询单个代理的实时指标。
 *
 * proxyId 为 null 时完全不请求（表格里非 mihomo 类型的行不参与观测）。
 */
export function useOutboundProxyStats(proxyId: number | null): OutboundStatsState {
  const [stats, setStats] = useState<OutboundProxyStats | null>(null);
  const [rates, setRates] = useState<TrafficRate[]>([]);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<Error | null>(null);

  // 上一次采样的累计值与时刻：差分算速率用，不参与渲染故用 ref。
  const prevRef = useRef<{ at: number; up: number; down: number } | null>(null);
  // 在途标志：上一轮未完成时本轮直接跳过，避免请求叠加。
  const inflightRef = useRef(false);

  // 换代理（或归零）时清空差分基线，否则会把「另一个代理的累计值」当成同一个序列。
  useEffect(() => {
    prevRef.current = null;
    setStats(null);
    setRates([]);
    setError(null);
  }, [proxyId]);

  const poll = useCallback(async () => {
    if (proxyId === null || inflightRef.current) return;
    inflightRef.current = true;
    try {
      const next = await getOutboundProxyStats(proxyId);
      setStats(next);
      setError(null);

      // available=false 时字节数无意义（服务端不返回，等价 0），不参与差分。
      if (next.available) {
        const now = Date.now();
        const prev = prevRef.current;
        if (prev) {
          // 差分为负 → mihomo 重启后累计归零：本点速率记 0，并重建基线。
          const dUp = next.uploadBytes - prev.up;
          const dDown = next.downloadBytes - prev.down;
          const dtSec = Math.max((now - prev.at) / 1000, 1);
          const up = dUp >= 0 ? dUp / dtSec : 0;
          const down = dDown >= 0 ? dDown / dtSec : 0;
          setRates((list) =>
            [...list, { at: now, uploadBps: up, downloadBps: down }].slice(-RATE_HISTORY),
          );
        }
        prevRef.current = { at: now, up: next.uploadBytes, down: next.downloadBytes };
      }
    } catch (err) {
      setError(err instanceof Error ? err : new Error(String(err)));
    } finally {
      inflightRef.current = false;
      setLoading(false);
    }
  }, [proxyId]);

  useEffect(() => {
    if (proxyId === null) return;
    setLoading(true);
    void poll();

    const tick = () => {
      // 后台标签页不轮询：不可见时累计值差分会被拉长到几分钟，
      // 算出来的速率是「整段平均」而不是瞬时值，看图的人会误判。
      if (document.visibilityState !== "visible") return;
      void poll();
    };
    const timer = window.setInterval(tick, OUTBOUND_STATS_POLL_MS);
    // 切回前台立刻补一次，不让用户盯着一个停住的数字等下一个 5s。
    const onVisible = () => {
      if (document.visibilityState === "visible") void poll();
    };
    document.addEventListener("visibilitychange", onVisible);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", onVisible);
    };
  }, [proxyId, poll]);

  return { stats, rates, loading, error };
}

interface TrafficTrendState {
  data: OutboundProxyTraffic | null;
  loading: boolean;
  error: Error | null;
  reload: () => void;
}

/**
 * 读取某代理的分钟级流量趋势。
 *
 * 不做自动轮询：分钟桶最快也要 60s 才有新点，前端跟着每 5s 重拉只会重复返回同一份数据。
 * 由调用方在切范围时触发，或用户手动刷新。
 */
export function useOutboundProxyTraffic(
  proxyId: number | null,
  range: TrafficRange,
): TrafficTrendState {
  const [data, setData] = useState<OutboundProxyTraffic | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<Error | null>(null);
  const [nonce, setNonce] = useState(0);

  const reload = useCallback(() => setNonce((n) => n + 1), []);

  useEffect(() => {
    if (proxyId === null) {
      setData(null);
      return;
    }
    const minutes = TRAFFIC_RANGES.find((r) => r.value === range)?.minutes ?? 60;
    const to = new Date();
    const from = new Date(to.getTime() - minutes * 60 * 1000);
    let active = true;
    setLoading(true);
    getOutboundProxyTraffic(proxyId, from.toISOString(), to.toISOString())
      .then((res) => {
        if (active) {
          setData(res);
          setError(null);
        }
      })
      .catch((err) => {
        if (active) setError(err instanceof Error ? err : new Error(String(err)));
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => {
      active = false;
    };
  }, [proxyId, range, nonce]);

  return { data, loading, error, reload };
}
