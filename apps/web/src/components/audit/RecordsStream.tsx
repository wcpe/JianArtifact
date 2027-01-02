// 审计日志列表：OpsSection 分区卡（标题行含时间范围）+ 两行筛选工具条
// + Mantine Table（完整时间 / 操作者邮箱 / 动作+方法路径 / 状态码 / 耗时 / 客户端 IP / 详情）。
// 全部筛选走服务端（关键字、动作、操作者邮箱、客户端 IP、请求方法、认证方式、结果、风险状态）。
import { useMediaQuery } from "@mantine/hooks";
import { useEffect, useMemo, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import {
  Badge,
  Box,
  Button,
  Divider,
  Drawer,
  Group,
  MultiSelect,
  Pagination,
  SegmentedControl,
  Select,
  Card,
  Checkbox,
  Collapse,
  Table,
  Text,
  TextInput,
} from "@mantine/core";
import "dayjs/locale/zh-cn";
import {
  exactTime,
  calendarRangeUTC,
  formatUtcToLocalDate,
  lastIncludedDay,
  localZone,
} from "../../lib/timeFormat";
import { DatePickerInput } from "@mantine/dates";
import {
  IconChevronDown,
  IconChevronRight,
  IconChevronUp,
  IconCornerDownRight,
  IconEye,
  IconSearch,
} from "@tabler/icons-react";

import { getAuditEvent } from "../../api/endpoints";
import type { AuditEvent, AuditEventDetail, AuditCategory, AuditResult } from "../../api/types";
import { currentLocaleTag } from "../../i18n/current";
import { OpsDetailGrid, OpsSection } from "../ops/OpsKit";
import {
  actionLabel,
  actorEmail,
  actorText,
  authSourceText,
  CATEGORY_LABEL_KEYS,
  CATEGORY_VALUES,
  formatDuration,
  formatClock,
  formatFullTime,
  formatTableTime,
  requestMethod,
  resultLabelKey,
  ACTION_LABEL_KEYS,
} from "./labels";
import {
  AUDIT_PAGE_SIZE,
  AUDIT_PAGE_SIZES,
  type AuditAttentionFilter,
  type AuditWorkbenchModel,
  type AuditRange,
} from "./useAuditQuery";
import { OperationAggregation } from "./OperationAggregation";
import { buildOperations, operationFileCount, type AuditOperation } from "./operations";
import { parseUploadCoordinates, uploadArtifactTarget } from "./uploadTree";

/** 记录区分区内的视图：事件流（列表）/ 操作聚合（按操作类型分区）。 */
type RecordsView = "events" | "operations";

/** 事件表列数：桌面 7 列，窄屏裁到 4 列（操作者 / 耗时 / 客户端 IP 并入副文本）。 */
const RECORD_COLUMNS = { wide: 7, narrow: 4 } as const;

const RESULT_LABEL_KEYS: Record<string, string> = {
  failure: "auditResult.failure",
  success: "auditResult.success",
  pending: "auditResult.pending",
  running: "auditResult.running",
  unknown: "auditResult.unknown",
};

const RANGE_OPTIONS = [
  { value: "24h", label: "24h" },
  { value: "3d", label: "3d" },
  { value: "7d", label: "7d" },
  { value: "30d", label: "30d" },
];

const METHOD_OPTIONS = ["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"];
const AUTH_SOURCE_OPTIONS = ["jwt", "api_key", "web", "system", "anonymous"];

/** HTTP 状态码 → Badge 语义色。 */
function statusTone(statusCode: unknown): string {
  if (typeof statusCode !== "number") return "gray";
  if (statusCode >= 500) return "red";
  if (statusCode >= 400) return "orange";
  if (statusCode >= 300) return "blue";
  if (statusCode >= 200) return "green";
  return "gray";
}

/** 冻结表头：必须给不透明背景，否则滚动时下方行内容会从表头透出来。 */
const STICKY_HEADER = {
  position: "sticky",
  top: 0,
  zIndex: 2,
  background: "var(--mantine-color-body)",
  boxShadow: "inset 0 -1px 0 var(--mantine-color-default-border)",
} as const;

interface RecordsStreamProps {
  model: AuditWorkbenchModel;
  onInvestigate: (keyword: string) => void;
  onOpenAttention: (attentionId: string) => void;
}

export function RecordsStream({ model, onInvestigate, onOpenAttention }: RecordsStreamProps) {
  const { t } = useTranslation();
  const [expandedEvent, setExpandedEvent] = useState<string | null>(null);
  const [eventDetails, setEventDetails] = useState<Record<string, AuditEventDetail | "loading">>(
    {},
  );
  // 第一击只选择起始日，尚不改变实际审计范围。直到选定结束日才提交一对半开边界。
  const [startDay, setStartDay] = useState<string | null>(null);
  const [ipDraft, setIpDraft] = useState(model.filters.clientIp ?? "");
  // 外部联动（KPI 卡等）改写 filters 时同步回显；否则卡片清掉的 IP 残留在
  // 输入框，下次失焦又把旧值写回筛选。
  useEffect(() => {
    setIpDraft(model.filters.clientIp ?? "");
  }, [model.filters.clientIp]);
  const { records, filters, setFilters, actorFacets, emailFacets } = model;
  // 窄屏：高级筛选收起，默认只留关键字那行。
  const isNarrow = useMediaQuery("(max-width: 48em)") ?? false;
  const [moreOpen, setMoreOpen] = useState(false);
  // 视图切换：事件流（默认，保持既有行为）/ 操作聚合（按操作类型聚合成树）。
  const [view, setView] = useState<RecordsView>("events");
  // 事件流按「操作」折叠：同一时间窗内同一坐标的多文件写入（jar / pom / xml / sha1 …）合成一行。
  // 归并语义完全交给 operations.buildOperations（纯函数，另有单测锁行为），本组件只管渲染：
  // 单事件操作仍走原有 EventRow（逐字不变，保证非制品事件的既有断言零回归），多事件走 OperationRow。
  const operations = useMemo(() => buildOperations(records.items), [records.items]);
  // 折叠行的展开态：值是 op.key。刻意与单事件的详情展开态 expandedEvent 分开放，
  // 两者语义不同（一个展开文件清单、一个展开某条事件的详情），混用会互相顶掉。
  const [expandedOperation, setExpandedOperation] = useState<string | null>(null);

  const toggleOperation = (key: string) => {
    setExpandedOperation((current) => (current === key ? null : key));
  };

  const expandEvent = async (eventId: string) => {
    if (expandedEvent === eventId) {
      setExpandedEvent(null);
      return;
    }
    setExpandedEvent(eventId);
    if (!eventDetails[eventId]) {
      setEventDetails((current) => ({ ...current, [eventId]: "loading" }));
      try {
        const detail = await getAuditEvent(eventId);
        setEventDetails((current) => ({ ...current, [eventId]: detail }));
      } catch {
        setEventDetails((current) => ({ ...current, [eventId]: "loading" }));
      }
    }
  };

  // 窄屏抽屉复用：按展开 id 反查事件对象（expandedEvent 是 id 而非对象）。
  const expandedRecord = expandedEvent
    ? records.items.find((e) => e.eventId === expandedEvent)
    : undefined;

  const actorOptions = actorFacets.map(([name]) => ({ value: name, label: name }));
  const hasFilters =
    filters.category.length > 0 ||
    filters.result.length > 0 ||
    Boolean(filters.actor) ||
    Boolean(filters.attention) ||
    Boolean(filters.method) ||
    Boolean(filters.action) ||
    Boolean(filters.actorEmail) ||
    Boolean(filters.clientIp) ||
    Boolean(filters.authSource);

  // 高级筛选控件：宽屏内联展开，窄屏收进抽屉——窄屏内联展开会把记录表顶出视口
  // （外壳 overflow:hidden，顶出去就再也够不到），抽屉则完全不改变页面布局。
  const advancedFilters = (
    <>
      <Group gap="xs" wrap="wrap" mt="xs">
        <Select
          size="xs"
          w={190}
          searchable
          clearable
          aria-label={t("auditWorkbench.filterActorEmail")}
          placeholder={t("auditWorkbench.filterActorEmail")}
          data={emailFacets.map((email) => ({ value: email, label: email }))}
          value={filters.actorEmail ?? null}
          onChange={(value) => setFilters({ ...filters, actorEmail: value ?? undefined })}
        />
        <Select
          size="xs"
          w={190}
          searchable
          clearable
          aria-label={t("auditWorkbench.filterAction")}
          placeholder={t("auditWorkbench.filterAction")}
          data={Object.keys(ACTION_LABEL_KEYS).map((action) => ({
            value: action,
            label: actionLabel(action, t),
          }))}
          value={filters.action ?? null}
          onChange={(value) => setFilters({ ...filters, action: value ?? undefined })}
        />
        <TextInput
          size="xs"
          w={150}
          aria-label={t("auditWorkbench.filterClientIp")}
          placeholder={t("auditWorkbench.filterClientIp")}
          value={ipDraft}
          onChange={(e) => setIpDraft(e.currentTarget.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter") {
              setFilters({ ...filters, clientIp: ipDraft.trim() || undefined });
            }
          }}
          onBlur={() => {
            if ((filters.clientIp ?? "") !== ipDraft.trim()) {
              setFilters({ ...filters, clientIp: ipDraft.trim() || undefined });
            }
          }}
        />
      </Group>

      <Group gap="xs" wrap="wrap" mt="xs">
        <Select
          size="xs"
          w={130}
          clearable
          allowDeselect
          aria-label={t("auditWorkbench.filterMethod")}
          placeholder={t("auditWorkbench.filterMethod")}
          data={METHOD_OPTIONS.map((method) => ({ value: method, label: method }))}
          value={filters.method ?? null}
          onChange={(value) => setFilters({ ...filters, method: value ?? undefined })}
        />
        <Select
          size="xs"
          w={140}
          clearable
          aria-label={t("auditWorkbench.filterAuthSource")}
          placeholder={t("auditWorkbench.filterAuthSource")}
          data={AUTH_SOURCE_OPTIONS.map((source) => ({
            value: source,
            label: authSourceText(source, t),
          }))}
          value={filters.authSource ?? null}
          onChange={(value) => setFilters({ ...filters, authSource: value ?? undefined })}
        />
        <MultiSelect
          size="xs"
          w={128}
          aria-label={t("auditWorkbench.filterCategory")}
          placeholder={t("auditWorkbench.filterCategory")}
          data={CATEGORY_VALUES.map((value) => ({
            value,
            label: t(CATEGORY_LABEL_KEYS[value] ?? value),
          }))}
          value={filters.category}
          clearable
          onChange={(values) => setFilters({ ...filters, category: values as AuditCategory[] })}
        />
        <MultiSelect
          size="xs"
          w={112}
          aria-label={t("auditWorkbench.filterResult")}
          placeholder={t("auditWorkbench.filterResult")}
          data={(["success", "failure", "pending", "unknown"] as AuditResult[]).map((value) => ({
            value,
            label: t(resultLabelKey(value)),
          }))}
          value={filters.result}
          clearable
          onChange={(values) => setFilters({ ...filters, result: values as AuditResult[] })}
        />
        <MultiSelect
          size="xs"
          w={128}
          aria-label={t("auditWorkbench.filterActor")}
          placeholder={t("auditWorkbench.filterActor")}
          data={actorOptions}
          value={filters.actor ? [filters.actor] : []}
          clearable
          searchable
          onChange={(values) => setFilters({ ...filters, actor: values[values.length - 1] })}
        />
        <SegmentedControl
          size="xs"
          aria-label={t("auditWorkbench.filterAttention")}
          value={filters.attention ?? "all"}
          onChange={(value) =>
            setFilters({
              ...filters,
              attention: value === "all" ? undefined : (value as AuditAttentionFilter),
            })
          }
          data={[
            { value: "all", label: t("auditWorkbench.filterAttentionAll") },
            { value: "pending", label: t("auditWorkbench.filterAttentionPending") },
            { value: "acknowledged", label: t("auditWorkbench.filterAttentionAcknowledged") },
          ]}
        />
        <Button
          size="xs"
          variant="subtle"
          color="gray"
          disabled={!hasFilters && !model.searchMode}
          onClick={() => {
            model.setSearch("");
            model.setDraft("");
            setIpDraft("");
            setFilters({ category: [], result: [] });
          }}
        >
          {t("auditWorkbench.searchClear")}
        </Button>
      </Group>
    </>
  );

  return (
    <OpsSection
      bodyPadding={0}
      style={{ flex: 1, minHeight: 0, display: "flex", flexDirection: "column" }}
      bodyStyle={{ flex: 1, minHeight: 0, display: "flex", flexDirection: "column" }}
    >
      {/* 筛选工具条：第一行关键字 + 动作/邮箱/IP，第二行方法与认证方式等 */}
      <Box
        px="md"
        py="xs"
        style={{
          borderBottom: "1px solid var(--mantine-color-default-border)",
          flexShrink: 0,
        }}
      >
        <Group gap="xs" wrap="wrap">
          <TextInput
            flex={1}
            miw={220}
            size="xs"
            leftSection={<IconSearch size={14} />}
            placeholder={t("auditWorkbench.searchPlaceholder")}
            value={model.draft}
            onChange={(e) => model.setDraft(e.currentTarget.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") model.setSearch(model.draft);
            }}
            aria-label={t("auditWorkbench.searchPlaceholder")}
          />
          <Button size="xs" style={{ flexShrink: 0 }} onClick={() => model.setSearch(model.draft)}>
            {t("auditWorkbench.searchAction")}
          </Button>
          {/* 视图切换：事件流（列表）/ 操作聚合（按操作类型分区）。同一结果集、同一筛选口径，
              只切换呈现方式；默认事件流，保持既有行为。 */}
          <SegmentedControl
            size="xs"
            style={{ flexShrink: 0 }}
            aria-label={t("auditWorkbench.operationsViewLabel")}
            value={view}
            onChange={(value) => setView(value as RecordsView)}
            data={[
              { value: "events", label: t("auditWorkbench.eventView") },
              { value: "operations", label: t("auditWorkbench.operationsView") },
            ]}
          />
          {/* 窄屏：高级筛选默认收起。8 个筛选控件全展开会把 390×844 的整个视口占满，
              记录表被挤到折叠线下（实测表格完全不可见）；桌面端保持常显。 */}
          {isNarrow ? (
            <Button
              size="xs"
              variant="light"
              style={{ flexShrink: 0 }}
              aria-expanded={moreOpen}
              leftSection={moreOpen ? <IconChevronUp size={14} /> : <IconChevronDown size={14} />}
              onClick={() => setMoreOpen((open) => !open)}
            >
              {moreOpen
                ? t("auditWorkbench.filtersLess", { defaultValue: "收起筛选" })
                : t("auditWorkbench.filtersMore", { defaultValue: "更多筛选" })}
            </Button>
          ) : null}
          {/* 时间范围切换：自分区卡标题行移入筛选条（与计数一起构成统一的筛选区域）。 */}
          <SegmentedControl
            size="xs"
            aria-label={t("auditWorkbench.rangeLabel")}
            data={RANGE_OPTIONS}
            value={model.range}
            onChange={(value) => {
              setStartDay(null);
              model.setRange(value as AuditRange);
            }}
          />
          {/* 自定义时间段：组件库日期区间选择器（type=range），任一区间选定即切换 custom。
              locale 跟随全局语言：日期面板的月份/星期标题随界面语言切换。 */}
          <DatePickerInput
            type="range"
            size="xs"
            clearable
            w={236}
            locale={currentLocaleTag().toLowerCase()}
            title={t("risk.calendarHint", { zone: localZone() })}
            aria-label={t("auditWorkbench.rangeCustom")}
            placeholder={t("auditWorkbench.rangeCustom")}
            allowSingleDateInRange
            value={
              startDay
                ? [startDay, null]
                : model.range === "custom"
                  ? [
                      model.customRange.from ? formatUtcToLocalDate(model.customRange.from) : null,
                      model.customRange.to ? lastIncludedDay(model.customRange.to) : null,
                    ]
                  : [null, null]
            }
            onChange={(value) => {
              const [from, to] = value;
              setStartDay(from && !to ? from : null);
              if (!from && !to) model.setRange("24h");
              if (from && to) {
                const bounds = calendarRangeUTC(from, to);
                if (bounds) model.setCustomRange(bounds.from, bounds.to);
              }
            }}
            style={{ flexShrink: 0 }}
          />
          {/* 默认折叠 replication 同步记录（30 天可达百万级）；勾选后纳入统一事件流。 */}
          <Checkbox
            size="xs"
            checked={model.includeReplication}
            onChange={(e) => model.setIncludeReplication(e.currentTarget.checked)}
            label={t("auditWorkbench.includeReplication", { defaultValue: "含同步记录" })}
            style={{ flexShrink: 0 }}
          />
          {isNarrow ? null : advancedFilters}
          {/* 记录计数并入筛选工具条（原分区卡 meta 位置）；窄屏换行时独占行尾。 */}
          <Text size="xs" c="dimmed" ml="auto" style={{ flexShrink: 0 }}>
            {model.pagination.hasExactTotal
              ? t("auditWorkbench.totalCount", { total: model.pagination.totalCount })
              : t("auditWorkbench.loadedCount", { count: model.records.items.length })}
          </Text>
        </Group>
      </Box>

      {isNarrow ? (
        <Drawer
          opened={moreOpen}
          onClose={() => setMoreOpen(false)}
          position="bottom"
          size="lg"
          title={t("auditWorkbench.moreFiltersTitle", { defaultValue: "筛选条件" })}
        >
          {advancedFilters}
          <Button mt="md" fullWidth onClick={() => setMoreOpen(false)}>
            {t("common.confirm", { defaultValue: "完成" })}
          </Button>
        </Drawer>
      ) : null}

      <Box
        data-testid="audit-records-scroll"
        className="ja-hide-scrollbar"
        style={{
          flex: 1,
          minHeight: 0,
          overflowY: "auto",
          // 左右留白且不出现横向滚动（用户诉求）：横向溢出直接隐藏，
          // 列宽由 Table 的 fixed 布局与 Th 宽度约束。
          overflowX: "hidden",
          paddingInline: "var(--mantine-spacing-md)",
        }}
      >
        {model.searchMode ? (
          <Text size="xs" c="dimmed" px="md" pt="xs">
            {t("auditWorkbench.searchModeHint", { query: model.search })}
          </Text>
        ) : null}

        {view === "operations" ? (
          // 操作聚合：仅聚合当前结果集，不额外发请求；点击文件叶子回到事件流并按其
          // 制品路径（repo/path）作为关键字调查该事件。
          <OperationAggregation
            events={records.items}
            loading={records.loading}
            onJumpToEvent={(keyword) => {
              setView("events");
              onInvestigate(keyword);
            }}
          />
        ) : records.loading && records.items.length === 0 ? (
          <Text size="sm" c="dimmed" py="lg" px="md">
            {t("auditWorkbench.loading")}
          </Text>
        ) : records.items.length === 0 ? (
          <Text size="sm" c="dimmed" py="lg" px="md">
            {model.searchMode
              ? t("auditWorkbench.investigateNoMatch", { query: model.search })
              : t("auditWorkbench.emptyRecords")}
          </Text>
        ) : (
          <>
            {/* 口径说明：服务端仍按「事件」分页，顶部计数与分页器都是事件数。折叠后行数≠事件数，
                这里显式给出「N 次操作 / M 个事件」，避免用户把分页数当成操作数。 */}
            <Text size="xs" c="dimmed" px="md" pt="xs" data-testid="audit-operation-summary">
              {t("auditWorkbench.operationSummary", {
                ops: operations.length,
                events: records.items.length,
              })}
            </Text>
            <Table layout="fixed" highlightOnHover verticalSpacing={8} horizontalSpacing="md">
              <Table.Thead>
                <Table.Tr>
                  <Table.Th w={isNarrow ? 78 : 150} style={STICKY_HEADER}>
                    {t("auditWorkbench.colTime")}
                  </Table.Th>
                  {isNarrow ? null : (
                    <Table.Th w={168} style={STICKY_HEADER}>
                      {t("auditWorkbench.colActor")}
                    </Table.Th>
                  )}
                  <Table.Th style={STICKY_HEADER}>{t("auditWorkbench.colTarget")}</Table.Th>
                  {/* 结果列要容纳 Badge（401 / 500 / —），60px 在 fixed 布局下会把徽章压扁。 */}
                  <Table.Th w={isNarrow ? 64 : 84} style={STICKY_HEADER}>
                    {t("auditWorkbench.colStatus")}
                  </Table.Th>
                  {isNarrow ? null : (
                    <Table.Th w={76} style={STICKY_HEADER}>
                      {t("auditWorkbench.colDuration")}
                    </Table.Th>
                  )}
                  {isNarrow ? null : (
                    <Table.Th w={124} style={STICKY_HEADER}>
                      {t("auditWorkbench.colClientIp")}
                    </Table.Th>
                  )}
                  <Table.Th w={96} style={STICKY_HEADER}>
                    {t("auditWorkbench.colOperation")}
                  </Table.Th>
                </Table.Tr>
              </Table.Thead>
              <Table.Tbody>
                {operations.map((operation) => {
                  // 单事件操作：走与改动前完全相同的 EventRow（同一组件、同样的列与无障碍名、
                  // 同一套详情展开），「事件逐条平铺」的既有行为与断言因此逐字保持不变。
                  if (operation.events.length === 1) {
                    const event = operation.events[0]!;
                    return (
                      <EventRow
                        key={operation.key}
                        event={event}
                        expanded={expandedEvent === event.eventId}
                        detail={eventDetails[event.eventId]}
                        onToggle={() => void expandEvent(event.eventId)}
                        onInvestigate={onInvestigate}
                        onOpenAttention={onOpenAttention}
                      />
                    );
                  }
                  // 多事件操作：折叠成一行，点击展开成员文件。
                  return (
                    <OperationRow
                      key={operation.key}
                      operation={operation}
                      expanded={expandedOperation === operation.key}
                      onToggle={() => toggleOperation(operation.key)}
                      expandedEvent={expandedEvent}
                      eventDetails={eventDetails}
                      onToggleEvent={(eventId) => void expandEvent(eventId)}
                      onInvestigate={onInvestigate}
                      onOpenAttention={onOpenAttention}
                    />
                  );
                })}
              </Table.Tbody>
            </Table>
          </>
        )}
      </Box>

      {/* 分页栏：固定在列表底部，不随记录滚动 */}
      <Group
        justify="space-between"
        align="center"
        px="md"
        py="xs"
        wrap="nowrap"
        style={{
          borderTop: "1px solid var(--mantine-color-default-border)",
          flexShrink: 0,
        }}
      >
        <Select
          size="xs"
          w={104}
          aria-label={t("auditWorkbench.pageSizeLabel")}
          data={AUDIT_PAGE_SIZES.map((value) => ({
            value,
            label: `${value} / ${t("auditWorkbench.pageUnit")}`,
          }))}
          value={String(model.pagination.pageSize)}
          onChange={(value) => model.pagination.setPageSize(Number(value ?? AUDIT_PAGE_SIZE))}
          allowDeselect={false}
        />
        <Pagination
          size="sm"
          total={model.pagination.totalPages}
          value={model.pagination.page}
          onChange={(next) => model.pagination.goToPage(next)}
          withEdges
        />
      </Group>

      {/* 窄屏详情抽屉：覆盖内联详情行的窄屏布局缺陷（表头 4 列与详情 7 列错位、sticky 表头遮挡、锁死视口滚不到底）。
          桌面走内联详情行（见 EventRow），此处仅在窄屏挂载，jsdom 桌面测试不受影响。 */}
      {isNarrow ? (
        <Drawer
          opened={Boolean(expandedEvent)}
          onClose={() => {
            // 复用 expandEvent 的「同 id 再点一次收起」语义：关闭抽屉即收起当前展开项，不新增状态。
            if (expandedEvent) void expandEvent(expandedEvent);
          }}
          position="bottom"
          size="lg"
          title={t("auditWorkbench.detailDrawerTitle", { defaultValue: "事件详情" })}
        >
          {expandedRecord ? (
            <EventDetail
              detail={eventDetails[expandedRecord.eventId]}
              event={expandedRecord}
              onInvestigate={onInvestigate}
              onOpenAttention={onOpenAttention}
            />
          ) : null}
        </Drawer>
      ) : null}
    </OpsSection>
  );
}

