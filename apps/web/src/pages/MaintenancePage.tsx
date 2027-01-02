// 维护与清理页——仅管理员。
//
// 布局遵循备份页（MigrationsPage / BackupsTab）的固定视口范式，**不做向下平铺**：
//   - 页面 = `PageShell` + 一条 `Tabs`，Tab 切换走查询参数 `?tab=`（直链与刷新保持位置）；
//   - 每个 Tab 内是「关键事实（固定高度）+ 一个 `OpsSection` 表格（flex:1 独占剩余高度）」；
//   - 折叠/展开类交互（预览清单、确认、详情）一律**弹模态框**，不把页面越撑越长。
//
// 表格统一带 `miw={720}`：不给最小宽度时，窄屏下列会被压到一字一行（原路径被拆成竖排），
// 这不属于横向溢出所以不会被溢出检查发现，但可读性已经崩了。给最小宽度后，窄屏改为在
// 表格容器内横向滚动，宽屏仍撑满容器。新增列不再抬高这个下限：列多了就让内容自然变宽、
// 容器横向滚动，把 min-width 一路调大反而会让宽屏也白留一片。
//
// 列表加载失败**不清空数据**（清理任务与回收站两个 Tab 的共同约定）：清空过一次任务列表，
// 轮询驱动的那条链就断了——`hasRunning` 变 false → 定时器停 → 进行中的任务从界面消失，
// 一次网络抖动看起来像"任务丢了"。失败只置一条提示，下次成功自动恢复。
//
// 破坏性动作的防护分层是本页的核心设计：
//   - `cleanup`（移入回收站）与 `purge`（彻底删除）走**三层防护**：
//     预览清单（可逐项勾选）→ 二次确认 → 输入确认词「清理」；
//   - `restore`（恢复）只做**一次点击**：它是反向操作，误删后想取回还要过三道关
//     只会助长误操作；
//   - 「立即执行」触发既有作业是**物理删除、不进回收站**，界面上必须标注不可恢复。
import { repositoryChanged } from "../hooks/useRepositoryRefresh";
import {
  Alert,
  Badge,
  Box,
  Button,
  Card,
  Checkbox,
  Code,
  Group,
  Modal,
  Pagination,
  Progress,
  ScrollArea,
  Stack,
  Table,
  Tabs,
  Text,
} from "@mantine/core";
import { notifications } from "@mantine/notifications";
import {
  IconAlertTriangle,
  IconChartPie,
  IconDatabase,
  IconFolderOff,
  IconHistory,
  IconRefresh,
  IconShieldLock,
  IconTrash,
  IconUpload,
} from "@tabler/icons-react";
import { useCallback, useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useSearchParams } from "react-router-dom";

import { PageShell } from "../app/PageShell";
import { AsyncBoundary } from "../components/AsyncBoundary";
import { OpsKpiBand, OpsSection } from "../components/ops/OpsKit";
import type { OpsKpiItem } from "../components/ops/OpsKit";
import { formatDuration } from "../components/audit/labels";
import { DestructiveConfirmModal } from "../components/maintenance/DestructiveConfirmModal";
import { MavenVersionCleanupPanel } from "../components/maintenance/MavenVersionCleanupPanel";
import { MavenPackageBatchPanel } from "../components/maintenance/MavenPackageBatchPanel";
import { ReclaimablePanel } from "../components/maintenance/ReclaimablePanel";
import { RecentCleanupPanel } from "../components/maintenance/RecentCleanupPanel";
import { UnifiedTrashPanel } from "../components/maintenance/UnifiedTrashPanel";
import {
  executeCleanup,
  getStorageHealth,
  listCleanTasks,
  listMaintenanceJobs,
  listRepositories,
  previewCleanup,
  runMaintenanceJob,
} from "../api/endpoints";
import type {
  CleanTask,
  CleanupKind,
  CleanupPreview,
  MaintenanceJob,
  StorageHealth,
} from "../api/endpoints";
import { useAsync } from "../hooks/useAsync";
import { parseUtc } from "../lib/timeFormat";
import { density } from "../theme/density";

