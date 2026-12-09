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
  // 代际号：proxyId 每变化一次自增 1，用来判定「异步结果回来时还是不是同一个代理」。
  //
  // 为什么必须有：请求是异步的，切代理不会取消已发出的 fetch。旧代理的响应晚到时会
  //  setStats 把新代理的数字盖成旧代理的，更糟的是把旧代理的累计值写进 prevRef 当新
  // 代理的差分基线——于是新代理第一帧速率是一段无意义的巨大值或负数。用递增代际号
  // 而不是「比较 id」还能覆盖「切走再切回同一个 id」的情形（id 相同但中间换过一轮，
  // 中途那次响应同样必须丢弃）。
  const genRef = useRef(0);

  // 换代理（或归零）时：作废旧代际、清空差分基线、重置在途标志与全部派生状态。
  useEffect(() => {
    // 代际自增就是这个 effect 的语义本身——它宣告「现在开始属于新的一代」。
    genRef.current += 1;
    // 在途标志必须在这里同步重置：旧请求的 finally 已被代际判定丢弃，不会再清它，
    // 而新一代的首轮请求会被一个永远为 true 的标志挡在门外，面板空白最长一个
    // 轮询周期（5s）。
    inflightRef.current = false;
    prevRef.current = null;
    setStats(null);
    setRates([]);
    setError(null);
    // proxyId 变 null（非 mihomo 行 / 面板收起）时也要把 loading 关掉：
    // 否则「上一次是代理 A、正在加载」的状态会被带进 null 态，钩子的消费者
    // 会一直显示加载中。
    setLoading(false);
  }, [proxyId]);

  const poll = useCallback(async () => {
    if (proxyId === null || inflightRef.current) return;
    // 记下发起时的代际，await 之后据此判断结果是否还属于当前代理。
    const gen = genRef.current;
    inflightRef.current = true;
    try {
      const next = await getOutboundProxyStats(proxyId);
      // 代际已变 → 这是旧代理的迟到响应：不写 stats、不写 prevRef、不产出速率点。
      if (gen !== genRef.current) return;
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
      // 错误同样按代际过滤：旧代理的失败不该让新代理的面板变红。
      if (gen !== genRef.current) return;
      setError(err instanceof Error ? err : new Error(String(err)));
    } finally {
      // 只有仍属当前代际才能收尾：旧请求的 finally 可能晚于新一代首轮请求，
      // 无条件清标志会把新一代正在飞的请求误标成「空闲」，下一轮于是并发发起两条。
      if (gen === genRef.current) {
        inflightRef.current = false;
        setLoading(false);
      }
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
      if (document.visibilityState !== "visible") return;
      // 先丢掉差分基线：后台期间 timer 空转不取数，基线停在隐藏前那一刻。
      // 直接继续差分的话 dtSec 等于整段隐藏时长，算出来的是「隐藏期间的平均」，
      // 图上会出现一根凭空出现的假高峰/假低谷。
      //
      // 清空后本轮的 prev 为 null → 只补一次累计值、重建基线，不 push 速率点；
      // 真正的瞬时速率从下一个 5s 样本开始。
      prevRef.current = null;
      void poll();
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
      // error 也要一起清：否则「上一次代理读取失败」的红字会留在 null 态上。
      setError(null);
      setLoading(false);
      return;
    }
    const minutes = TRAFFIC_RANGES.find((r) => r.value === range)?.minutes ?? 60;
    const to = new Date();
    const from = new Date(to.getTime() - minutes * 60 * 1000);
    let active = true;
    // 先清空旧数据再发请求：切 range 时若保留上一窗口的 points，加载期间会先画出
    // 一条**别的时段**的曲线（切到 24h 却先闪一下 1h 的形状），随后又被新数据替换，
    // 读者会把两次渲染当成同一份数据在变化。清空后配合调用方的 loading 态，
    // 视觉上就是「重新取数」而不是「数据变了」。
    setData(null);
    setError(null);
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