/**
 * 风险批次标记：该事件属于服务端签发的风险关注批次时，列表中直接可见并可一键进入。
 * 此前只有展开详情后才有「查看批次」，列表层看不出哪些事件被归入风险批次。
 *
 * 按钮本身在可点击的表格行内部：onKeyDown 必须 stopPropagation，
 * 否则行的键盘处理器会 preventDefault + 触发行切换，按钮的 Enter/空格激活被吃掉。
 */
function RiskBadge({
  attentionId,
  onOpenAttention,
}: {
  attentionId: string;
  onOpenAttention: (attentionId: string) => void;
}) {
  const { t } = useTranslation();
  return (
    <Badge
      size="xs"
      variant="filled"
      color="orange"
      component="button"
      style={{ flexShrink: 0, cursor: "pointer" }}
      onClick={(clickEvent) => {
        clickEvent.stopPropagation();
        onOpenAttention(attentionId);
      }}
      onKeyDown={(keyEvent) => keyEvent.stopPropagation()}
      title={t("auditWorkbench.riskOpen")}
    >
      {t("auditWorkbench.riskBadge")}
    </Badge>
  );
}

function EventRow({
  event,
  expanded,
  detail,
  onToggle,
  onInvestigate,
  onOpenAttention,
}: {
  event: AuditEvent;
  expanded: boolean;
  detail: AuditEventDetail | "loading" | undefined;
  onToggle: () => void;
  onInvestigate: (keyword: string) => void;
  onOpenAttention: (attentionId: string) => void;
}) {
  const { t } = useTranslation();
  // 窄屏裁列：只留 时间（时刻）+ 动作 + 结果 + 操作，操作者/耗时/IP 并入动作副文本。
  const isNarrow = useMediaQuery("(max-width: 48em)") ?? false;
  const isHigh = event.severity === "high" || event.severity === "critical";
  const http = event.http as { method?: string; path?: string; statusCode?: number } | undefined;
  const targetText = asTextLabel(event);
  // 主列是「改了什么」，因此目标 label 必须优先于路由模板：
  // 此前顺序是 artifact → http.path → target.label，导致「更新设置」这类事件的主行
  // 显示 `PUT /api/v1/settings` 而不是真正的目标「匿名访问设置」——读者得自己从
  // 路由反推改了什么。路由模板只在没有语义化目标时兜底。
  const label = eventTarget(event)?.label;
  const rowTarget =
    artifactLabel(event) ??
    (label && label.length > 0 ? label : null) ??
    (http?.path ? `${requestMethod(http.method)} ${http.path}` : targetText);
  const email = actorEmail(event.actor);
  const actorName = actorText(event.actor, t);
  const attentionId = event.attention?.attentionId;
  return (
    <>
      <Table.Tr
        onClick={onToggle}
        onKeyDown={(keyEvent) => {
          if (keyEvent.key === "Enter" || keyEvent.key === " ") {
            keyEvent.preventDefault();
            onToggle();
          }
        }}
        role="button"
        tabIndex={0}
        aria-expanded={expanded}
        aria-label={t("auditWorkbench.rowLabel", { action: actionLabel(event.action, t) })}
        title={isHigh ? t("auditWorkbench.severityHigh") : undefined}
        style={{ cursor: "pointer" }}
      >
        <Table.Td c="dimmed" style={{ fontVariantNumeric: "tabular-nums" }}>
          {/* 窄屏只留时刻：日期在分区标题的时间范围内已表达，全量时间戳会把主列挤没。 */}
          <Text size="xs" title={exactTime(event.occurredAt)}>
            {isNarrow ? formatClock(event.occurredAt) : formatTableTime(event.occurredAt)}
          </Text>
        </Table.Td>
        {isNarrow ? null : (
          <Table.Td>
            <Text size="xs" truncate title={email}>
              {email}
            </Text>
            <Text size="xs" c="dimmed" truncate>
              {actorName}
            </Text>
          </Table.Td>
        )}
        <Table.Td>
          <Group gap={6} wrap="nowrap">
            {/* 目标（改了什么）是审计排查的第一信息，独占主行；动作作为前置小标签。
                此前主行给的是动作名，目标被压成灰色副文本，排查时得先读动作再去找目标。 */}
            <Text size="sm" truncate title={rowTarget} style={{ minWidth: 0, fontWeight: 600 }}>
              {rowTarget}
            </Text>
            {isHigh ? (
              <Badge size="xs" variant="light" color="red" style={{ flexShrink: 0 }}>
                {t("auditWorkbench.severityHigh")}
              </Badge>
            ) : null}
            {attentionId ? (
              <RiskBadge attentionId={attentionId} onOpenAttention={onOpenAttention} />
            ) : null}
          </Group>
          {/* 谁 + 做了什么 + 什么时候：审计排查的核心三要素，直接铺在列表行上，
              不必逐条展开详情。summary 是服务端脱敏后的一句话结论。 */}
          <Text size="xs" c="dimmed" truncate title={event.summary}>
            {actorText(event.actor, t)} · {actionLabel(event.action, t)} ·{" "}
            {isNarrow ? formatClock(event.occurredAt) : formatTableTime(event.occurredAt)}
          </Text>
          {event.summary ? (
            <Text size="xs" truncate title={event.summary} style={{ lineHeight: 1.5 }}>
              {event.summary}
            </Text>
          ) : null}
        </Table.Td>
        <Table.Td>
          <Badge size="sm" variant="light" color={statusTone(http?.statusCode)}>
            {http?.statusCode ?? t("auditWorkbench.statusUnknown")}
          </Badge>
        </Table.Td>
        {isNarrow ? null : (
          <Table.Td c="dimmed" style={{ fontVariantNumeric: "tabular-nums" }}>
            <Text size="xs">{formatDuration(event.durationMs)}</Text>
          </Table.Td>
        )}
        {isNarrow ? null : (
          <Table.Td c="dimmed">
            <Text size="xs" style={{ fontVariantNumeric: "tabular-nums" }}>
              {event.clientIp ?? "—"}
            </Text>
          </Table.Td>
        )}
        <Table.Td>
          <Button
            size={isNarrow ? "xs" : "compact-xs"}
            variant="subtle"
            leftSection={<IconEye size={14} />}
            onClick={(clickEvent) => {
              clickEvent.stopPropagation();
              onToggle();
            }}
          >
            {t("auditWorkbench.detailAction")}
          </Button>
        </Table.Td>
      </Table.Tr>
      {/* 窄屏详情改用抽屉（见 RecordsStream 主体），内联详情行仅在桌面渲染，避免 4 列表头与 7 列详情错位 + sticky 表头遮挡 + 锁死视口滚不到底。 */}
      {expanded && !isNarrow ? (
        <Table.Tr>
          <Table.Td colSpan={7} p={0}>
            <EventDetail
              detail={detail}
              event={event}
              onInvestigate={onInvestigate}
              onOpenAttention={onOpenAttention}
            />
          </Table.Td>
        </Table.Tr>
      ) : null}
    </>
  );
}