const CLEANUP_KINDS: { kind: CleanupKind; labelKey: string }[] = [
  { kind: "empty_dirs", labelKey: "maintenance.kindEmptyDirs" },
  { kind: "stale_uploads", labelKey: "maintenance.kindStaleUploads" },
  { kind: "pre_restore", labelKey: "maintenance.kindPreRestore" },
  { kind: "quarantine", labelKey: "maintenance.kindQuarantine" },
];

function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes <= 0) return "0 B";
  if (bytes < 1024) return `${bytes} B`;
  const units = ["KB", "MB", "GB", "TB"];
  let value = bytes / 1024;
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit++;
  }
  return `${value.toFixed(1)} ${units[unit]}`;
}

function formatStamp(stamp: string | null | undefined): string {
  if (!stamp) return "—";
  const parsed = new Date(stamp.includes("T") ? stamp : `${stamp.replace(" ", "T")}Z`);
  if (Number.isNaN(parsed.getTime())) return stamp;
  return parsed.toLocaleString();
}

/**
 * 任务耗时：`StartedAt → FinishedAt`。
 *
 * 两端任一为空（排队中 / 仍在跑）就是算不出来，如实显示「—」，不用当前时间硬减——
 * 那会把"还在跑"渲染成一个不断变大的假耗时。时间解析复用 `lib/timeFormat` 的
 * `parseUtc`（后端既有 naive UTC 与 RFC3339 两种形状都由它统一），毫秒转文案复用
 * 审计工作台既有的 `formatDuration`，避免同一产品里出现第三套耗时写法。
 */
function formatElapsed(startedAt: string | null, finishedAt: string | null): string {
  const start = parseUtc(startedAt);
  const finish = parseUtc(finishedAt);
  if (!start || !finish) return "—";
  const ms = finish.getTime() - start.getTime();
  if (!Number.isFinite(ms) || ms < 0) return "—";
  return formatDuration(ms);
}

