import {
  Alert,
  Badge,
  Button,
  Card,
  Code,
  Group,
  SegmentedControl,
  Stack,
  Text,
  Tooltip,
} from "@mantine/core";
import { IconCheck, IconPencil, IconX } from "@tabler/icons-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import type { OutboundProxyList } from "../../api/types";
import { formatBytes } from "../../lib/format";
import { TrendChart } from "../observability/TrendChart";
import type { PreviewTrendPoint } from "../../mocks/observabilityPreview";
import {
  TRAFFIC_RANGES,
  useOutboundProxyStats,
  useOutboundProxyTraffic,
  type TrafficRange,
} from "../../hooks/useOutboundProxyStats";

// 字节数转可读单位。用 1024 进制（与系统其它地方的容量口径一致）。
// 不用通用库：这里只需要四个单位，引入一个依赖不划算。
export function formatBps(n: number): string {
  if (!Number.isFinite(n) || n <= 0) return "0 B/s";
  return `${formatBytes(Math.round(n))}/s`;
}

/**
 * UNAVAILABLE 是「读不到有效数值」的统一占位符。
 *
 * 为什么必须是 — 而不是 0：0 B/s / ↑ 0 B 会被读成「这个实例确实没在传数据」，
 * 而这里真实的情形是「没有运行中的实例」「该代理类型不提供统计」或「还没取到数」。
 * 前者会让运维放过一个坏掉的代理，后者会让运维去做无谓的排障，方向完全不同。
 */
const UNAVAILABLE = "—";

// binShortName 只取路径末段用于紧凑展示；完整路径通过 Tooltip 给出。
// 路径通常很长（形如 <数据目录>/data/bin/mihomo），直接铺满一行会挤掉其它信息。
function binShortName(path: string | undefined): string {
  if (!path) return "";
  const parts = path.split(/[/\\]/).filter(Boolean);
  // noUncheckedIndexedAccess 下 parts[last] 仍是 string | undefined，
  // 虽然前面已判空，显式兜底可避免类型逃逸成 undefined 渲染。
  return parts.length > 0 ? (parts[parts.length - 1] ?? path) : path;
}

interface MihomoRuntimeCardProps {
  capabilities: OutboundProxyList;
  /** 是否显示「编辑路径」入口（只有管理员能看到本卡片）。 */
  editable?: boolean;
  onEditBin?: () => void;
  /**
   * 用于实时流量观测的 mihomo 类型代理 ID；不存在时为 null（不渲染流量面板）。
   *
   * 为什么取第一个 mihomo 代理而不是「全部」：一个代理对应一个受管 mihomo 实例，
   * 各实例的累计值互相独立，混在一起求和会把「两条曲线的差」显示成一个数字。
   */
  mihomoProxyId?: number | null;
}

export function MihomoRuntimeCard({
  capabilities,
  editable,
  onEditBin,
  mihomoProxyId,
}: MihomoRuntimeCardProps) {
  const { t } = useTranslation();
  const ok = capabilities.mihomoAvailable;
  const binary = capabilities.mihomoBinary || "";
  const version = capabilities.mihomoVersion || "";

  return (
    <Card withBorder padding="sm" radius="md" data-testid="mihomo-runtime-card">
      <Stack gap={10}>
        <Group gap="xs" wrap="wrap" justify="space-between">
          <Group gap="xs">
            <Badge
              size="sm"
              variant="light"
              color={ok ? "teal" : "yellow"}
              leftSection={ok ? <IconCheck size={12} /> : <IconX size={12} />}
            >
              {ok ? t("outboundProxies.mihomoReady") : t("outboundProxies.mihomoUnavailable")}
            </Badge>
            {binary ? (
              <Tooltip label={binary} withArrow>
                <Code style={{ fontSize: 11 }} data-testid="mihomo-binary">
                  {binShortName(binary)}
                </Code>
              </Tooltip>
            ) : null}
          </Group>
          {editable ? (
            <Tooltip label={t("outboundProxies.mihomoEditHint")} withArrow>
              <Badge
                size="sm"
                variant="subtle"
                color="gray"
                leftSection={<IconPencil size={12} />}
                style={{ cursor: "pointer" }}
                component="button"
                type="button"
                onClick={onEditBin}
                data-testid="mihomo-edit-bin"
              >
                {t("outboundProxies.mihomoEdit")}
              </Badge>
            </Tooltip>
          ) : null}
        </Group>

        {editable === false ? (
          <Text size="xs" c="dimmed" data-testid="mihomo-edit-locked">
            {t("outboundProxies.mihomoEditLocked")}
          </Text>
        ) : null}

        {version ? (
          <Text
            size="xs"
            c="dimmed"
            style={{ wordBreak: "break-all" }}
            data-testid="mihomo-version"
          >
            {version}
          </Text>
        ) : null}

        {!ok ? (
          <Text size="xs" c="dimmed">
            {t("outboundProxies.mihomoInstallHint")}
          </Text>
        ) : null}

        {/* 实时流量与趋势：只有存在 mihomo 类型代理时才呈现，否则这块是纯噪声。
            `!= null` 同时挡掉 undefined（可选 prop 未传）与 null（没有 mihomo 代理）。 */}
        {mihomoProxyId != null ? <MihomoTrafficPanel proxyId={mihomoProxyId} /> : null}
      </Stack>
    </Card>
  );
}