/**
 * 多文件操作行：把同一时间窗内同一坐标的多个文件事件折叠成一行（用户诉求 #3）。
 *
 * 交互划分（刻意与单事件行的详情展开错开，避免两套展开语义打架）：
 * - 行点击（含末列按钮）= 展开 / 收起**成员文件清单**，状态是 `expandedOperation`（值 op.key）；
 * - 成员子行点击 = 进入该事件的**既有详情**，状态仍是 `expandedEvent`，与单事件行共用一套
 *   （窄屏同样落到既有详情抽屉）；
 * - 折叠行本身不提供「操作级详情」：详情永远属于某一条事件，聚合体没有对应的契约实体，
 *   再造一个「操作详情」面板只会把同一份信息讲两遍。
 *
 * 列口径与 EventRow 完全一致（时间 / 操作者 / 动作 / 状态 / 耗时 / 客户端 IP / 操作），
 * 主导信息一律取该操作的最新事件（buildOperations 已把事件按时间倒序）。
 */
function OperationRow({
  operation,
  expanded,
  onToggle,
  expandedEvent,
  eventDetails,
  onToggleEvent,
  onInvestigate,
  onOpenAttention,
}: {
  operation: AuditOperation;
  expanded: boolean;
  onToggle: () => void;
  expandedEvent: string | null;
  eventDetails: Record<string, AuditEventDetail | "loading">;
  onToggleEvent: (eventId: string) => void;
  onInvestigate: (keyword: string) => void;
  onOpenAttention: (attentionId: string) => void;
}) {
  const { t } = useTranslation();
  const isNarrow = useMediaQuery("(max-width: 48em)") ?? false;
  // 主导事件：该操作里最新的一条（行上展示的时间 / 状态 / 耗时 / IP 都取它）。
  const head = operation.events[0]!;
  const isHigh = head.severity === "high" || head.severity === "critical";
  const http = head.http as { method?: string; path?: string; statusCode?: number } | undefined;
  const email = actorEmail(head.actor);
  const actorName = actorText(head.actor, t);
  // 副文本口径与单事件行相同：制品路径优先，其次语义化目标 label，最后才回退「方法 + 路由模板」。
  const headLabel = eventTarget(head)?.label;
  const rowTarget =
    artifactLabel(head) ??
    (headLabel && headLabel.length > 0 ? headLabel : null) ??
    (http?.path ? `${requestMethod(http.method)} ${http.path}` : asTextLabel(head));
  const fileCount = operationFileCount(operation);
  // 徽章只报「另有几个文件」：行上已经展示了最新那个文件，+N 是折叠掉的其余 N 个。
  const collapsedCount = Math.max(fileCount - 1, 0);
  // 折叠行同样给风险批次入口：成员事件可能分属不同批次（同目录多条删除失败
  // 可被分到不同批次），按去重后的全部批次各给一个徽章，不遗漏其余批次。
  const attentionIds = [
    ...new Set(
      operation.events
        .map((event) => event.attention?.attentionId)
        .filter((id): id is string => Boolean(id)),
    ),
  ];

  return (
    <>
      <Table.Tr
        onClick={onToggle}
        onKeyDown={(keyEvent) => {
          if (keyEvent.key === "Enter" || keyEvent.key === " ") {
            keyEvent.preventDefault();
            onToggle();
          }
        }}
        role="button"
        tabIndex={0}
        aria-expanded={expanded}
        aria-label={t("auditWorkbench.operationRowLabel", {
          action: actionLabel(operation.action, t),
          count: fileCount,
        })}
        title={isHigh ? t("auditWorkbench.severityHigh") : undefined}
        style={{ cursor: "pointer" }}
      >
        <Table.Td c="dimmed" style={{ fontVariantNumeric: "tabular-nums" }}>
          <Text size="xs" title={exactTime(head.occurredAt)}>
            {isNarrow ? formatClock(head.occurredAt) : formatTableTime(head.occurredAt)}
          </Text>
        </Table.Td>
        {isNarrow ? null : (
          <Table.Td>
            <Text size="xs" truncate title={email}>
              {email}
            </Text>
            <Text size="xs" c="dimmed" truncate>
              {actorName}
            </Text>
          </Table.Td>
        )}
        <Table.Td>
          <Group gap={6} wrap="nowrap">
            <Text size="sm" truncate style={{ minWidth: 0 }}>
              {actionLabel(operation.action, t)}
            </Text>
            <Badge size="xs" variant="light" style={{ flexShrink: 0 }}>
              {t("auditWorkbench.operationFoldBadge", { count: collapsedCount })}
            </Badge>
            {isHigh ? (
              <Badge size="xs" variant="light" color="red" style={{ flexShrink: 0 }}>
                {t("auditWorkbench.severityHigh")}
              </Badge>
            ) : null}
          </Group>
          <Text size="xs" c="dimmed" truncate title={rowTarget}>
            {rowTarget}
          </Text>
          {/* 批次徽章独立成行并可换行：同目录不同批次可能并存多枚，
              塞在 nowrap 主行里会被裁掉、窄屏下直接点不到。 */}
          {attentionIds.length > 0 ? (
            <Group gap={4} wrap="wrap" mt={2}>
              {attentionIds.map((id) => (
                <RiskBadge key={id} attentionId={id} onOpenAttention={onOpenAttention} />
              ))}
            </Group>
          ) : null}
          {isNarrow ? (
            <Text size="xs" c="dimmed" truncate title={`${email} · ${actorName}`}>
              {email} · {formatDuration(head.durationMs)} · {head.clientIp ?? "—"}
            </Text>
          ) : null}
        </Table.Td>
        <Table.Td>
          <Badge size="sm" variant="light" color={statusTone(http?.statusCode)}>
            {http?.statusCode ?? t("auditWorkbench.statusUnknown")}
          </Badge>
        </Table.Td>
        {isNarrow ? null : (
          <Table.Td c="dimmed" style={{ fontVariantNumeric: "tabular-nums" }}>
            <Text size="xs">{formatDuration(head.durationMs)}</Text>
          </Table.Td>
        )}
        {isNarrow ? null : (
          <Table.Td c="dimmed">
            <Text size="xs" style={{ fontVariantNumeric: "tabular-nums" }}>
              {head.clientIp ?? "—"}
            </Text>
          </Table.Td>
        )}
        <Table.Td>
          <Button
            size={isNarrow ? "xs" : "compact-xs"}
            variant="subtle"
            leftSection={expanded ? <IconChevronUp size={14} /> : <IconChevronDown size={14} />}
            onClick={(clickEvent) => {
              clickEvent.stopPropagation();
              onToggle();
            }}
          >
            {t("auditWorkbench.operationToggleFiles")}
          </Button>
        </Table.Td>
      </Table.Tr>
      {expanded
        ? operation.events.map((member) => (
            <OperationMemberRow
              key={member.eventId}
              event={member}
              expanded={expandedEvent === member.eventId}
              detail={eventDetails[member.eventId]}
              onToggle={() => onToggleEvent(member.eventId)}
              onInvestigate={onInvestigate}
              onOpenAttention={onOpenAttention}
            />
          ))
        : null}
    </>
  );
}