/** 关键事实条：一行固定高度指标，不参与滚动。 */
function FactsStrip({
  health,
  refreshKey,
  onCleanup,
  onRefresh,
  onViewAllTasks,
}: {
  health: StorageHealth | null;
  /** 外部刷新信号，透传给最近活动区块。 */
  refreshKey: number;
  onCleanup: (k: CleanupKind) => void;
  onRefresh: () => void;
  /** 跳转到「清理任务」Tab（最近活动区块的「查看全部」）。 */
  onViewAllTasks: () => void;
}) {
  const { t } = useTranslation();
  // 六项指标各自配一个图标：形状比文字更容易扫读，且窄屏换行后仍能快速定位。
  //
  // `id` 必须逐项显式给出：卡片没有语义角色，测试只能靠 testid 定位；早先按
  // 「有无清理动作」推导 id（`kpi-${kind ?? "total"}`），六个指标里三个都落在
  // 同一个 `kpi-total` 上，按 id 定位拿到的永远是第一张卡。
  const items: (OpsKpiItem & { id: string })[] = [
    {
      id: "orphan-blobs",
      label: t("maintenance.orphanBlobs"),
      value: `${health?.orphanBlobs ?? 0}`,
      icon: <IconDatabase size={20} />,
      tone: "red",
      danger: (health?.orphanBlobs ?? 0) > 0,
      hint: t("maintenance.orphanBlobsHint"),
    },
    {
      id: "quarantined",
      label: t("maintenance.quarantined"),
      value: `${health?.quarantinedBlobs ?? 0}`,
      icon: <IconShieldLock size={20} />,
      tone: "orange",
      hint: t("maintenance.quarantinedHint"),
    },
    {
      id: "empty-dirs",
      label: t("maintenance.emptyDirs"),
      value: `${health?.emptyDirs ?? 0}`,
      icon: <IconFolderOff size={20} />,
      tone: "blue",
      hint: t("maintenance.emptyDirsHint"),
    },
    {
      id: "pre-restore",
      label: t("maintenance.preRestore"),
      value: `${health?.preRestoreDirs ?? 0}`,
      icon: <IconHistory size={20} />,
      tone: "grape",
      hint: t("maintenance.preRestoreHint"),
    },
    {
      id: "stale-uploads",
      label: t("maintenance.staleUploads"),
      value: formatBytes(health?.backupUploadsBytes ?? 0),
      icon: <IconUpload size={20} />,
      tone: "cyan",
      hint: t("maintenance.staleUploadsHint"),
    },
    {
      id: "total",
      label: t("maintenance.total"),
      value: formatBytes(health?.totalBytes ?? 0),
      icon: <IconChartPie size={20} />,
      tone: "teal",
      hint: t("maintenance.totalHint"),
    },
  ];
  return (
    <Stack gap="md" style={{ minHeight: 0 }}>
      <OpsKpiBand
        label={t("maintenance.healthTitle")}
        cols={{ base: 2, sm: 3, lg: 6 }}
        items={items.map((item) => ({ ...item, testId: `kpi-${item.id}` }))}
      />

      {/* 占比面板紧跟指标带：它读的正是上面那六个数，两者要能连起来看。
          放在说明卡之前——结论先于操作说明。 */}
      {health ? <ReclaimablePanel health={health} /> : null}

      {/* 清理动作放在「体检说明」这一块的表头，而不是散在指标卡旁边：
          它们是"基于体检结论的操作"，归到说明区读起来才是一件事。
          这块不再用 flex:1 撑满——里面只有一句说明，撑满会留出大片空白。 */}
      <Card withBorder radius="md" padding={density.cardPadding}>
        <Group justify="space-between" align="center" wrap="wrap" gap="sm">
          <Stack gap={2} style={{ minWidth: 0 }}>
            <Text fw={600} size="sm">
              {t("maintenance.healthDetailTitle")}
            </Text>
            <Text size="xs" c="dimmed">
              {t("maintenance.healthBodyHint")}
            </Text>
          </Stack>
          <Group gap="xs" wrap="wrap">
            {CLEANUP_KINDS.map(({ kind, labelKey }) => (
              <Button
                key={kind}
                size="xs"
                variant="light"
                leftSection={<IconTrash size={14} />}
                onClick={() => onCleanup(kind)}
                data-cleanup-kind={kind}
              >
                {t(labelKey)}
              </Button>
            ))}
            <Button
              size="xs"
              variant="subtle"
              leftSection={<IconRefresh size={14} />}
              onClick={onRefresh}
            >
              {t("maintenance.refresh")}
            </Button>
          </Group>
        </Group>
      </Card>

      {/* 最近清理活动垫在最后：体检页在固定视口下原本只用掉约 60% 高度
          （实测主内容到 y=540、视口 900），下半屏是空的。这块回答的是
          "上次清是什么时候、清掉了没有"——它和上面的体检结论必须挨着看才有用，
          而完整的任务历史仍在「清理任务」Tab，这里不复制表格。 */}
      <RecentCleanupPanel refreshKey={refreshKey} onViewAll={onViewAllTasks} />
    </Stack>
  );
}

/** 清理任务每页条数。 */
const CLEAN_TASK_PAGE_SIZE = 20;