interface MihomoTrafficPanelProps {
  proxyId: number;
}

/**
 * MihomoTrafficPanel 展示受管 mihomo 的实时速率与分钟级历史趋势。
 *
 * 为什么速率要自己差分：mihomo 管理 API 只给**累计**字节，没有速率字段。
 * 直接显示累计值会让人以为「一直在传这么多」，而实际上它只是开机以来的总和。
 */
function MihomoTrafficPanel({ proxyId }: MihomoTrafficPanelProps) {
  const { t } = useTranslation();
  const [range, setRange] = useState<TrafficRange>("1h");
  const { stats, rates, error } = useOutboundProxyStats(proxyId);
  const trend = useOutboundProxyTraffic(proxyId, range);

  // 取最近一个速率点作为「当前速率」。序列为空表示还没有完成两次采样（差分需要
  // 相邻两个点），此时不是 0，而是「还没测出来」。
  const latest = rates.length > 0 ? rates[rates.length - 1] : undefined;

  // 趋势点：横轴取桶的时分，纵轴按上下行分两条线。
  const uploadPoints = trafficPoints(trend.data?.points, "uploadBytes");
  const downloadPoints = trafficPoints(trend.data?.points, "downloadBytes");

  // —— 实时区的三态 ——
  //
  // 本项目的带宽口径：**不可用时绝不显示 0**。0 会被读成「确实没流量」，
  // 而真相可能是「读不到」或「没有运行中的实例」，两者对排障的含义完全相反。
  // 因此这里把三种情形显式分开，互不混淆：
  //   available=false：服务端明确说没有可用实例（没有实例 / 类型不支持 / 读取失败）；
  //   waiting        ：还在取数（首次响应未回，或可用但速率还没差分出来）；
  //   liveFailed     ：请求直接失败（网络 / 权限）。
  const liveFailed = error !== null;
  // 速率要靠相邻两次采样差分，首轮只建基线，所以「可用但没有速率点」同样是加载中，
  // 不能算「没流量」。
  const waiting = stats === null ? !liveFailed : stats.available && latest === undefined;
  // 不可用原因优先用服务端给的 reason（它能区分「类型不支持」「没有实例」
  // 「实例异常」三种完全不同的故障），兜底才用本地文案。
  const unavailableHint = stats?.reason || t("outboundProxies.trafficNoInstance");

  // 无有效数值时统一用同一个占位：加载中 → 加载文案；不可用 → — 并用 tooltip 说明原因。
  // 复用同一个元素而不是三处各写一遍，避免三处文案再次漂移。
  const placeholder = waiting ? (
    <Text size="sm" c="dimmed" ff="monospace">
      {t("common.loading")}
    </Text>
  ) : (
    <Tooltip label={unavailableHint} withArrow>
      <Text size="sm" c="dimmed" ff="monospace">
        {UNAVAILABLE}
      </Text>
    </Tooltip>
  );

  // 直接算出「要显示的字符串」，null 表示无有效值。
  // 这样收窄只发生在这里一次，JSX 里只判 null，不会因为多层布尔别名而丢失类型收窄。
  const uploadRateText =
    stats !== null && stats.available && latest !== undefined ? formatBps(latest.uploadBps) : null;
  const downloadRateText =
    stats !== null && stats.available && latest !== undefined
      ? formatBps(latest.downloadBps)
      : null;
  const totalText =
    stats !== null && stats.available
      ? `↑ ${formatBytes(stats.uploadBytes)} / ↓ ${formatBytes(stats.downloadBytes)}`
      : null;

  return (
    <Stack gap="xs" data-testid="mihomo-traffic-panel">
      {/* 实时速率与累计：读写失败的影响范围只到这一块。
          早先这里在 error 时直接 return 一整块红条，把仍然有效的趋势图与
          1h/6h/24h 切换一并吞掉，而且文案复用的是「读取代理列表失败」——
          列表其实完全正常，提示指向了错误的排查方向。 */}
      {liveFailed ? (
        <Alert color="red" variant="light" data-testid="mihomo-traffic-live-error">
          {t("outboundProxies.trafficLiveFailed")}
        </Alert>
      ) : (
        <Group gap="lg" wrap="wrap">
          <Stack gap={0}>
            <Text size="10px" c="dimmed">
              {t("outboundProxies.trafficUpload")}
            </Text>
            {uploadRateText !== null ? (
              <Text size="sm" fw={600} c="orange" ff="monospace">
                {uploadRateText}
              </Text>
            ) : (
              placeholder
            )}
          </Stack>
          <Stack gap={0}>
            <Text size="10px" c="dimmed">
              {t("outboundProxies.trafficDownload")}
            </Text>
            {downloadRateText !== null ? (
              <Text size="sm" fw={600} c="blue" ff="monospace">
                {downloadRateText}
              </Text>
            ) : (
              placeholder
            )}
          </Stack>
          <Stack gap={0}>
            <Text size="10px" c="dimmed">
              {t("outboundProxies.trafficTotal")}
            </Text>
            {totalText !== null ? (
              <Text size="sm" ff="monospace">
                {totalText}
              </Text>
            ) : (
              placeholder
            )}
          </Stack>
        </Group>
      )}
      <Text size="10px" c="dimmed">
        {t("outboundProxies.trafficScopeHint")}
      </Text>

      <Group justify="space-between" wrap="wrap" gap="xs">
        <Text size="xs" fw={500}>
          {t("outboundProxies.trafficTrend")}
        </Text>
        <SegmentedControl
          size="xs"
          value={range}
          onChange={(v) => setRange(v as TrafficRange)}
          data={TRAFFIC_RANGES.map((r) => ({
            value: r.value,
            label: t(
              r.value === "1h"
                ? "outboundProxies.trafficRange1h"
                : r.value === "6h"
                  ? "outboundProxies.trafficRange6h"
                  : "outboundProxies.trafficRange24h",
            ),
          }))}
        />
      </Group>

      {/* 趋势四态：失败 → 自己的错误提示 + 重试；加载中 → 加载态；
          空 → 「没有采样数据」；否则画图。
          关键点：**只有请求成功且确实为空**才允许显示「没有采样数据」。
          早先失败后 points 为空会直接落到「没有采样数据」，把一次 500 说成
          「这个时间段真的没流量」，用户会去查代理是不是没跑。 */}
      {trend.error ? (
        <Group gap="xs" align="center" data-testid="mihomo-traffic-trend-error">
          <Text size="xs" c="red">
            {t("outboundProxies.trafficTrendFailed")}
          </Text>
          <Button size="compact-xs" variant="subtle" color="gray" onClick={trend.reload}>
            {t("common.retry")}
          </Button>
        </Group>
      ) : trend.loading || !trend.data ? (
        <Text size="xs" c="dimmed" data-testid="mihomo-traffic-loading">
          {t("common.loading")}
        </Text>
      ) : uploadPoints.length === 0 ? (
        <Text size="xs" c="dimmed" data-testid="mihomo-traffic-empty">
          {t("outboundProxies.trafficEmpty")}
        </Text>
      ) : (
        <TrendChart
          title={t("outboundProxies.trafficTrend")}
          summary={t("outboundProxies.trafficTrendSummary")}
          primary={uploadPoints}
          secondary={downloadPoints}
          primaryLabel={t("outboundProxies.trafficUpload")}
          secondaryLabel={t("outboundProxies.trafficDownload")}
          unit="bytes"
        />
      )}
    </Stack>
  );
}