/**
 * 折叠行展开后的成员文件子行：一行一文件，展示 时间 + 文件名 + 目录。
 *
 * 用跨满整行的单个单元格（而非对齐主表 7 列）：子行没有状态 / 耗时 / IP 这些列，
 * 硬对齐只会留下一排空列；点击子行进入该事件的既有详情（桌面内联、窄屏抽屉）。
 */
function OperationMemberRow({
  event,
  expanded,
  detail,
  onToggle,
  onInvestigate,
  onOpenAttention,
}: {
  event: AuditEvent;
  expanded: boolean;
  detail: AuditEventDetail | "loading" | undefined;
  onToggle: () => void;
  onInvestigate: (keyword: string) => void;
  onOpenAttention: (attentionId: string) => void;
}) {
  const { t } = useTranslation();
  const isNarrow = useMediaQuery("(max-width: 48em)") ?? false;
  // 文件名与目录复用上传树的同一个反解函数：折叠行与聚合视图里的路径口径必须一致。
  const target = uploadArtifactTarget(event);
  const coords = target ? parseUploadCoordinates(target.path) : null;
  const filename = coords?.filename ?? asTextLabel(event);
  const directory = coords?.directory ?? "";

  return (
    <>
      <Table.Tr
        onClick={onToggle}
        onKeyDown={(keyEvent) => {
          if (keyEvent.key === "Enter" || keyEvent.key === " ") {
            keyEvent.preventDefault();
            onToggle();
          }
        }}
        role="button"
        tabIndex={0}
        aria-expanded={expanded}
        aria-label={t("auditWorkbench.rowLabel", { action: actionLabel(event.action, t) })}
        style={{ cursor: "pointer" }}
      >
        <Table.Td colSpan={isNarrow ? RECORD_COLUMNS.narrow : RECORD_COLUMNS.wide} py={4}>
          <Group gap="xs" wrap="nowrap" pl="lg">
            <IconCornerDownRight size={14} style={{ flexShrink: 0, opacity: 0.5 }} />
            <Text
              size="xs"
              c="dimmed"
              style={{ fontVariantNumeric: "tabular-nums", flexShrink: 0 }}
            >
              {isNarrow ? formatClock(event.occurredAt) : formatTableTime(event.occurredAt)}
            </Text>
            <Text size="xs" truncate style={{ fontFamily: "monospace", minWidth: 0 }}>
              {filename}
            </Text>
            {directory ? (
              <Text size="xs" c="dimmed" truncate title={directory} style={{ minWidth: 0 }}>
                {directory}
              </Text>
            ) : null}
          </Group>
        </Table.Td>
      </Table.Tr>
      {/* 桌面内联详情 / 窄屏走 RecordsStream 主体的详情抽屉，与单事件行同一套机制。 */}
      {expanded && !isNarrow ? (
        <Table.Tr>
          <Table.Td colSpan={RECORD_COLUMNS.wide} p={0}>
            <EventDetail
              detail={detail}
              event={event}
              onInvestigate={onInvestigate}
              onOpenAttention={onOpenAttention}
            />
          </Table.Td>
        </Table.Tr>
      ) : null}
    </>
  );
}