/** 清理任务 Tab：历史表独占剩余高度。 */
function CleanTasksTab({ refreshKey }: { refreshKey: number }) {
  const { t } = useTranslation();
  const [tasks, setTasks] = useState<CleanTask[]>([]);
  const [total, setTotal] = useState(0);
  const [page, setPage] = useState(1);
  const [loadFailed, setLoadFailed] = useState(false);

  const load = useCallback(() => {
    listCleanTasks(page, CLEAN_TASK_PAGE_SIZE)
      .then((res) => {
        setTasks(res.items ?? []);
        setTotal(res.total ?? 0);
        setLoadFailed(false);
      })
      // 失败时**绝不**清空列表：本 Tab 由轮询驱动，清空会让 `hasRunning` 立刻变 false、
      // 定时器随之停掉，进行中的任务就此从界面消失——一次网络抖动看起来就像"任务丢了"。
      // 保留上次数据并置一条失败提示，下一轮成功即自动恢复。
      .catch(() => setLoadFailed(true));
  }, [page]);

  useEffect(load, [load, refreshKey]);

  // 仅在有进行中任务时轮询，终态立即停止。
  //
  // 分页带来的坑：`hasRunning` 只反映**当前页**。任务按创建时间倒序排，进行中的任务
  // 通常就在第 1 页，但用户翻到第 2 页后第 1 页的任务就从 `tasks` 里消失了——若只据
  // 当前页判断，轮询会在有任务仍在跑时停掉，而那些任务再也刷新不出来。
  // 因此「是否该轮询」的判据放宽为「**任意**任务存在即轮询」：多轮询几次的代价远小于
  // "任务从界面上消失"。终态页（全部 succeeded/failed）仍会停止，不会空转。
  const pageHasRunning = tasks.some(
    (task) => task.Status === "running" || task.Status === "queued",
  );
  // 不在第 1 页时假装还有可能在进行中：第 1 页才是新任务的落点，翻页后无法从本地
  // 数据判断"外面还有没有在跑的"，宁可继续轮询（1.5s 一次、只查一页，代价可控）。
  const mayHaveRunning = pageHasRunning || page > 1;
  useEffect(() => {
    if (!mayHaveRunning) return;
    const timer = window.setInterval(load, 1500);
    return () => window.clearInterval(timer);
  }, [mayHaveRunning, load]);

  const totalPages = Math.max(1, Math.ceil(total / CLEAN_TASK_PAGE_SIZE));

  return (
    <OpsSection
      title={t("maintenance.tasksTitle")}
      meta={t("maintenance.tasksTotal", { count: total })}
      testId="clean-tasks-section"
      style={{
        flex: 1,
        minHeight: 150,
        display: "flex",
        flexDirection: "column",
        overflow: "hidden",
      }}
      bodyStyle={{ flex: 1, minHeight: 0, overflow: "auto" }}
      bodyPadding={0}
      actions={
        <Group gap="xs">
          {totalPages > 1 ? (
            <Pagination
              value={page}
              onChange={setPage}
              total={totalPages}
              size="sm"
              data-testid="clean-tasks-pagination"
            />
          ) : null}
          <Button size="xs" variant="subtle" leftSection={<IconRefresh size={14} />} onClick={load}>
            {t("maintenance.refresh")}
          </Button>
        </Group>
      }
    >
      {loadFailed ? (
        <Box px="md" pt="sm">
          <Alert
            color="yellow"
            variant="light"
            icon={<IconAlertTriangle size={16} />}
            title={t("common.refreshFailedTitle")}
          >
            {t("maintenance.loadFailedHint")}
          </Alert>
        </Box>
      ) : null}
      {tasks.length === 0 ? (
        <Box p="xl">
          <Text size="sm" c="dimmed">
            {t("maintenance.tasksEmpty")}
          </Text>
        </Box>
      ) : (
        <Table striped verticalSpacing={6} stickyHeader miw={720}>
          <Table.Thead>
            <Table.Tr>
              <Table.Th>{t("maintenance.colKind")}</Table.Th>
              <Table.Th>{t("maintenance.colStatus")}</Table.Th>
              <Table.Th>{t("maintenance.colProgress")}</Table.Th>
              <Table.Th>{t("maintenance.colFreedBytes")}</Table.Th>
              <Table.Th>{t("maintenance.colElapsed")}</Table.Th>
              <Table.Th>{t("maintenance.colCreated")}</Table.Th>
              <Table.Th>{t("maintenance.colFailure")}</Table.Th>
            </Table.Tr>
          </Table.Thead>
          <Table.Tbody>
            {tasks.map((task) => (
              <Table.Tr key={task.ID} data-task-kind={task.Kind} data-task-status={task.Status}>
                <Table.Td>{task.Kind}</Table.Td>
                <Table.Td>
                  <Badge
                    size="sm"
                    variant="light"
                    color={
                      task.Status === "succeeded"
                        ? "green"
                        : task.Status === "failed"
                          ? "red"
                          : task.Status === "interrupted"
                            ? "orange"
                            : "blue"
                    }
                  >
                    {task.Status}
                  </Badge>
                </Table.Td>
                <Table.Td>
                  {task.Status === "running" && task.TotalItems > 0 ? (
                    <Progress value={(task.ProcessedItems / task.TotalItems) * 100} size="sm" />
                  ) : (
                    <Text size="sm" c="dimmed">
                      {task.ProcessedItems}/{task.TotalItems}
                    </Text>
                  )}
                </Table.Td>
                <Table.Td>{formatBytes(task.FreedBytes)}</Table.Td>
                <Table.Td>{formatElapsed(task.StartedAt, task.FinishedAt)}</Table.Td>
                <Table.Td>
                  <Text size="sm">{formatStamp(task.CreatedAt)}</Text>
                </Table.Td>
                <Table.Td>
                  {task.ErrorMessage ? (
                    <Text size="sm" c="red" style={{ wordBreak: "break-word" }}>
                      {task.ErrorMessage}
                    </Text>
                  ) : (
                    <Text size="sm" c="dimmed">
                      —
                    </Text>
                  )}
                </Table.Td>
              </Table.Tr>
            ))}
          </Table.Tbody>
        </Table>
      )}
    </OpsSection>
  );
}