/**
 * trafficPoints 把分钟桶转成 TrendChart 需要的 {label, value} 序列。
 *
 * 标签用「时:分」而不是完整时间戳：横轴一行放不下日期，而查询窗最长 24h，
 * 时分足够定位；跨天歧义由标题里的时间窗覆盖。
 */
function trafficPoints(
  points: Array<{ bucket: string; uploadBytes: number; downloadBytes: number }> | undefined,
  field: "uploadBytes" | "downloadBytes",
): PreviewTrendPoint[] {
  if (!points || points.length === 0) return [];
  const labelOf = (d: Date, fallback: string) =>
    Number.isNaN(d.getTime())
      ? fallback
      : `${String(d.getHours()).padStart(2, "0")}:${String(d.getMinutes()).padStart(2, "0")}`;
  // 按分钟补齐空缺：桶只在有采样时落库，直接 map 会把「中间空闲的一小时」压缩成
  // 相邻两点，等距横轴上突发看起来紧挨着，掩盖真实的空闲时长（审查回归）。
  // 空缺分钟记 0——分钟桶是流量增量语义，无采样即无流量，0 是事实不是编造。
  const byMinute = new Map<number, number>();
  for (const p of points) {
    const t = new Date(p.bucket).getTime();
    if (!Number.isNaN(t)) byMinute.set(Math.floor(t / 60000), p[field]);
  }
  const minutes = [...byMinute.keys()].sort((a, b) => a - b);
  const first = minutes[0];
  const last = minutes[minutes.length - 1];
  if (first === undefined || last === undefined) return [];
  const out: PreviewTrendPoint[] = [];
  for (let m = first; m <= last; m++) {
    const d = new Date(m * 60000);
    out.push({ label: labelOf(d, ""), value: byMinute.get(m) ?? 0 });
  }
  return out;
}