/** 事件目标的安全读取（kind 用于区分制品与非制品，label 为脱敏后的展示文本）。 */
function eventTarget(
  event: AuditEvent,
): { kind?: string; label?: string; repository?: string } | undefined {
  return event.target as { kind?: string; label?: string; repository?: string } | undefined;
}

/**
 * 制品路径：制品事件（kind=artifact）的 target.label 是 `repo/path`（后端 EntityKey），
 * 比 http.path 更能说明「传/动了哪个文件」。非制品事件返回 null，交给原有回退，
 * 避免改变仓库/用户/令牌/设置等管理端事件的展示语义。
 *
 * 背景：协议路由的 http.path 存的是路由模板（如 `/repository/:repo/*artifactPath`），
 * 不含具体文件，直接渲染等于把真正的制品路径遮住。
 */
function artifactLabel(event: AuditEvent): string | null {
  const target = eventTarget(event);
  if (target?.kind !== "artifact") return null;
  const label = target.label ?? target.repository;
  return label && label.length > 0 ? label : null;
}

/**
 * 目标文本（兜底）：制品事件优先展示制品路径；其余按「目标 → 路由模板」取。
 */
function asTextLabel(event: AuditEvent): string {
  const artifact = artifactLabel(event);
  if (artifact) return artifact;
  // 与详情展示同一口径：目标名优先于接口路径——「调查该目标」搜的应该是
  // 读者看到的那个目标，而不是共享该路由模板的接口。
  const target = eventTarget(event);
  if (target?.label) return target.label;
  if (target?.repository) return target.repository;
  const http = event.http as { path?: string } | undefined;
  if (http?.path) return http.path;
  return "—";
}