/** 维护作业 Tab：清单表独占剩余高度，执行走确认弹窗（物理删除，不可恢复）。 */
function JobsTab() {
  const { t } = useTranslation();
  const state = useAsync(listMaintenanceJobs, [], { cacheKey: "maintenance-jobs" });
  const [pendingJob, setPendingJob] = useState<MaintenanceJob | null>(null);
  // 触发请求在途：禁用确认按钮，避免连点把同一作业触发多轮（作业是物理删除）。
  const [starting, setStarting] = useState(false);

  const runPendingJob = () => {
    if (!pendingJob || starting) return;
    setStarting(true);
    runMaintenanceJob(pendingJob.name)
      .then(() => {
        notifications.show({ color: "green", message: t("maintenance.jobAccepted") });
        setPendingJob(null);
      })
      .catch(() => notifications.show({ color: "red", message: t("maintenance.actionFailed") }))
      .finally(() => setStarting(false));
  };

  return (
    <>
      <OpsSection
        title={t("maintenance.jobsTitle")}
        meta={t("maintenance.jobsHint")}
        testId="jobs-section"
        style={{
          flex: 1,
          minHeight: 150,
          display: "flex",
          flexDirection: "column",
          overflow: "hidden",
        }}
        bodyStyle={{ flex: 1, minHeight: 0, overflow: "auto" }}
        bodyPadding={0}
      >
        <AsyncBoundary state={state}>
          {(res: { jobs?: MaintenanceJob[] }) => {
            // `jobs` 而非 `items`（后端既有形状）；用 `?? []` 兜底，
            // 避免字段改名时整页白屏——作业区块渲染不出来不该拖垮其余区块。
            const jobs = res?.jobs ?? [];
            if (jobs.length === 0) {
              return (
                <Box p="xl">
                  <Text size="sm" c="dimmed">
                    {t("maintenance.jobsEmpty")}
                  </Text>
                </Box>
              );
            }
            return (
              <Table striped verticalSpacing={6} stickyHeader miw={720}>
                <Table.Thead>
                  <Table.Tr>
                    <Table.Th>{t("maintenance.colJob")}</Table.Th>
                    <Table.Th>{t("maintenance.colInterval")}</Table.Th>
                    <Table.Th>{t("maintenance.colLastRun")}</Table.Th>
                    <Table.Th>{t("maintenance.colFailures")}</Table.Th>
                    <Table.Th>{t("maintenance.colRunning")}</Table.Th>
                    <Table.Th>{t("maintenance.colActions")}</Table.Th>
                  </Table.Tr>
                </Table.Thead>
                <Table.Tbody>
                  {jobs.map((job) => (
                    <Table.Tr key={job.name} data-job-name={job.name}>
                      <Table.Td>{job.name}</Table.Td>
                      <Table.Td>{job.intervalSeconds}s</Table.Td>
                      <Table.Td>{formatStamp(job.lastFinishedAt ?? job.lastStartedAt)}</Table.Td>
                      <Table.Td>{job.failures ?? 0}</Table.Td>
                      <Table.Td>
                        {/* 运行中态直接取自接口的 `running`（进程内实际状态），
                            不靠"最近执行时间是否很近"去猜——猜错会把空闲作业画成在跑。 */}
                        <Badge
                          size="sm"
                          variant="light"
                          color={job.running ? "blue" : "gray"}
                          data-job-running={job.running ? "true" : "false"}
                        >
                          {job.running ? t("maintenance.jobRunningNow") : t("maintenance.jobIdle")}
                        </Badge>
                      </Table.Td>
                      <Table.Td>
                        <Button
                          size="compact-xs"
                          variant="light"
                          color="red"
                          leftSection={<IconTrash size={12} />}
                          onClick={() => setPendingJob(job)}
                        >
                          {t("maintenance.runJob")}
                        </Button>
                      </Table.Td>
                    </Table.Tr>
                  ))}
                </Table.Tbody>
              </Table>
            );
          }}
        </AsyncBoundary>
      </OpsSection>
      <DestructiveConfirmModal
        opened={pendingJob !== null}
        title={t("maintenance.runJobTitle", { name: pendingJob?.name ?? "" })}
        message={t("maintenance.runJobIrreversible")}
        onConfirm={runPendingJob}
        onClose={() => setPendingJob(null)}
        pending={starting}
      />
    </>
  );
}

