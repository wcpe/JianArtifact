import {
  Alert,
  Badge,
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
                onClick={onEditBin}
                data-testid="mihomo-edit-bin"
              >
                {t("outboundProxies.mihomoEdit")}
              </Badge>
            </Tooltip>
          ) : null}
        </Group>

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

  // 取最近一个速率点作为「当前速率」。序列为空（首次轮询前）显示 0。
  const latest = rates.length > 0 ? rates[rates.length - 1] : undefined;
  const upBps = latest?.uploadBps ?? 0;
  const downBps = latest?.downloadBps ?? 0;

  // 趋势点：横轴取桶的时分，纵轴按上下行分两条线。
  const uploadPoints = trafficPoints(trend.data?.points, "uploadBytes");
  const downloadPoints = trafficPoints(trend.data?.points, "downloadBytes");

  if (error) {
    return (
      <Alert color="red" variant="light" data-testid="mihomo-traffic-error">
        {t("outboundProxies.loadFailed")}
      </Alert>
    );
  }

  return (
    <Stack gap="xs" data-testid="mihomo-traffic-panel">
      <Group gap="lg" wrap="wrap">
        <Stack gap={0}>
          <Text size="10px" c="dimmed">
            {t("outboundProxies.trafficUpload")}
          </Text>
          <Text size="sm" fw={600} c="orange" ff="monospace">
            {formatBps(upBps)}
          </Text>
        </Stack>
        <Stack gap={0}>
          <Text size="10px" c="dimmed">
            {t("outboundProxies.trafficDownload")}
          </Text>
          <Text size="sm" fw={600} c="blue" ff="monospace">
            {formatBps(downBps)}
          </Text>
        </Stack>
        <Stack gap={0}>
          <Text size="10px" c="dimmed">
            {t("outboundProxies.trafficTotal")}
          </Text>
          <Text size="sm" ff="monospace">
            ↑ {formatBytes(stats?.uploadBytes ?? 0)} / ↓ {formatBytes(stats?.downloadBytes ?? 0)}
          </Text>
        </Stack>
      </Group>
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

      {uploadPoints.length === 0 && !trend.loading ? (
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
  if (!points) return [];
  return points.map((p) => {
    const d = new Date(p.bucket);
    const label = Number.isNaN(d.getTime())
      ? p.bucket
      : `${String(d.getHours()).padStart(2, "0")}:${String(d.getMinutes()).padStart(2, "0")}`;
    return { label, value: p[field] };
  });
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