interface ProxyRowTrafficProps {
  /** 表格行对应的代理；只有 kind=mihomo 才去拉实时量。 */
  proxy: { id: number; kind: string };
}

/**
 * ProxyRowTraffic 是表格行内的实时流量单元。
 *
 * 为什么按行各自轮询而不是外层统一拉一次：每个 mihomo 代理对应一个独立实例，
 * 累计值互不相干；外层聚合要么只能展示一个，要么得先把所有实例都拉一遍。
 * 单行组件让「有没有数据」自然跟随该行的类型，非 mihomo 行直接不发请求。
 */
export function ProxyRowTraffic({ proxy }: ProxyRowTrafficProps) {
  const { t } = useTranslation();
  // 非 mihomo 传 null：hook 内部对 null 完全不发请求。
  const { stats, rates } = useOutboundProxyStats(proxy.kind === "mihomo" ? proxy.id : null);

  if (proxy.kind !== "mihomo") {
    return (
      <Tooltip label={t("outboundProxies.trafficUnsupported")} withArrow>
        <Text size="xs" c="dimmed">
          —
        </Text>
      </Tooltip>
    );
  }
  if (!stats || !stats.available) {
    return (
      <Tooltip label={stats?.reason || t("outboundProxies.trafficNoInstance")} withArrow>
        <Text size="xs" c="dimmed">
          —
        </Text>
      </Tooltip>
    );
  }
  const latest = rates.length > 0 ? rates[rates.length - 1] : undefined;
  return (
    <Group gap="xs" wrap="nowrap">
      <Text size="10px" c="orange" ff="monospace">
        ↑ {formatBps(latest?.uploadBps ?? 0)}
      </Text>
      <Text size="10px" c="blue" ff="monospace">
        ↓ {formatBps(latest?.downloadBps ?? 0)}
      </Text>
    </Group>
  );
}