/** 预览清单模态框：第一层防护（可逐项勾选），确认后进入第二、三层。 */
function CleanupPreviewModal({
  preview,
  onCancel,
  onConfirm,
}: {
  preview: CleanupPreview | null;
  onCancel: () => void;
  onConfirm: (items: string[]) => void;
}) {
  const { t } = useTranslation();
  const [selected, setSelected] = useState<Set<string>>(new Set());

  // 每次打开默认全选：用户点「预览清理」的意图通常就是"清理这一类"，
  // 全选后让他们按需取消，比从零勾选快。
  useEffect(() => {
    if (preview) setSelected(new Set(preview.items.map((item) => item.path)));
  }, [preview]);

  if (!preview) return null;
  const chosen = preview.items.filter((item) => selected.has(item.path));
  const bytes = chosen.reduce((sum, item) => sum + item.bytes, 0);

  return (
    <Modal
      opened
      onClose={onCancel}
      centered
      size="lg"
      title={t("maintenance.previewTitle", { kind: preview.kind })}
    >
      <CleanupPreviewBody
        preview={preview}
        selected={selected}
        onToggle={(path) =>
          setSelected((prev) => {
            const next = new Set(prev);
            if (next.has(path)) next.delete(path);
            else next.add(path);
            return next;
          })
        }
        chosenCount={chosen.length}
        bytes={bytes}
        onCancel={onCancel}
        onConfirm={() => onConfirm(chosen.map((item) => item.path))}
      />
    </Modal>
  );
}

