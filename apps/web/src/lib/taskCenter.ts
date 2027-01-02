import {
  getMigration,
  getBackup,
  getBackupImport,
  type CleanTask,
  listBackups,
  listBackupImports,
  listCleanTasks,
  listMaintenanceJobs,
  listMigrations,
} from "../api/endpoints";
import type { MigrationTask, BackupImport, BackupPackage } from "../api/types";
import { request, ApiError } from "../api/client";
import { parseUtc } from "./timeFormat";

export const taskSources = ["migration", "backup", "restore", "cleanup", "job"] as const;
export type TaskSource = (typeof taskSources)[number];
export type Phase =
  | "planned"
  | "queued"
  | "running"
  | "done"
  | "failed"
  | "cancelled"
  | "partial"
  | "interrupted"
  | "pending_restart"
  | "idle"
  | "unknown";
export type TaskRow = {
  source: TaskSource;
  id: string;
  status: Phase;
  raw: string;
  created?: string | null;
  changed?: string | null;
  progress?: { current: number; total: number; bytes?: boolean };
  detail?: string | null;
};
export const TASK_SIZE = 10;

function phase(raw: string): Phase {
  switch (raw) {
    case "done":
    case "succeeded":
    case "completed":
      return "done";
    case "fetching":
    case "packing":
    case "snapshotting":
    case "staging":
      return "running";
    case "planned":
    case "running":
    case "cancelled":
    case "failed":
    case "interrupted":
    case "pending_restart":
    case "queued":
      return raw;
    default:
      return "unknown";
  }
}

function invalid(): never {
  throw new ApiError("invalid_task_data", "Invalid task payload", 0);
}

function validateRow(row: TaskRow) {
  if (
    typeof row.id !== "string" ||
    !row.id ||
    row.id === "undefined" ||
    row.id === "null" ||
    typeof row.raw !== "string" ||
    !row.raw
  )
    invalid();
  if (row.source !== "job" && !parseUtc(row.created)) invalid();
  if (
    row.source === "cleanup" &&
    (!row.progress || row.progress.current < 0 || row.progress.total < 0)
  )
    invalid();
  return row;
}

function list<T>(response: { items: T[]; total: number }, map: (item: T) => TaskRow) {
  if (
    !response ||
    !Array.isArray(response.items) ||
    !Number.isSafeInteger(response.total) ||
    response.total < 0 ||
    response.total < response.items.length
  )
    invalid();
  const rows = response.items.map((item) => validateRow(map(item)));
  return { rows, total: response.total, at: new Date().toISOString() };
}

const migrationRow = (r: MigrationTask): TaskRow => ({
  source: "migration",
  id: String(r.id),
  raw: r.status,
  status: phase(r.status),
  created: r.createdAt,
  changed: r.updatedAt,
  detail: r.errorMessage,
});
const backupRow = (r: BackupPackage): TaskRow => ({
  source: "backup",
  id: r.packageId,
  raw: r.status,
  status: phase(r.status),
  created: r.createdAt,
  changed: r.finishedAt,
  detail: r.errorSummary,
});
const restoreRow = (r: BackupImport): TaskRow => ({
  source: "restore",
  id: r.importId,
  raw: r.status,
  status: phase(r.status),
  created: r.createdAt,
  changed: r.updatedAt,
  detail: [r.errorCode, r.error].filter(Boolean).join(" "),
  progress:
    r.fetchedBytes != null && r.totalBytes != null && r.totalBytes > 0
      ? { current: r.fetchedBytes, total: r.totalBytes, bytes: true }
      : undefined,
});
const cleanupRow = (r: CleanTask): TaskRow => ({
  source: "cleanup",
  id: String(r.ID),
  raw: r.Status,
  status:
    r.ProcessedItems > 0 && ["failed", "interrupted"].includes(r.Status)
      ? "partial"
      : phase(r.Status),
  created: r.CreatedAt,
  changed: r.FinishedAt ?? r.StartedAt,
  detail: r.ErrorMessage,
  progress:
    Number.isFinite(r.ProcessedItems) && Number.isFinite(r.TotalItems)
      ? { current: r.ProcessedItems, total: r.TotalItems }
      : undefined,
});

// 列表按创建时间倒序。跨页面返回或新任务入队时，选中项可能已被挤出当前分页。
// 只补读这一个标识，不遍历历史列表，也不给每一行单独发请求。
export async function readSelectedTask(source: TaskSource, id: string) {
  if (!id || id === "." || id === ".." || /[/\\]/.test(id)) invalid();
  if ((source === "cleanup" || source === "migration") && !/^[1-9][0-9]*$/.test(id)) invalid();
  let row: TaskRow;
  switch (source) {
    case "backup":
      row = backupRow(await getBackup(id));
      break;
    case "restore":
      row = restoreRow(await getBackupImport(id));
      break;
    case "migration":
      row = migrationRow(await getMigration(Number(id)));
      break;
    case "cleanup":
      row = cleanupRow(await request<CleanTask>("/maintenance/clean-tasks/" + id));
      break;
    case "job":
      return invalid();
  }
  if (row.id !== id) invalid();
  return validateRow(row);
}
// 所有重试和自动刷新都只读取状态。执行、恢复、重跑只能在已有的来源页面重新确认。
export async function taskPage(source: TaskSource, page: number) {
  const params = { page, page_size: TASK_SIZE };
  switch (source) {
    case "migration":
      return list(await listMigrations(params), migrationRow);
    case "backup":
      return list(await listBackups(params), backupRow);
    case "restore":
      return list(await listBackupImports(params), restoreRow);
    case "cleanup":
      return list(await listCleanTasks(page, TASK_SIZE), cleanupRow);
    case "job": {
      const { jobs } = await listMaintenanceJobs();
      if (!Array.isArray(jobs)) invalid();
      return list({ items: jobs, total: jobs.length }, (r) => {
        const raw =
          r.running === true
            ? "running"
            : r.running === false
              ? r.lastError
                ? "failed"
                : "idle"
              : "unknown";
        return {
          source,
          id: r.name,
          raw,
          status: raw,
          created: r.lastStartedAt,
          changed: r.lastFinishedAt,
          detail: r.lastError,
        };
      });
    }
  }
}

export function sourcePath(row: TaskRow) {
  switch (row.source) {
    case "migration":
      return "/migrations/" + encodeURIComponent(row.id);
    case "backup":
    case "restore":
      return "/migrations?tab=backups";
    case "cleanup":
      return "/maintenance?tab=tasks";
    case "job":
      return "/maintenance?tab=jobs";
  }
}

// 审计只记录受理与手动操作；用相同的动作与受理标识查找，不将受理回执当成任务已完成。
export function taskAuditPath(row: TaskRow) {
  const from = parseUtc(row.created);
  const query = new URLSearchParams();
  if (from) {
    query.set("range", "custom");
    query.set("from", new Date(from.getTime() - 5 * 60_000).toISOString());
    query.set("to", new Date(Math.min(Date.now(), from.getTime() + 29 * 86400_000)).toISOString());
  } else query.set("range", "30d");
  switch (row.source) {
    case "cleanup":
      query.set("action", "maintenance.cleanup");
      query.set("q", "任务=" + row.id + ";");
      break;
    case "job":
      query.set("action", "maintenance.job_run");
      query.set("q", row.id);
      break;
    case "migration":
      query.set("q", "migration=" + row.id + ";");
      break;
    default:
      query.set("q", row.id);
  }
  return "/audit-logs?" + query.toString();
}