/**
 * 解析白名单请求头的紧凑 JSON 文本（如 {"Accept":"application/json"}）为键值对列表。
 * 解析失败或不是普通对象时返回 null，由调用方回退展示原始文本——宁可原样显示，
 * 也不静默丢内容。
 */
function parseHeaderEntries(raw: string): Array<[string, string]> | null {
  try {
    const parsed: unknown = JSON.parse(raw);
    if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) return null;
    return Object.entries(parsed as Record<string, unknown>).map(([name, value]) => [
      name,
      typeof value === "string" ? value : String(value),
    ]);
  } catch {
    return null;
  }
}

/** 详情分组小标题：分隔线 + 加粗标签，理清「性能 / 上下文 / 请求」三层信息层次。 */
function DetailGroupLabel({ children }: { children: ReactNode }) {
  return (
    <Box mt="sm" mb={6}>
      <Divider mb={6} />
      <Text size="xs" fw={600}>
        {children}
      </Text>
    </Box>
  );
}

function EventDetail({
  detail,
  event,
  onInvestigate,
  onOpenAttention,
}: {
  detail: AuditEventDetail | "loading" | undefined;
  event: AuditEvent;
  onInvestigate: (keyword: string) => void;
  onOpenAttention: (attentionId: string) => void;
}) {
  const { t } = useTranslation();
  // 排障上下文（请求 ID / UA / 令牌 / 请求头 / 请求体）默认折叠，按需展开。
  const [contextOpen, setContextOpen] = useState(false);
  const detailData = detail && detail !== "loading" ? detail : null;
  const attentionId = event.attention?.attentionId;
  const http = event.http as
    | {
        method?: string;
        path?: string;
        statusCode?: number;
        requestId?: string;
        userAgent?: string;
        tokenPreview?: string;
        bodyPreview?: string;
        httpHeaders?: string;
      }
    | undefined;
  const actor = event.actor as { displayName?: string; authSource?: string } | undefined;
  const email = actorEmail(event.actor);
  // 详情头部路径与列表同一口径：制品事件展示制品路径（repo/path），其余回退路由模板。
  const artifactPath = artifactLabel(event);
  const details = (detailData?.details ?? {}) as {
    resultSummary?: string;
    errorClass?: string;
    affectedCount?: number;
  };
  // 请求头紧凑 JSON：解析失败为 null，区块内回退原始文本（见请求头卡片的兜底分支）。
  const headerEntries = http?.httpHeaders ? parseHeaderEntries(http.httpHeaders) : null;
  // 服务端耗时缺省或为 0（未进入契约路由）时不渲染该项，避免假 0 干扰与总耗时的对照。
  const serverDurationItems: Array<{ label: string; value: ReactNode }> = event.durationServerMs
    ? [
        {
          label: t("auditWorkbench.detailServerDuration"),
          value: formatDuration(event.durationServerMs),
        },
      ]
    : [];
  // 请求组标题：请求头 / 请求体任一存在才渲染，避免空分组。
  const hasRequestBody = Boolean(http?.httpHeaders || http?.bodyPreview);
  // 排障上下文：任一技术字段存在才给出展开入口，避免无内容的空按钮。
  const hasContext = Boolean(
    http?.requestId || http?.tokenPreview || http?.userAgent || hasRequestBody,
  );

  return (
    <Box p="sm" m="sm" style={{ background: "var(--mantine-color-gray-0)", borderRadius: 8 }}>
      {/* 目标行：状态 + 动作 + 目标 + 请求方法与接口。请求方法与接口是排障必读项，
          此前被我折进「技术细节」里，等于把主信息藏起来了，这里恢复常显。 */}
      <Group gap="xs" wrap="wrap" mb={6}>
        <Badge size="sm" variant="light" color={statusTone(http?.statusCode)}>
          {http?.statusCode ?? "—"} {t(RESULT_LABEL_KEYS[event.result] ?? event.result)}
        </Badge>
        <Text size="sm" fw={700} style={{ overflowWrap: "anywhere" }}>
          {actionLabel(event.action, t)}
        </Text>
        <Text size="sm" style={{ overflowWrap: "anywhere" }}>
          {artifactPath ?? eventTarget(event)?.label ?? http?.path ?? "—"}
        </Text>
        <Badge size="xs" variant="default">
          {requestMethod(http?.method)}
        </Badge>
        {/* 接口路径：制品事件的目标已经是具体文件路径，此时路由模板（/repository/:repo/*）
            只是协议噪声，不再重复展示；非制品事件则用它补齐「打的哪个接口」。 */}
        {http?.path && !artifactPath ? (
          <Text size="xs" c="dimmed" style={{ fontFamily: "monospace", overflowWrap: "anywhere" }}>
            {http.path}
          </Text>
        ) : null}
      </Group>

      {/* 结果概述：服务端给出的「一句话结论 + 错误类别」。
          这一段是全详情里唯一依赖 getAuditEvent 的部分（列表事件已含其余全部字段），
          因此只有它随详情请求异步补齐，其余内容立即渲染——展开不再整块等一个网络往返。 */}
      <Box mb="xs">
        {detailData ? (
          <Text size="sm" style={{ lineHeight: 1.7 }}>
            {details.resultSummary ?? event.summary ?? "—"}
            {details.errorClass ? (
              <Text span size="xs" c="dimmed" ml={6}>
                （{details.errorClass}）
              </Text>
            ) : null}
          </Text>
        ) : (
          // 详情未就绪时先展示列表已有的 summary，避免整行空白等待。
          <Text size="sm" c={event.summary ? undefined : "dimmed"} style={{ lineHeight: 1.7 }}>
            {event.summary ?? t("auditWorkbench.detailLoading")}
          </Text>
        )}
      </Box>

      {/* 性能组：时间与总耗时、服务端耗时并列，便于对照链路开销 */}
      <DetailGroupLabel>{t("auditWorkbench.detailGroupPerformance")}</DetailGroupLabel>
      <OpsDetailGrid
        items={[
          { label: t("auditWorkbench.detailTime"), value: formatFullTime(event.occurredAt) },
          { label: t("auditWorkbench.colDuration"), value: formatDuration(event.durationMs) },
          ...serverDurationItems,
        ]}
      />

      {/* 上下文组：请求标识与操作者身份 */}
      <DetailGroupLabel>{t("auditWorkbench.detailGroupContext")}</DetailGroupLabel>
      <OpsDetailGrid
        items={[
          {
            label: t("auditWorkbench.detailActor"),
            value: `${email} / ${actorText(event.actor, t)}`,
          },
          {
            label: t("auditWorkbench.filterAuthSource"),
            value: authSourceText(actor?.authSource, t),
          },
          { label: t("auditWorkbench.colClientIp"), value: event.clientIp ?? "—" },
        ]}
      />

      {/*
 排障上下文（请求 ID / UA / 令牌 / 请求头 / 请求体）默认折叠：
          这些字段只在真正排查单条请求时才需要，全量铺开会让一次普通设置变更
          也撑出十几行，反而盖住「谁做了什么」这一层信息。 */}
      {hasContext ? (
        <>
          <Button
            mt="xs"
            size="compact-xs"
            variant="subtle"
            onClick={() => setContextOpen((value) => !value)}
            aria-expanded={contextOpen}
            leftSection={
              contextOpen ? <IconChevronDown size={14} /> : <IconChevronRight size={14} />
            }
          >
            {contextOpen
              ? t("auditWorkbench.drawerHideContext")
              : t("auditWorkbench.drawerShowContext")}
          </Button>
          <Collapse expanded={contextOpen}>
            <Box mt="xs">
              <DetailGroupLabel>{t("auditWorkbench.detailGroupContext")}</DetailGroupLabel>
              <OpsDetailGrid
                items={[
                  {
                    label: t("auditWorkbench.detailRequestId"),
                    value: (
                      <span style={{ fontFamily: "monospace" }}>{http?.requestId ?? "—"}</span>
                    ),
                  },
                  { label: t("auditWorkbench.detailToken"), value: http?.tokenPreview ?? "—" },
                  { label: t("auditWorkbench.detailUserAgent"), value: http?.userAgent ?? "—" },
                ]}
              />

              {/* 请求组：请求头与请求体（均等宽展示，两者都缺省时整组不渲染） */}
              {hasRequestBody ? (
                <DetailGroupLabel>{t("auditWorkbench.detailGroupRequest")}</DetailGroupLabel>
              ) : null}

              {/* 请求头（白名单已过滤）：键名等宽原样展示（User-Agent 等不翻译），值 pre-wrap 换行可看全 */}
              {http?.httpHeaders ? (
                <Box mb="xs">
                  <Text size="xs" c="dimmed" mb={4}>
                    {t("auditWorkbench.detailHeaders")}
                  </Text>
                  <Card withBorder radius="sm" padding="xs">
                    {headerEntries ? (
                      headerEntries.map(([name, value]) => (
                        <Text
                          key={name}
                          size="xs"
                          style={{
                            fontFamily: "monospace",
                            whiteSpace: "pre-wrap",
                            overflowWrap: "anywhere",
                          }}
                        >
                          <span style={{ fontWeight: 600 }}>{name}</span>: {value}
                        </Text>
                      ))
                    ) : (
                      // JSON 解析失败兜底：原样展示原始文本（含中文说明注释），不静默丢内容。
                      <Text
                        size="xs"
                        style={{
                          fontFamily: "monospace",
                          whiteSpace: "pre-wrap",
                          overflowWrap: "anywhere",
                        }}
                      >
                        {http.httpHeaders}
                      </Text>
                    )}
                  </Card>
                </Box>
              ) : null}

              {/* 请求体（已脱敏） */}
              {http?.bodyPreview ? (
                <Box mb="xs">
                  <Text size="xs" c="dimmed" mb={4}>
                    {t("auditWorkbench.detailRequestBody")}
                  </Text>
                  <Card withBorder radius="sm" padding="xs">
                    <Text
                      size="xs"
                      style={{
                        fontFamily: "monospace",
                        whiteSpace: "pre-wrap",
                        overflowWrap: "anywhere",
                      }}
                    >
                      {http.bodyPreview}
                    </Text>
                  </Card>
                </Box>
              ) : null}
            </Box>
          </Collapse>
        </>
      ) : null}

      <Group gap="xs" mt="sm">
        {attentionId ? (
          <Button
            size="compact-xs"
            variant="light"
            onClick={() => onOpenAttention(attentionId)}
            leftSection={<IconEye size={14} />}
          >
            {t("auditWorkbench.riskOpen")}
          </Button>
        ) : null}
        <Button
          size="compact-xs"
          variant="subtle"
          onClick={() => onInvestigate(asTextLabel(event))}
          leftSection={<IconSearch size={14} />}
        >
          {t("auditWorkbench.detailInvestigate")}
        </Button>
      </Group>
    </Box>
  );
}