/** 预览弹窗内容（不含 Modal 外壳，便于在弹窗内直接渲染）。 */
function CleanupPreviewBody({
  preview,
  selected,
  onToggle,
  chosenCount,
  bytes,
  onCancel,
  onConfirm,
}: {
  preview: CleanupPreview;
  selected: Set<string>;
  onToggle: (path: string) => void;
  chosenCount: number;
  bytes: number;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  const { t } = useTranslation();
  return (
    <Stack gap="sm">
      <Text size="xs" c="dimmed">
        {t("maintenance.previewHint")}
      </Text>
      {preview.skipped && preview.skipped.length > 0 ? (
        <Alert color="yellow" variant="light" icon={<IconAlertTriangle size={16} />}>
          {t("maintenance.previewSkipped", { count: preview.skipped.length })}
        </Alert>
      ) : null}
      <ScrollArea.Autosize mah={320}>
        <Stack gap={4}>
          {preview.items.map((item) => (
            <Checkbox
              key={item.path}
              label={
                <Group gap="xs">
                  <Code style={{ wordBreak: "break-all" }}>{item.path}</Code>
                  <Text size="xs" c="dimmed">
                    {formatBytes(item.bytes)}
                  </Text>
                </Group>
              }
              checked={selected.has(item.path)}
              onChange={() => onToggle(item.path)}
            />
          ))}
        </Stack>
      </ScrollArea.Autosize>
      <Group justify="space-between" align="center">
        <Text size="xs" c="dimmed">
          {t("maintenance.previewSummary", { count: chosenCount, bytes: formatBytes(bytes) })}
        </Text>
        <Group gap="xs">
          <Button variant="default" onClick={onCancel}>
            {t("common.cancel")}
          </Button>
          <Button color="red" disabled={chosenCount === 0} onClick={onConfirm}>
            {t("maintenance.cleanupConfirm")}
          </Button>
        </Group>
      </Group>
    </Stack>
  );
}

export function MaintenancePage() {
  const { t } = useTranslation();
  const [params, setParams] = useSearchParams();
  // Tab 走查询参数（与迁移与备份页 ?tab= 同约定），直链与刷新后保持位置。
  //
  // 兼容旧深链接：`?tab=asset-trash` 是合并前的独立 Tab，现已并入 `trash`。
  // 直接落到 health 会让收藏过该链接的人以为功能没了，因此映射过去。
  const raw = params.get("tab");
  const normalized = raw === "asset-trash" ? "trash" : raw;
  const tab =
    normalized === "tasks" ||
    normalized === "trash" ||
    normalized === "jobs" ||
    normalized === "maven-versions" ||
    normalized === "maven-packages"
      ? normalized
      : "health";

  // Maven 版本清理面板需要可选的 hosted 仓库清单。
  // 只取 maven + hosted：版本清理是写动作，proxy/group 一律不支持（后端会 409），
  // 把它们列进下拉框只会让用户点出一个必然失败的选项。
  const [mavenRepos, setMavenRepos] = useState<{ name: string }[]>([]);
  useEffect(() => {
    listRepositories({ page: 1, page_size: 100 })
      .then((res) => {
        const items = (res.items ?? []) as { name: string; format?: string; type?: string }[];
        setMavenRepos(
          items
            .filter((r) => r.format === "maven" && r.type === "hosted")
            .map((r) => ({ name: r.name })),
        );
      })
      // 失败不弹错：这只是下拉候选，用户仍可手动输入坐标；
      // 弹一条红字会让"页面进不去"看起来像功能坏了。
      .catch(() => setMavenRepos([]));
  }, []);

  const changeTab = (value: string | null) => {
    const next = new URLSearchParams(params);
    if (value && value !== "health") next.set("tab", value);
    else next.delete("tab");
    setParams(next, { replace: true });
  };

  const healthState = useAsync(getStorageHealth, [], { cacheKey: "storage-health" });
  const [preview, setPreview] = useState<CleanupPreview | null>(null);
  const [confirming, setConfirming] = useState<{
    kind: CleanupKind;
    items: string[];
    bytes: number;
  } | null>(null);
  const [refreshKey, setRefreshKey] = useState(0);
  // 清理请求在途：用于禁用确认按钮。这条请求会移走上百个目录，
  // 手抖连点会让第二、三次点击撞 409，界面看起来像"清理失败"。
  const [cleaning, setCleaning] = useState(false);

  const bump = () => setRefreshKey((n) => n + 1);
  const refreshArtifacts = () => {
    repositoryChanged();
    bump();
  };

  // 第一层防护：预览清单（弹窗内可逐项勾选）。预览本身**只读**。
  const openPreview = (kind: CleanupKind) => {
    previewCleanup(kind)
      .then((res) => setPreview(res))
      .catch(() => notifications.show({ color: "red", message: t("maintenance.actionFailed") }));
  };

  const runCleanup = () => {
    if (!confirming || cleaning) return;
    setCleaning(true);
    executeCleanup({ kind: confirming.kind, items: confirming.items })
      .then(() => {
        notifications.show({ color: "green", message: t("maintenance.cleanupDone") });
        setConfirming(null);
        healthState.reload();
        bump();
      })
      .catch((err: unknown) => {
        // 单并发冲突是**正常业务结果**（另一轮正在跑），如实提示而不是报"失败"。
        const text = err instanceof Error ? err.message : String(err);
        notifications.show({
          color: "red",
          message: text.includes("cleanup_running")
            ? t("maintenance.cleanupRunning")
            : t("maintenance.actionFailed"),
        });
      })
      .finally(() => setCleaning(false));
  };

  return (
    <PageShell testId="maintenance-page" gap={12}>
      <Tabs
        value={tab}
        onChange={changeTab}
        keepMounted={false}
        style={{ flex: 1, minHeight: 0, display: "flex", flexDirection: "column" }}
      >
        <Tabs.List style={{ flexShrink: 0 }}>
          <Tabs.Tab value="health">{t("maintenance.tabHealth")}</Tabs.Tab>
          <Tabs.Tab value="trash">{t("maintenance.tabTrash")}</Tabs.Tab>
          <Tabs.Tab value="maven-packages">{t("maintenance.tabMavenPackages")}</Tabs.Tab>
          <Tabs.Tab value="maven-versions">{t("maintenance.tabMavenVersions")}</Tabs.Tab>
          <Tabs.Tab value="tasks">{t("maintenance.tabTasks")}</Tabs.Tab>
          <Tabs.Tab value="jobs">{t("maintenance.tabJobs")}</Tabs.Tab>
        </Tabs.List>

        <Tabs.Panel
          value="health"
          pt="md"
          style={{ flex: 1, minHeight: 0, display: "flex", flexDirection: "column", gap: 12 }}
        >
          <AsyncBoundary state={healthState}>
            {(health: StorageHealth) => (
              <Stack gap="md" style={{ flex: 1, minHeight: 0 }}>
                {health.partialError ? (
                  <Alert color="yellow" variant="light" icon={<IconAlertTriangle size={16} />}>
                    {t("maintenance.partialError", { reason: health.partialError })}
                  </Alert>
                ) : null}
                <FactsStrip
                  health={health}
                  refreshKey={refreshKey}
                  onCleanup={openPreview}
                  onRefresh={healthState.reload}
                  onViewAllTasks={() => changeTab("tasks")}
                />
              </Stack>
            )}
          </AsyncBoundary>
        </Tabs.Panel>

        <Tabs.Panel
          value="trash"
          pt="md"
          style={{ flex: 1, minHeight: 0, display: "flex", flexDirection: "column" }}
        >
          {/* 一个入口、两个分区：制品（删除的版本）与存储清理（作业扫出的垃圾）。
              早先它们是两个并列 Tab，用户删完东西不知道该去哪个找。 */}
          <UnifiedTrashPanel refreshKey={refreshKey} onChanged={refreshArtifacts} />
        </Tabs.Panel>

        <Tabs.Panel
          value="maven-packages"
          pt="md"
          style={{ flex: 1, minHeight: 0, display: "flex", flexDirection: "column" }}
        >
          <MavenPackageBatchPanel repositories={mavenRepos} onTrashed={refreshArtifacts} />
        </Tabs.Panel>

        <Tabs.Panel
          value="maven-versions"
          pt="md"
          style={{ flex: 1, minHeight: 0, display: "flex", flexDirection: "column" }}
        >
          <MavenVersionCleanupPanel repositories={mavenRepos} onTrashed={refreshArtifacts} />
        </Tabs.Panel>

        <Tabs.Panel
          value="tasks"
          pt="md"
          style={{ flex: 1, minHeight: 0, display: "flex", flexDirection: "column" }}
        >
          <CleanTasksTab refreshKey={refreshKey} />
        </Tabs.Panel>

        <Tabs.Panel
          value="jobs"
          pt="md"
          style={{ flex: 1, minHeight: 0, display: "flex", flexDirection: "column" }}
        >
          <JobsTab />
        </Tabs.Panel>
      </Tabs>

      <CleanupPreviewModal
        preview={preview}
        onCancel={() => setPreview(null)}
        onConfirm={(items) => {
          if (!preview) return;
          const bytes = preview.items
            .filter((item) => items.includes(item.path))
            .reduce((sum, item) => sum + item.bytes, 0);
          setConfirming({ kind: preview.kind, items, bytes });
          setPreview(null);
        }}
      />

      <DestructiveConfirmModal
        opened={confirming !== null}
        title={t("maintenance.cleanupTitle")}
        message={t("maintenance.cleanupMessage", {
          count: confirming?.items.length ?? 0,
          bytes: formatBytes(confirming?.bytes ?? 0),
        })}
        onConfirm={runCleanup}
        onClose={() => setConfirming(null)}
        pending={cleaning}
      />
    </PageShell>
  );
}
