// MSW 请求处理器：把 api/openapi.yaml 定义的 0.2.0 管理面端点映射到内存态 store。
// 浏览器（src/browser.ts）与 Node（src/node.ts）双端复用同一组 handlers，
// 保证 web 开发态脱离后端可跑、vitest 集成测试与真实 fetch 链路同源。
import { http, HttpResponse } from "msw";

import { mockAuditLogList, mockMetrics, mockUser } from "./handlers";
import { securityAuditHandlers } from "./securityAudit";
import { securityCaseHandlers } from "./securityCases";
import { securityOpsHandlers } from "./securityOps";
import {
  observabilityStore,
  type AuditCategory,
  type AuditQuery,
  type AuditResult,
  type NotificationQuery,
} from "./observability";
import { MOCK_LICENSES } from "./licenses.gen";
import { mockNetworkDelayMs, mockVolumeFactor } from "./console";
import {
  DEV_MOCK_ROUTE_HEADER,
  currentDevMockScenario,
  interceptDevMockScenario,
} from "./scenario";
import {
  MOCK_SECOND_ADMIN_TOKEN,
  MOCK_TOKEN,
  mockSettingHistory,
  nextSnapshotTick,
  num,
  snapshotJitter,
  store,
} from "./store";
import { MOCK_APP_VERSION, MOCK_SCHEMA_VERSION } from "./version";
import type { components } from "./schema.gen";
import type {
  AclEntry,
  BackupDrillAccepted,
  BackupDrillCheck,
  BackupPackage,
  BackupImport,
  BackupVerificationLevel,
  BackupVerificationReport,
  DrillBackupRequest,
  WriteFreezeState,
  MigrationPlan,
  MigrationReport,
  MigrationSourceAuth,
  MigrationSourceConfig,
  MigrationTask,
  PublishPolicy,
  RemoteNexusSourceConfig,
  Repository,
  User,
} from "./store";
function err(code: string, message: string, status: number) {
  return HttpResponse.json({ error: { code, message } }, { status });
}

/**
 * validateRepoOutboundProxy 按真实后端契约校验仓库的 outboundProxyId。
 *
 * 后端 `RepositoryService.validateConfig` 的规则：
 * - hosted / group 不得携带该字段（任何非 0 值都 400）；
 * - proxy 上该字段必须指向**存在且启用**的代理（`OutboundProxyService.Exists`）。
 *
 * 少了这层校验，mock 会把任意 id（含不存在、已停用）直接落库，
 * 于是「绑定不存在的代理应 400」「停用代理不可绑定」这两条前端错误分支在 mock 下永远测不到（#3）。
 *
 * 返回 null 表示通过，否则返回应回给调用方的 400 响应。
 */
function validateRepoOutboundProxy(
  type: Repository["type"],
  outboundProxyId: number | undefined,
): ReturnType<typeof err> | null {
  if (!outboundProxyId) {
    return null;
  }
  if (type !== "proxy") {
    return err("bad_request", "仅 proxy 仓库可绑定出站代理", 400);
  }
  const proxy = mockOutboundProxies.find((p) => p.id === outboundProxyId);
  if (!proxy) {
    return err("bad_request", "指定的出站代理不存在", 400);
  }
  if (!proxy.enabled) {
    return err("bad_request", "指定的出站代理已停用", 400);
  }
  return null;
}

/**
 * validateRepoNegativeCacheTtl 校验负缓存 TTL 的三态语义。
 *
 * 真实后端 `validateConfig` 的规则：0..3600 合法、越界 400；
 * -1 只在**更新 proxy** 时表示「恢复继承」，是其独有的哨兵值（创建路径不接受负数）；
 * hosted / group 完全不得携带该字段。
 *
 * 原先 store 用一个 undefined 同时承载「不设置」和「非法值」，
 * 越界值被静默吞掉（创建变成隐式继承、更新变成静默重置为继承），
 * 把前端的错误分支变成了假通过（#4 / #B5-8）。
 *
 * 返回 null 表示通过，否则返回应回给调用方的 400 响应。
 */
function validateRepoNegativeCacheTtl(
  type: Repository["type"],
  value: number | undefined,
  allowInherit: boolean,
): ReturnType<typeof err> | null {
  if (value === undefined) {
    return null;
  }
  if (!Number.isFinite(value)) {
    return err("bad_request", "负缓存 TTL 须为整数", 400);
  }
  if (value === -1) {
    if (!allowInherit || type !== "proxy") {
      return err("bad_request", "仅 proxy 仓库在更新时可恢复继承负缓存 TTL", 400);
    }
    return null;
  }
  if (value < 0 || value > 3600) {
    return err("bad_request", "负缓存 TTL 须在 0-3600 秒之间", 400);
  }
  if (type !== "proxy") {
    return err("bad_request", "仅 proxy 仓库可设置负缓存 TTL", 400);
  }
  return null;
}

/** 后端 `CleanupKind*` 常量：未知类别必须 400，不能静默返回空清单。 */
const KNOWN_CLEANUP_KINDS = new Set(["empty_dirs", "stale_uploads", "pre_restore", "quarantine"]);

function isKnownCleanupKind(kind: string): boolean {
  return KNOWN_CLEANUP_KINDS.has(kind);
}

/**
 * 从请求体读 `ids`；空数组或格式错误返回 null（调用方据此回 400）。
 *
 * 后端的约定是「ids 必填且不能为空」——mock 也必须 400，否则前端漏传时
 * 本地会显示"恢复成功 0 条"，线上才暴露成错误。
 */
async function readIds(request: Request): Promise<number[] | null> {
  const body = (await request.json().catch(() => null)) as { ids?: unknown } | null;
  if (!body || !Array.isArray(body.ids) || body.ids.length === 0) {
    return null;
  }
  return body.ids.filter((id): id is number => typeof id === "number");
}

/** 存储回收站样本：三种 kind 各一条，让状态与类别列在本地都能看到非空态。 */
const MOCK_TRASH_ENTRIES = [
  {
    ID: 1,
    TaskID: 1,
    Kind: "empty_dirs",
    OriginalPath: "/data/blobs/0a/ea",
    TrashPath: "/data/trash/1/1",
    IsDir: true,
    Bytes: 0,
    Status: "staged",
    CreatedAt: "2026-10-30 09:12:00",
    ResolvedAt: null,
  },
  {
    ID: 2,
    TaskID: 2,
    Kind: "stale_uploads",
    OriginalPath: "/data/backup-uploads/partial-1",
    TrashPath: "/data/trash/2/1",
    IsDir: true,
    Bytes: 10_020_101,
    Status: "staged",
    CreatedAt: "2026-10-30 08:40:00",
    ResolvedAt: null,
  },
  {
    ID: 3,
    TaskID: 3,
    Kind: "pre_restore",
    OriginalPath: "/data/pre-restore-20261030",
    TrashPath: "/data/trash/3/1",
    IsDir: true,
    Bytes: 5_242_880,
    Status: "staged",
    CreatedAt: "2026-10-29 18:05:00",
    ResolvedAt: null,
  },
];

const MOCK_TRASH_BYTES = MOCK_TRASH_ENTRIES.reduce((sum, e) => sum + e.Bytes, 0);

/** 四类清理各自的候选样本：key 与后端 `CleanupKind*` 常量一致。 */
function cleanupCandidates(kind: string): { path: string; isDir: boolean; bytes: number }[] {
  switch (kind) {
    case "empty_dirs":
      return [
        { path: "blobs/0a/ea", isDir: true, bytes: 0 },
        { path: "blobs/23/5c", isDir: true, bytes: 0 },
      ];
    case "stale_uploads":
      return [{ path: "backup-uploads/partial-1", isDir: true, bytes: 10_020_101 }];
    case "pre_restore":
      return [{ path: "pre-restore-20261030", isDir: true, bytes: 5_242_880 }];
    case "quarantine":
      return [{ path: "blobs/quarantine/aa", isDir: false, bytes: 15_728_640 }];
    default:
      return [];
  }
}

/** 资产回收站样本：覆盖两种 scope，用于验收「来源」列与恢复/清理按钮。
 *
 * 可变数组是刻意的：版本清理/批量清理/恢复/彻底清理都要真实增删条目，
 * 「移入回收站 → 在回收站里看到 → 恢复/清理后消失」这条闭环在本地必须可走通，
 * 只回成功不落数据等于"移入黑洞"，前后两端都验不到。 */
const MOCK_ASSET_TRASH_ENTRIES: {
  id: number;
  repositoryId: number;
  repositoryName: string;
  path: string;
  scope: string;
  size: number;
  trashedAt: string;
}[] = [
  {
    id: 1,
    repositoryId: 1,
    repositoryName: "maven-hosted",
    path: "com/example/demo/1.17.0/demo-1.17.0.jar",
    scope: "whole_version",
    size: 2_167_993,
    trashedAt: "2026-10-30 09:12:00",
  },
  {
    id: 2,
    repositoryId: 1,
    repositoryName: "maven-hosted",
    path: "com/example/demo/1.17-SNAPSHOT/demo-1.17-20261030.101500-3.jar",
    scope: "snapshot_build",
    size: 2_152_067,
    trashedAt: "2026-10-29 22:40:00",
  },
];

/** nextAssetTrashId 分配递增的回收站条目 id。 */
let nextAssetTrashId = MOCK_ASSET_TRASH_ENTRIES.length + 1;

/** mockTrashedAt 生成与样本同格式的入站时间戳。 */
function mockTrashedAt(): string {
  return new Date().toISOString().slice(0, 19).replace("T", " ");
}

/** appendAssetTrashEntries 把移入回收站的路径落成可查询的条目。 */
function appendAssetTrashEntries(
  repoName: string,
  paths: string[],
  scope: "whole_version" | "snapshot_build",
): void {
  for (const path of paths) {
    MOCK_ASSET_TRASH_ENTRIES.push({
      id: nextAssetTrashId++,
      repositoryId: 1,
      repositoryName: repoName,
      path,
      scope,
      size: 2_000_000,
      trashedAt: mockTrashedAt(),
    });
  }
}

/** removeAssetTrashEntries 按 id 移除条目（恢复或彻底清理后不再可见）。 */
function removeAssetTrashEntries(ids: number[]): void {
  const gone = new Set(ids);
  for (let i = MOCK_ASSET_TRASH_ENTRIES.length - 1; i >= 0; i--) {
    const entry = MOCK_ASSET_TRASH_ENTRIES[i];
    if (entry && gone.has(entry.id)) {
      MOCK_ASSET_TRASH_ENTRIES.splice(i, 1);
    }
  }
}

/** mockMavenVersionFilePaths 按坐标派生一批与 plan 端点一致形态的文件清单，
 * 供版本清理/批量清理落入回收站（与 plan 同源的文件名才能让「移入的正是预览里看见的」成立）。 */
function mockMavenVersionFilePaths(
  groupId: string,
  artifactId: string,
  version: string,
  buildId?: string,
): string[] {
  const dir = `${groupId.replaceAll(".", "/")}/${artifactId}/${version}`;
  const isSnapshot = version.endsWith("-SNAPSHOT");
  const stem = `${artifactId}-${isSnapshot ? (buildId ?? version) : version}`;
  return [
    `${dir}/${stem}.jar`,
    `${dir}/${stem}.pom`,
    `${dir}/${stem}-sources.jar`,
    `${dir}/${stem}.jar.sha1`,
    `${dir}/${stem}.jar.md5`,
  ];
}

const MOCK_USER_TOKEN = "mock.jwt.token:user";
const MOCK_ANONYMOUS_ID = 0;
const MOCK_ADMIN_ID = 1;
const MOCK_USER_ID = 2;
const MOCK_SECOND_ADMIN_ID = 3;

// 主机监控的模拟网卡：两个非回环网卡，与后端 host_network_interface_minute 口径一致
// （总量 = 自网卡启动以来的累计字节数，随采样单调不减）。
const MOCK_HOST_INTERFACES = [
  {
    name: "eth0",
    receiveBase: 4_200_000_000,
    transmitBase: 1_600_000_000,
    receiveRate: 8192,
    transmitRate: 4096,
  },
  {
    name: "wlan0",
    receiveBase: 900_000_000,
    transmitBase: 320_000_000,
    receiveRate: 2048,
    transmitRate: 1024,
  },
] as const;

const auditCategories = new Set<AuditCategory>([
  "management_change",
  "asset_change",
  "security_event",
  "replication",
]);
const auditResults = new Set<AuditResult>(["success", "failure", "pending", "unknown"]);

function bearerToken(request: Request) {
  const header = request.headers.get("Authorization") ?? "";
  return header.startsWith("Bearer ") ? header.slice("Bearer ".length) : "";
}

function mockUserId(request: Request): number | undefined {
  switch (bearerToken(request)) {
    case MOCK_TOKEN:
      return MOCK_ADMIN_ID;
    case MOCK_USER_TOKEN:
      return MOCK_USER_ID;
    case MOCK_SECOND_ADMIN_TOKEN:
      return MOCK_SECOND_ADMIN_ID;
    default:
      return undefined;
  }
}

/** 受保护端点统一鉴权：仅接受 mock 管理员或普通用户令牌。 */
function unauthorized(request: Request) {
  return mockUserId(request) === undefined ? err("unauthorized", "未认证", 401) : null;
}

/** 管理员端点鉴权：未知令牌未认证，普通用户令牌无权限。 */
function adminUnauthorized(request: Request) {
  const userId = mockUserId(request);
  if (userId === undefined) {
    return err("unauthorized", "未认证", 401);
  }
  return userId !== undefined && store.findUser(userId)?.role === "admin"
    ? null
    : err("forbidden", "需要管理员权限", 403);
}

function isGlobalAdmin(userId: number): boolean {
  return store.findUser(userId)?.role === "admin";
}

function auditQuery(url: URL): AuditQuery | null {
  const from = url.searchParams.get("from") ?? undefined;
  const to = url.searchParams.get("to") ?? undefined;
  if (Boolean(from) !== Boolean(to)) return null;
  if (from && to) {
    const fromMs = Date.parse(from);
    const toMs = Date.parse(to);
    if (
      !Number.isFinite(fromMs) ||
      !Number.isFinite(toMs) ||
      fromMs >= toMs ||
      toMs - fromMs > 30 * 86_400_000
    ) {
      return null;
    }
  }
  const categories = url.searchParams.getAll("category");
  const results = url.searchParams.getAll("result");
  if (
    !categories.every((value): value is AuditCategory =>
      auditCategories.has(value as AuditCategory),
    )
  ) {
    return null;
  }
  if (!results.every((value): value is AuditResult => auditResults.has(value as AuditResult))) {
    return null;
  }
  // 关键字搜索（q）与风险状态（attention）在服务端过滤，保证全量分页下的语义一致。
  const q = url.searchParams.get("q") ?? undefined;
  const attentionParam = url.searchParams.get("attention") ?? undefined;
  if (attentionParam && attentionParam !== "pending" && attentionParam !== "acknowledged") {
    return null;
  }
  return {
    from,
    to,
    categories: categories as AuditCategory[],
    results: results as AuditResult[],
    actor: url.searchParams.get("actor") ?? undefined,
    repository: url.searchParams.get("repository") ?? undefined,
    q,
    attention: attentionParam as "pending" | "acknowledged" | undefined,
    method: url.searchParams.get("method") ?? undefined,
    action: url.searchParams.get("action") ?? undefined,
    clientIp: url.searchParams.get("clientIp") ?? undefined,
    actorEmail: url.searchParams.get("actorEmail") ?? undefined,
    authSource: url.searchParams.get("authSource") ?? undefined,
  };
}

function auditPage(url: URL, prefix: string): { offset: number; limit: number } | null {
  const limit = integerQuery(url, "limit");
  if (limit.invalid || (limit.value !== undefined && (limit.value < 1 || limit.value > 100))) {
    return null;
  }
  // 显式 offset 优先于游标：分页器可直接跳到任意页，无需顺序回放游标。
  const explicitOffset = integerQuery(url, "offset");
  if (explicitOffset.invalid || (explicitOffset.value !== undefined && explicitOffset.value < 0)) {
    return null;
  }
  if (explicitOffset.value !== undefined) {
    return { offset: explicitOffset.value, limit: limit.value ?? 50 };
  }
  const cursor = url.searchParams.get("cursor");
  if (!cursor) return { offset: 0, limit: limit.value ?? 50 };
  const match = new RegExp(`^${prefix}(\\d+)$`).exec(cursor);
  if (!match) return null;
  return { offset: Number(match[1]), limit: limit.value ?? 50 };
}

function acknowledgementActor(
  request: Request,
): { displayName: string; subjectType: "user"; userId: number; authSource: string } | null {
  const userId = mockUserId(request);
  const user = userId === undefined ? undefined : store.findUser(userId);
  return user?.role === "admin"
    ? { displayName: user.username, subjectType: "user", userId: user.id, authSource: "web" }
    : null;
}

function repositoryActionUnauthorized(
  request: Request,
  repository: string,
  action: "read" | "write" | "publish" | "admin",
) {
  const userId = mockUserId(request);
  if (userId === undefined) {
    return err("unauthorized", "未认证", 401);
  }
  if (isGlobalAdmin(userId)) {
    return null;
  }
  const allowed = store.canAccess(repository, userId, action);
  if (allowed === null) {
    return err("not_found", "仓库不存在", 404);
  }
  return allowed ? null : err("forbidden", "无权访问该仓库", 403);
}

function repositoryReadUnauthorized(request: Request, repository: string) {
  const userId = mockUserId(request) ?? MOCK_ANONYMOUS_ID;
  if (isGlobalAdmin(userId)) {
    return null;
  }
  const allowed = store.canAccess(repository, userId, "read");
  if (allowed === null) {
    return err("not_found", "仓库不存在", 404);
  }
  if (allowed) {
    return null;
  }
  return userId === MOCK_ANONYMOUS_ID
    ? err("unauthorized", "未认证", 401)
    : err("forbidden", "无权访问该仓库", 403);
}

/**
 * 搜索的 `repository=` 限定：非管理员 / 匿名对「仓库不存在」与「存在但无权」返回**同一个**
 * 404 not_found，两者不可区分。
 *
 * 与 repositoryReadUnauthorized（仓库内浏览用，401 / 403）刻意不同：全局搜索是匿名可达的
 * 入口，若两种情形给出不同响应，调用方反复改 `repository=` 参数就能枚举出实例上有哪些私有
 * 仓库存在。管理员不受限——他本就搜得到全部仓库，没有可泄漏的差异。
 */
function searchRepositoryDenied(userId: number, repository: string) {
  if (isGlobalAdmin(userId)) {
    return null;
  }
  // 有 read 权限：照常搜索（不是「限定即拒绝」）。
  if (store.canAccess(repository, userId, "read")) {
    return null;
  }
  // 不存在（canAccess 返回 null）与存在但无权（false）合流到同一个响应。
  return err("not_found", "资源不存在", 404);
}

function integerQuery(url: URL, key: string): { value?: number; invalid: boolean } {
  const raw = url.searchParams.get(key);
  if (raw === null) {
    return { invalid: false };
  }
  if (!/^[+-]?\d+$/.test(raw)) {
    return { invalid: true };
  }
  const value = Number(raw);
  return { value, invalid: !Number.isInteger(value) };
}

function intParam(url: URL, key: string, fallback: number): number {
  const raw = url.searchParams.get(key);
  const n = raw === null ? NaN : Number.parseInt(raw, 10);
  return Number.isFinite(n) && n > 0 ? n : fallback;
}

type DownloadGroupedTrendResponse = components["schemas"]["DownloadGroupedTrendResponse"];
type RepositoryDownloadTrendResponse = components["schemas"]["RepositoryDownloadTrendResponse"];
type DownloadTrendPoint = components["schemas"]["DownloadTrendPoint"];

interface DownloadTrendWindow {
  from: string;
  to: string;
  fromMs: number;
  toMs: number;
}

/** 解析下载趋势窗口：from/to 成对出现，缺省取最近 24 小时，跨度不超过 30 天。 */
function downloadTrendWindow(url: URL, now = Date.now()): DownloadTrendWindow | null {
  const from = url.searchParams.get("from");
  const to = url.searchParams.get("to");
  if ((from === null) !== (to === null)) return null;
  if (from === null || to === null) {
    const toMs = now;
    const fromMs = toMs - 24 * 60 * 60_000;
    return { from: new Date(fromMs).toISOString(), to: new Date(toMs).toISOString(), fromMs, toMs };
  }
  const isoDateTime = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/;
  const fromMs = Date.parse(from);
  const toMs = Date.parse(to);
  if (
    !isoDateTime.test(from) ||
    !isoDateTime.test(to) ||
    !Number.isFinite(fromMs) ||
    !Number.isFinite(toMs) ||
    fromMs >= toMs ||
    toMs - fromMs > 30 * 24 * 60 * 60_000
  ) {
    return null;
  }
  return { from, to, fromMs, toMs };
}

/** 下载趋势桶粒度与 operationsBucket 保持一致。 */
function downloadTrendBucket(window: DownloadTrendWindow): "minute" | "hour" | "day" {
  const span = window.toMs - window.fromMs;
  if (span <= 24 * 60 * 60_000) return "minute";
  if (span <= 7 * 24 * 60 * 60_000) return "hour";
  return "day";
}

/** 按分钟源桶与 [from,to) 规则生成服务端同起点的连续聚合桶。 */
function downloadTrendBuckets(window: DownloadTrendWindow, bucket: "minute" | "hour" | "day") {
  const minuteMs = 60_000;
  const stepMs =
    bucket === "minute" ? minuteMs : bucket === "hour" ? 60 * minuteMs : 24 * 60 * minuteMs;
  const firstSourceMinute = Math.ceil(window.fromMs / minuteMs) * minuteMs;
  const endSourceMinute = Math.ceil(window.toMs / minuteMs) * minuteMs;
  if (firstSourceMinute >= endSourceMinute) return [];
  const firstBucket = Math.floor(firstSourceMinute / stepMs) * stepMs;
  const lastBucket = Math.floor((endSourceMinute - minuteMs) / stepMs) * stepMs;
  const buckets: Array<{ from: string; to: string }> = [];
  for (let cursor = firstBucket; cursor <= lastBucket; cursor += stepMs) {
    buckets.push({
      from: new Date(cursor).toISOString(),
      to: new Date(cursor + stepMs).toISOString(),
    });
  }
  return buckets;
}

/** 字符串转稳定种子，让不同仓库得到可复现但有区别的演示数据。 */
function downloadTrendHash(value: string): number {
  let hash = 2_166_136_261;
  for (let index = 0; index < value.length; index += 1) {
    hash = Math.imul(hash ^ value.charCodeAt(index), 16_777_619);
  }
  return hash >>> 0;
}

/** 仓库列表排序的最小结构（id/audit 等其余字段不参与排序）。 */
type RepoLike = Pick<Repository, "name" | "type" | "createdAt"> & {
  artifactCount?: number;
  totalSize?: number;
};

/** 按 sort 参数排序仓库（名称/类型/制品数/总大小/创建时间），未识别的排序键保持原序。 */
function sortRepoItems(items: RepoLike[], sort: string | null, desc: boolean): RepoLike[] {
  const field =
    sort === "artifact_count"
      ? "artifactCount"
      : sort === "total_size"
        ? "totalSize"
        : sort === "created_at"
          ? "createdAt"
          : sort === "type"
            ? "type"
            : sort === "name"
              ? "name"
              : null;
  if (!field) return items;
  const dir = desc ? -1 : 1;
  const numeric = field === "artifactCount" || field === "totalSize";
  return [...items].sort((a, b) => {
    const av = numeric ? (a[field] ?? 0) : (a[field] ?? "");
    const bv = numeric ? (b[field] ?? 0) : (b[field] ?? "");
    if (av === bv) return 0;
    return (av > bv ? 1 : -1) * dir;
  });
}

function isEmptyScenario(request: Request): boolean {
  return request.headers.get("X-Jian-DevMock-Scenario") === "empty";
}

const notificationStatuses = ["unacknowledged", "acknowledged", "all"] as const;

// ——  备份包内存态（仅 devmock）——
// 生成过程用定时器推进状态，便于在浏览器里看到 queued → snapshotting → packing → done。
//
// 预置两条真实来源分布（手动 + 自动），让来源列在 devmock 下就能看到两种取值。
function seedBackups(): BackupPackage[] {
  const now = Date.now();
  const iso = (msAgo: number) => new Date(now - msAgo).toISOString();
  return [
    {
      packageId: "bk-20260910-090000-a1b2c3",
      mode: "hot",
      origin: "manual",
      status: "done",
      label: "例行备份",
      sizeBytes: 73400320,
      counts: {
        users: 5,
        tokens: 8,
        repositories: 20,
        acls: 12,
        assets: 74481,
        formatMetadata: 74,
      },
      nodeId: "np-demo",
      appVersion: MOCK_APP_VERSION,
      dbSchemaVersion: MOCK_SCHEMA_VERSION,
      createdAt: iso(6 * 3600 * 1000),
      finishedAt: iso(6 * 3600 * 1000 - 42000),
    },
    {
      packageId: "bk-20260910-030000-d4e5f6",
      mode: "hot",
      origin: "auto",
      status: "done",
      label: "周期自动备份",
      sizeBytes: 71303168,
      counts: {
        users: 5,
        tokens: 8,
        repositories: 20,
        acls: 12,
        assets: 74478,
        formatMetadata: 74,
      },
      nodeId: "np-demo",
      appVersion: MOCK_APP_VERSION,
      dbSchemaVersion: MOCK_SCHEMA_VERSION,
      createdAt: iso(12 * 3600 * 1000),
      finishedAt: iso(12 * 3600 * 1000 - 38000),
    },
  ];
}

const mockBackups: BackupPackage[] = seedBackups();

let mockBackupSeq = 1;

// —— 服务器上未被管理的备份包（仅 devmock）——
// 模拟 backups/ 目录里"有包体、无登记行"的残留：两个可导入的合法包，一个无法识别的伪包。
// 导入其中一个后，它会被并入 mockBackups，从而不再出现在 unmanaged 列表里
// （与后端 Scan 的差集口径一致）。
const mockUnmanagedBackups: Array<{
  fileId: string;
  packageId: string;
  sizeBytes: number;
  modifiedAt: string;
  hasSidecar: boolean;
  valid: boolean;
  reason?: string;
  renamed: boolean;
}> = [
  {
    fileId: "bk-20261013-082334-f7ed3f",
    packageId: "bk-20261013-082334-f7ed3f",
    sizeBytes: 210639,
    modifiedAt: new Date(Date.now() - 5 * 24 * 3600 * 1000).toISOString(),
    hasSidecar: true,
    valid: true,
    renamed: false,
  },
  {
    fileId: "bk-20261014-213902-573c66",
    packageId: "bk-20261014-213902-573c66",
    sizeBytes: 542724,
    modifiedAt: new Date(Date.now() - 4 * 24 * 3600 * 1000).toISOString(),
    hasSidecar: false,
    valid: true,
    renamed: false,
  },
  {
    fileId: "bk-20261015-000000-broken",
    packageId: "",
    sizeBytes: 4096,
    modifiedAt: new Date(Date.now() - 3 * 24 * 3600 * 1000).toISOString(),
    hasSidecar: false,
    valid: false,
    reason: "归档无法打开或不是本产品的节点备份包",
    renamed: false,
  },
];

// —— 恢复演练报告内存态（仅 devmock）——
// 按包标识分桶存放报告，最近优先（与后端 ListByPackage 的排序口径一致）。
// 预置一条**失败**报告：失败报告是演练最该留下的产物，界面必须能如实渲染它，
// 所以 devmock 默认就该带上一条，而不是只给"一切正常"的样例。
const mockDrillReports = new Map<string, BackupVerificationReport[]>();

let mockDrillSeq = 1;

function drillReportId(): number {
  mockDrillSeq += 1;
  return mockDrillSeq;
}

/** 按包标识取报告列表（最近优先）；首次访问时注入一条预置失败报告。 */
function drillReportsFor(packageId: string): BackupVerificationReport[] {
  const existing = mockDrillReports.get(packageId);
  if (existing) {
    return existing;
  }
  const seeded: BackupVerificationReport[] = [
    {
      id: drillReportId(),
      packageId,
      level: "deep",
      ok: false,
      startedAt: new Date(Date.now() - 3 * 3600 * 1000).toISOString(),
      finishedAt: new Date(Date.now() - 3 * 3600 * 1000 + 5230).toISOString(),
      durationMs: 5230,
      checks: [
        {
          name: "integrity",
          ok: true,
          detail: "归档完整：制品 74481 件，blob 74481 个（73400320 字节），级别 deep",
          durationMs: 4100,
        },
        {
          name: "extract",
          ok: true,
          detail: "已解包到隔离目录：/var/lib/jianartifact/backup-drill/…",
          durationMs: 980,
        },
        {
          name: "sqlite",
          ok: true,
          detail: "quick_check 通过，关键表（5 张）可查询",
          durationMs: 120,
        },
        {
          name: "blobs",
          ok: false,
          detail: "解出的 blob 数不符：manifest 74481 实际 74478",
          durationMs: 30,
        },
      ],
      errorSummary: "解出的 blob 数不符：manifest 74481 实际 74478",
    },
  ];
  mockDrillReports.set(packageId, seeded);
  return seeded;
}

/** 生成一次"演练结果"报告：浅校验全通过，深校验按序号交替通过 / 失败，覆盖两种渲染分支。 */
function buildDrillReport(
  packageId: string,
  level: BackupVerificationLevel,
): BackupVerificationReport {
  const deep = level === "deep";
  const assets = findMockBackup(packageId)?.counts?.assets ?? 0;
  const startedAt = new Date().toISOString();
  const durationMs = deep ? 4200 : 180;
  const flaky = deep && drillReportId() % 2 === 0;
  const checks: BackupDrillCheck[] = [
    {
      name: "integrity",
      ok: true,
      detail: `归档完整：制品 ${assets} 件，blob ${assets} 个（73400320 字节），级别 ${level}`,
      durationMs: deep ? 3600 : 90,
    },
    {
      name: "extract",
      ok: true,
      detail: "已解包到隔离目录：/var/lib/jianartifact/backup-drill/…",
      durationMs: deep ? 500 : 60,
    },
    { name: "sqlite", ok: true, detail: "quick_check 通过，关键表（5 张）可查询", durationMs: 40 },
    {
      name: "blobs",
      ok: !flaky,
      detail: flaky
        ? `解出的 blob 数不符：manifest ${assets} 实际 ${Math.max(0, assets - 3)}`
        : `解出的 blob 数与 manifest 一致：${assets} 个`,
      durationMs: 20,
    },
  ];
  return {
    id: drillReportId(),
    packageId,
    level,
    ok: checks.every((check) => check.ok),
    startedAt,
    finishedAt: new Date(Date.parse(startedAt) + durationMs).toISOString(),
    durationMs,
    checks,
    ...(checks.every((check) => check.ok)
      ? {}
      : { errorSummary: checks.find((check) => !check.ok)?.detail ?? "" }),
  };
}

/** 演练是否"正在跑"：受理后短暂保留，便于界面看到轮询中的加载态。 */
const pendingDrills = new Set<string>();

// —— 写入冻结窗口内存态（仅 devmock）——
// 进程内一个状态对象；未冻结时仅含 frozen:false，避免输出 until/frozenAt。
let mockFreeze: WriteFreezeState = { frozen: false };

// —— 从 URL 导入备份包内存态（仅 devmock）——
// 预置 2~3 条真实分布：一条待重启、一条成功、一条失败（带 errorCode + error）。
function seedImports(): BackupImport[] {
  const now = Date.now();
  const iso = (msAgo: number) => new Date(now - msAgo).toISOString();
  return [
    {
      importId: "imp-20260908-140000-a1b2c3",
      origin: "url",
      status: "pending_restart",
      sourceUrl: "https://repo.example.com/backups/bk-20260908.tar.gz",
      operator: "admin",
      overwrite: true,
      deep: false,
      totalBytes: 73400320,
      fetchedBytes: 73400320,
      blobCount: 74481,
      packageId: "bk-20260908-140000-a1b2c3",
      createdAt: iso(2 * 86_400_000),
      updatedAt: iso(2 * 86_400_000),
      finishedAt: iso(2 * 86_400_000),
      restorePendingAt: iso(2 * 86_400_000),
    },
    {
      importId: "imp-20260909-100000-d4e5f6",
      origin: "cli",
      status: "done",
      operator: "admin",
      overwrite: false,
      deep: true,
      totalBytes: 52428800,
      fetchedBytes: 52428800,
      blobCount: 51024,
      packageId: "bk-20260909-100000-d4e5f6",
      createdAt: iso(86_400_000),
      updatedAt: iso(86_400_000),
      finishedAt: iso(86_400_000),
    },
    {
      importId: "imp-20260909-160000-g7h8i9",
      origin: "upload",
      status: "failed",
      operator: "admin",
      overwrite: false,
      deep: false,
      totalBytes: 10485760,
      fetchedBytes: 3145728,
      blobCount: 0,
      errorCode: "manifest_schema_version_unsupported",
      error: "包 manifest 的 schemaVersion 不被当前版本支持",
      createdAt: iso(20 * 3_600_000),
      updatedAt: iso(20 * 3_600_000),
    },
  ];
}

let mockImports: BackupImport[] = seedImports();
let mockImportSeq = 1;

// 待重启生效的恢复。
// 只有导入/上传到达 pending_restart 时才置位——这正是后端的真实语义：暂存成功后写
// restore.pending，此后任何导入都会被 409 restore_pending 拒绝，直到重启完成替换。
// null 表示无待生效恢复（绝大多数时候）。
let mockPendingRestore: { packageId: string; origin: string; stagedAt: string } | null = null;

// —— 分片上传备份包内存态（仅 devmock）——
// 服务端决定的分片大小固定 8 MiB；uploadedChunks 以实际收到的分片为准（可续传）。
const UPLOAD_CHUNK_SIZE = 8 * 1024 * 1024;
type UploadStatus = "initialized" | "receiving" | "completed" | "aborted";
interface MockUploadSession {
  uploadId: string;
  fileName: string;
  totalBytes: number;
  chunkSize: number;
  uploadedChunks: number[];
  status: UploadStatus;
  expiresAt: string;
}
let mockUploads: Record<string, MockUploadSession> = {};
// 进程内单调递增、不复位：uploadId 只到秒级时间戳，若序号同时复位，同秒内的不同会话
// （尤其并行用例）会撞出相同 id；真实后端 id 必然唯一，这里对齐该语义。
let mockUploadIdCounter = 0;

/** 定时推进导入状态：queued → fetching（fetchedBytes 渐进逼近 totalBytes）→ staging → pending_restart。
 * 终态后写 restore.pending 标记，等待重启替换；便于前端进度条与轮询可见。 */
function advanceMockImport(importId: string): void {
  const find = () => mockImports.find((item) => item.importId === importId);
  setTimeout(() => {
    const rec = find();
    if (rec && rec.status === "queued") {
      rec.status = "fetching";
    }
  }, 300);
  const timer = setInterval(() => {
    const rec = find();
    if (!rec || rec.status !== "fetching") {
      clearInterval(timer);
      return;
    }
    // totalBytes/fetchedBytes 在契约里是可选的，这里取本地非空值参与运算。
    const total = rec.totalBytes ?? 0;
    const fetched = rec.fetchedBytes ?? 0;
    rec.fetchedBytes = Math.min(total, fetched + Math.ceil(total * 0.25));
    rec.updatedAt = new Date().toISOString();
    if ((rec.fetchedBytes ?? 0) >= total) {
      clearInterval(timer);
      rec.status = "staging";
      rec.blobCount = 74481;
      setTimeout(() => {
        const r = find();
        if (r) {
          r.status = "pending_restart";
          r.packageId = `bk-${new Date()
            .toISOString()
            .replace(/[-:T.]/g, "")
            .slice(0, 14)}-imported`;
          r.finishedAt = new Date().toISOString();
          r.restorePendingAt = new Date().toISOString();
          r.updatedAt = new Date().toISOString();
          // 同步置位"有待生效恢复"：界面据此把两个导入按钮转橙并解释"为什么现在导入不了"，
          // 与后端写 restore.pending 的效果一一对应。
          mockPendingRestore = {
            packageId: r.packageId,
            origin: r.origin,
            stagedAt: r.restorePendingAt,
          };
        }
      }, 500);
    }
  }, 400);
}

/** 复位备份包内存态（测试用例间隔离用；devmock 自身长驻时保持状态）。 */
export function resetMockBackups(): void {
  mockBackups.splice(0, mockBackups.length, ...seedBackups());
  mockBackupSeq = 1;
  // 冻结窗口与导入记录同属备份域，一并复位，避免用例间状态泄漏。
  mockFreeze = { frozen: false };
  mockImports = seedImports();
  mockImportSeq = 1;
  // 待生效恢复也是备份域状态：不复位会让"某用例导入过"泄漏成"下个用例一进来就待重启"。
  mockPendingRestore = null;
  // 分片上传会话同属备份域，一并复位，避免用例间状态泄漏。
  // 注意 mockUploadIdCounter 不复位：id 需跨会话保持唯一。
  mockUploads = {};
  // 未管理包列表本身是只读夹具（导入后果是并入 mockBackups，不从这里删除），
  // 但 mockBackups 已被上面的 seedBackups 复位，所以这里不必额外处理。
}

function findMockBackup(packageId: string): BackupPackage | undefined {
  return mockBackups.find((item) => item.packageId === packageId);
}

function createMockBackup(mode: BackupPackage["mode"], label: string): BackupPackage {
  mockBackupSeq += 1;
  const stamp = new Date()
    .toISOString()
    .replace(/[-:T.]/g, "")
    .slice(0, 14);
  return {
    packageId: `bk-${stamp}-dev${String(mockBackupSeq).padStart(3, "0")}`,
    mode,
    // Web 端发起的生成一律是人工来源；自动来源只由 backup-auto 作业产生。
    origin: "manual",
    status: "queued",
    label,
    sizeBytes: 0,
    nodeId: "np-demo",
    appVersion: MOCK_APP_VERSION,
    dbSchemaVersion: MOCK_SCHEMA_VERSION,
    createdAt: new Date().toISOString(),
  };
}

/** 定时推进生成状态；终态补上包体大小与计数。 */
function advanceMockBackup(packageId: string): void {
  const stages: Array<{ status: BackupPackage["status"]; delay: number }> = [
    { status: "snapshotting", delay: 500 },
    { status: "packing", delay: 1500 },
  ];
  for (const stage of stages) {
    setTimeout(() => {
      const found = findMockBackup(packageId);
      if (found && found.status !== "done" && found.status !== "failed") {
        found.status = stage.status;
      }
    }, stage.delay);
  }
  setTimeout(() => {
    const found = findMockBackup(packageId);
    if (found && found.status !== "failed") {
      found.status = "done";
      found.sizeBytes = 73400320;
      found.counts = {
        users: 5,
        tokens: 8,
        repositories: 20,
        acls: 12,
        assets: 74481,
        formatMetadata: 74,
      };
      found.finishedAt = new Date().toISOString();
    }
  }, 2600);
}
/** 解析通知中心查询参数；非法组合返回 null（映射 400）。 */
function notificationQuery(url: URL): NotificationQuery | null {
  const params = url.searchParams;
  const from = params.get("from") ?? undefined;
  const to = params.get("to") ?? undefined;
  if ((from === undefined) !== (to === undefined)) return null;
  const rawStatus = params.get("status") ?? undefined;
  if (rawStatus !== undefined && !notificationStatuses.includes(rawStatus as never)) return null;
  const rawLimit = params.get("limit");
  let limit: number | undefined;
  if (rawLimit !== null) {
    limit = Number.parseInt(rawLimit, 10);
    if (!Number.isFinite(limit) || limit < 1 || limit > 100) return null;
  }
  const rawCursor = params.get("cursor");
  let cursor: number | undefined;
  if (rawCursor !== null) {
    cursor = Number.parseInt(rawCursor, 10);
    if (!Number.isFinite(cursor) || cursor < 0) return null;
  }
  return {
    from,
    to,
    status: rawStatus as NotificationQuery["status"],
    limit,
    cursor,
  };
}

function isSetupEmptyScenario(request: Request): boolean {
  return isEmptyScenario(request) && request.headers.get(DEV_MOCK_ROUTE_HEADER) === "/setup";
}

const EMPTY_MIGRATION_TASK_ID = 1;
const EMPTY_MIGRATION_TIME = "2026-08-26T00:00:00Z";

function emptyMigrationTask(id: number): MigrationTask | null {
  if (id !== EMPTY_MIGRATION_TASK_ID) {
    return null;
  }
  return {
    id,
    status: "planned",
    sourceType: "online_rest",
    conflictPolicy: "skip",
    createdAt: EMPTY_MIGRATION_TIME,
    updatedAt: EMPTY_MIGRATION_TIME,
    plan: {
      repositories: [],
      warnings: [],
      stats: { repositoryCount: 0, estimatedAssets: 0 },
      estimated: true,
    },
  };
}

function emptyMigrationReport(id: number): MigrationReport | null {
  const task = emptyMigrationTask(id);
  if (!task) {
    return null;
  }
  return {
    taskId: task.id,
    status: task.status,
    sourceType: task.sourceType,
    conflictPolicy: task.conflictPolicy,
    totals: { copied: 0, skipped: 0, failed: 0 },
    raw: {},
  };
}

function prepareMigrationFixtureScenario(request: Request): void {
  // 复用统一场景解析：浏览器正常访问不带场景头，此时就是 normal，必须注入夹具，
  // 否则"迁移与搬迁"页在开发态永远停在「暂无数据」。
  const scenario = currentDevMockScenario(request);
  if (scenario === "normal" || scenario === "loading") {
    store.ensureMigrationLifecycleFixtures();
  }
}

// 模拟仓库仅为本次网页上传保留原始 Blob。文件删除或替换后对应对象可回收。
const webTransferBytes = new WeakMap<object, Blob>();
function webTransferPath(request: Request) {
  const paths = new URL(request.url).searchParams.getAll("path");
  if (paths.length !== 1) return null;
  const value = paths[0]!;
  if (
    value.includes("\\") ||
    value.split("/").some((part) => !part || part === "." || part === "..")
  )
    return null;
  return value;
}
function rawProtocolTarget(request: Request): { repository: string; path: string } | null {
  const parts = new URL(request.url).pathname.split("/").filter(Boolean);
  if (parts[0] !== "repository" || parts.length < 3) {
    return null;
  }
  return {
    repository: decodeURIComponent(parts[1]!),
    path: parts
      .slice(2)
      .map((part) => decodeURIComponent(part))
      .join("/"),
  };
}

interface BootstrapBody {
  username?: string;
  password?: string;
}
interface CreateUserBody {
  username?: string;
  password?: string;
  role?: User["role"];
}
interface UpdateUserBody {
  role?: User["role"];
  status?: User["status"];
  webLoginDisabled?: boolean;
}
/** 新建 / 更新 / 加成员的请求体（与契约 schema 同形）。 */
interface CreateUserGroupBody {
  name?: string;
  description?: string;
}
interface UpdateUserGroupBody {
  name?: string;
  description?: string;
}
interface AddUserGroupMemberBody {
  userId?: number;
}
interface CreateRepoBody {
  name?: string;
  format?: Repository["format"];
  type?: Repository["type"];
  visibility?: Repository["visibility"];
  description?: string;
  remoteUrl?: string;
  members?: string[];
  aliases?: string[];
  /** 存储配额（0/缺省 = 不限）。 */
  quotaBytes?: number;
  quotaAssets?: number;
  /** 代理缓存保留天数（0/缺省 = 关闭；仅 proxy 有语义）。 */
  cacheRetentionDays?: number;
  outboundProxyId?: number;
  negativeCacheTtlSeconds?: number;
}

interface AssetOperationBody {
  action?: "delete" | "move" | "rename";
  targets?: {
    type?:
      | "raw_path"
      | "maven_version"
      | "maven_artifact"
      | "npm_package"
      | "npm_version"
      | "asset_path";
    path?: string;
  }[];
  destinationPath?: string;
  newPath?: string;
  overrideReason?: string;
}

type ValidAssetOperationBody = AssetOperationBody & {
  action: NonNullable<AssetOperationBody["action"]>;
  targets: NonNullable<AssetOperationBody["targets"]>;
  overrideReason: string;
};

function isValidAssetOperationBody(body: AssetOperationBody): body is ValidAssetOperationBody {
  return (
    (body.action === "delete" || body.action === "move" || body.action === "rename") &&
    Array.isArray(body.targets) &&
    body.targets.every(
      (target) =>
        (target.type === "raw_path" ||
          target.type === "maven_version" ||
          target.type === "maven_artifact" ||
          target.type === "npm_package" ||
          target.type === "npm_version" ||
          target.type === "asset_path") &&
        typeof target.path === "string" &&
        target.path.trim().length > 0,
    ) &&
    typeof body.overrideReason === "string" &&
    body.overrideReason.trim().length > 0 &&
    body.overrideReason.length <= 512
  );
}

/** devmock 版时间单位换算表：与后端 domain/duration_unit.go 的 unitSeconds 对齐。 */
const MOCK_UNIT_SECONDS: Record<string, number> = {
  seconds: 1,
  minutes: 60,
  hours: 3600,
  days: 86400,
  weeks: 7 * 86400,
  months: 30 * 86400,
  years: 365 * 86400,
};

/**
 * 解析间隔表达式（"5m"/"2h"/"1d"/"1mo"/"1y"，裸数字按秒）。
 * 无法解析时返回 null，由调用方回落到秒字段。
 */
function parseMockDurationExpression(raw: string): number | null {
  const s = raw.trim().toLowerCase();
  if (!s) return null;
  const m = /^(\d+)\s*([a-z]*)$/.exec(s);
  if (!m) return null;
  const value = Number(m[1]);
  if (!Number.isFinite(value) || value < 0) return null;
  if (value === 0) return 0;
  const suffix = m[2];
  if (!suffix) return value;
  const unitMap: Record<string, string> = {
    s: "seconds",
    sec: "seconds",
    secs: "seconds",
    second: "seconds",
    seconds: "seconds",
    m: "minutes",
    min: "minutes",
    mins: "minutes",
    minute: "minutes",
    minutes: "minutes",
    h: "hours",
    hr: "hours",
    hour: "hours",
    hours: "hours",
    d: "days",
    day: "days",
    days: "days",
    w: "weeks",
    week: "weeks",
    weeks: "weeks",
    mo: "months",
    month: "months",
    months: "months",
    y: "years",
    year: "years",
    years: "years",
  };
  const unit = unitMap[suffix];
  if (!unit) return null;
  return value * (MOCK_UNIT_SECONDS[unit] ?? 1);
}

/** 秒 → 最适合显示的「数值 + 单位」（天优先于周，与后端一致）。 */
function mockDurationToParts(seconds: number): { value: number; unit: string } {
  if (!Number.isFinite(seconds) || seconds <= 0) return { value: 0, unit: "seconds" };
  for (const unit of ["years", "months", "days", "weeks", "hours", "minutes"]) {
    const unitSecs = MOCK_UNIT_SECONDS[unit] ?? 1;
    if (seconds % unitSecs === 0 && seconds / unitSecs >= 1) {
      return { value: seconds / unitSecs, unit };
    }
  }
  return { value: seconds, unit: "seconds" };
}

/** 秒 → 中文可读表达（与后端 FormatDurationHuman 对齐）。 */
function mockFormatDurationHuman(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds <= 0) return "关闭";
  const { value, unit } = mockDurationToParts(seconds);
  const names: Record<string, string> = {
    years: "年",
    months: "个月",
    weeks: "周",
    days: "天",
    hours: "小时",
    minutes: "分钟",
    seconds: "秒",
  };
  return `${value} ${names[unit]}`;
}

export const handlers = [
  ...securityAuditHandlers,
  ...securityCaseHandlers,
  ...securityOpsHandlers,
  // 安全管理路由先鉴权，其余业务路由由通用场景守卫处理。
  // 同一个前置守卫承担网速模拟，未命中场景时继续走既有路由。
  http.all("*", async ({ request }) => {
    const scenarioResponse = await interceptDevMockScenario(request);
    if (scenarioResponse) return scenarioResponse;
    const delay = mockNetworkDelayMs();
    if (delay > 0) {
      await new Promise((resolve) => setTimeout(resolve, delay));
    }
    return undefined;
  }),

  // —— 健康 / 状态（公开）——
  http.get("*/healthz", () =>
    HttpResponse.json({
      status: "ok",
      version: store.status().version,
      auditCollection: "unknown",
    }),
  ),
  http.get("*/readyz", () => HttpResponse.json({ status: "ok", version: store.status().version })),
  // `/auth/me` 供 OIDC 回调后的前端取身份快照（开发环境返回 mock 用户）。
  http.get("*/api/v1/auth/me", () => HttpResponse.json(mockUser())),
  // OIDC 登录（开发环境不接真实 IdP：起跳指向示例地址，回调直接回带 mock 会话令牌）。
  http.get("*/api/v1/auth/oidc/start", () =>
    HttpResponse.redirect("https://idp.example.com/authorize?client_id=devmock&state=devmock"),
  ),
  http.get("*/api/v1/auth/oidc/callback", () =>
    HttpResponse.redirect(`/login#token=${encodeURIComponent(MOCK_TOKEN)}`),
  ),
  // 运维指标端点（文本暴露格式，与后端 /metrics 同口径）。
  http.get(
    "*/metrics",
    () =>
      new HttpResponse(mockMetrics(), {
        headers: { "Content-Type": "text/plain; version=0.0.4; charset=utf-8" },
      }),
  ),
  http.get("*/api/v1/status", ({ request }) =>
    HttpResponse.json(
      isSetupEmptyScenario(request)
        ? { ...store.status(), initialized: false, userCount: 0, bootstrapAllowed: true }
        : store.status(),
    ),
  ),

  // —— 开源协议清单（admin 专属，非契约）——
  http.get(
    "*/api/v1/licenses",
    ({ request }) =>
      adminUnauthorized(request) ??
      HttpResponse.json(
        isEmptyScenario(request) ? { ...MOCK_LICENSES, go: [], npm: [] } : MOCK_LICENSES,
      ),
  ),

  // —— 全局制品搜索（开发态仓库树夹具）——
  http.get("*/api/v1/search", ({ request }) => {
    if (isEmptyScenario(request)) {
      return HttpResponse.json({ items: [], total: 0, facets: [] });
    }
    const url = new URL(request.url);
    const userId = mockUserId(request) ?? MOCK_ANONYMOUS_ID;
    if (userId === MOCK_ANONYMOUS_ID && !store.anonymousAccess()) {
      return err("unauthorized", "未认证", 401);
    }
    const repository = url.searchParams.get("repository") ?? "";
    const readableRepositories = isGlobalAdmin(userId)
      ? undefined
      : store.readableRepositoryNames(userId);
    if (repository) {
      const denied = searchRepositoryDenied(userId, repository);
      if (denied) {
        return denied;
      }
    }
    const order = url.searchParams.get("order") === "desc" ? "desc" : "asc";
    const base = store.searchAssets(
      url.searchParams.get("q") ?? "",
      url.searchParams.get("sort") ?? "path",
      order,
      intParam(url, "page", 1),
      intParam(url, "page_size", 50),
      readableRepositories,
    );
    // `group_by=package` 才追加聚合字段，其余情形响应形状与改造前逐字段一致
    // （file 模式只多出 items[].sha1 这类纯追加键时也保持一致）。
    const groupByPackage = url.searchParams.get("group_by") === "package";
    if (!groupByPackage) {
      return HttpResponse.json(base);
    }
    const { packages, scanned, packageTotal } = store.searchPackages(
      url.searchParams.get("q") ?? "",
      readableRepositories,
      url.searchParams,
    );
    return HttpResponse.json({
      ...base,
      total: scanned,
      packageTotal,
      packages,
      memberPageSize: 100,
      aggregation: { scanned, truncated: false },
      appliedOrder: url.searchParams.get("sort") ? order : "relevance",
    });
  }),

  // —— 搜索建议（开发态，非契约端点）——
  //
  // 前端搜索框已经在调这个端点（SearchSuggestInput），mock 里若没有处理器，`pnpm dev`
  // 下该功能会静默不可见（请求落到 SPA 回退或直接 404）。
  //
  // 口径与后端一致：空 q 返回空 items 而不是 400；limit 缺省 10、夹取到 [1, 20] 且
  // 不报错；候选只落在可读仓库内（无 read 权限的仓库连名字都不出现），可读集合为空
  // 时返回 200 + 空 items，绝不 403（403 会把「这里存在一个你看不到的仓库」泄漏出去）。
  http.get("*/api/v1/search/suggest", ({ request }) => {
    const url = new URL(request.url);
    const userId = mockUserId(request) ?? MOCK_ANONYMOUS_ID;
    if (userId === MOCK_ANONYMOUS_ID && !store.anonymousAccess()) {
      return err("unauthorized", "未认证", 401);
    }
    if (isEmptyScenario(request)) {
      return HttpResponse.json({ items: [] });
    }
    // undefined = 不限（管理员搜全部）；否则收窄到「public ∪ 主体被授 read」。
    const readable = isGlobalAdmin(userId) ? undefined : store.readableRepositoryNames(userId);
    const items = store.searchSuggest(
      url.searchParams.get("q") ?? "",
      readable,
      intParam(url, "limit", 10),
    );
    return HttpResponse.json({ items });
  }),

  // —— 认证（公开）——
  http.post("*/api/v1/auth/bootstrap", async ({ request }) => {
    const body = (await request.json().catch(() => ({}))) as BootstrapBody;
    if (!body.username || !body.password) {
      return err("bad_request", "用户名与口令必填", 400);
    }
    const user = store.bootstrap(body.username);
    if (!user) {
      return err("already_initialized", "实例已初始化，自举关闭", 409);
    }
    // 与真实后端对齐：首管理员直签会话（MFA 自助可选，安装认领票机制已移除，
    // 即使客户端多传 claimTicket 也被忽略）。
    return HttpResponse.json({ next: "authenticated", token: MOCK_TOKEN, user }, { status: 201 });
  }),

  http.post("*/api/v1/auth/login", async ({ request }) => {
    const body = (await request.json().catch(() => ({}))) as BootstrapBody;
    if (!body.username || !body.password) {
      return err("bad_request", "用户名与口令必填", 400);
    }
    const user = store.login(body.username);
    if (!user) {
      return err("unauthorized", "用户名或口令错误", 401);
    }
    return HttpResponse.json(
      {
        next: "authenticated",
        token:
          user.id === MOCK_SECOND_ADMIN_ID
            ? MOCK_SECOND_ADMIN_TOKEN
            : user.role === "admin"
              ? MOCK_TOKEN
              : MOCK_USER_TOKEN,
        user,
      },
      { status: 200 },
    );
  }),

  http.post(
    "*/api/v1/auth/logout",
    ({ request }) => unauthorized(request) ?? new HttpResponse(null, { status: 204 }),
  ),

  // —— 用户 ——
  http.get("*/api/v1/users", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    if (isEmptyScenario(request)) {
      return HttpResponse.json({ items: [], total: 0 });
    }
    const url = new URL(request.url);
    return HttpResponse.json(
      store.listUsers(intParam(url, "page", 1), intParam(url, "page_size", 20)),
    );
  }),

  http.post("*/api/v1/users", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as CreateUserBody;
    if (!body.username || !body.password) {
      return err("bad_request", "用户名与口令必填", 400);
    }
    const user = store.createUser(body.username, body.role ?? "user");
    if (!user) {
      return err("conflict", "用户名已存在", 409);
    }
    return HttpResponse.json(user, { status: 201 });
  }),

  http.patch("*/api/v1/users/:id", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as UpdateUserBody;
    const user = store.updateUser(Number(params.id), body);
    return user ? HttpResponse.json(user) : err("not_found", "用户不存在", 404);
  }),

  http.delete("*/api/v1/users/:id", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    return store.deleteUser(Number(params.id))
      ? new HttpResponse(null, { status: 204 })
      : err("not_found", "用户不存在", 404);
  }),

  http.post("*/api/v1/users/:id/password", async ({ request, params }) => {
    const denied = unauthorized(request);
    if (denied) {
      return denied;
    }
    const userId = mockUserId(request)!;
    if (userId !== MOCK_ADMIN_ID && userId !== Number(params.id)) {
      return err("forbidden", "只能修改自己的口令", 403);
    }
    const body = (await request.json().catch(() => ({}))) as { password?: string };
    if (!body.password || body.password.length < 8) {
      return err("bad_request", "口令至少 8 位", 400);
    }
    return store.findUser(Number(params.id))
      ? new HttpResponse(null, { status: 204 })
      : err("not_found", "用户不存在", 404);
  }),

  // 管理员 Web 代签一次性 MFA 认领票：票明文仅此一次返回（tk- 前缀），结构对齐契约。
  http.post("*/api/v1/users/:id/mfa/claim-ticket", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as { reason?: string };
    if (!body.reason) {
      return err("bad_request", "签发原因不能为空", 400);
    }
    if (mockUserId(request) === Number(params.id)) {
      return err("forbidden", "不得为本人签发认领票", 403);
    }
    const target = store.findUser(Number(params.id));
    if (!target) {
      return err("not_found", "用户不存在", 404);
    }
    if (target.status !== "active") {
      return err("conflict", "目标账号当前状态不允许签发", 409);
    }
    return HttpResponse.json(
      {
        ticketId: "tki-mock-01",
        ticket: "tk-mockplaintextticket",
        username: target.username,
        expiresAt: new Date(Date.now() + 15 * 60_000).toISOString(),
      },
      { status: 201 },
    );
  }),

  // 管理员发布账号策略，mock 与真实管理接口保持同一路径与字段。
  http.get("*/api/v1/users/:id/publish-policies/:repo", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) return denied;
    const policy = store.getPublishPolicy(Number(params.id), String(params.repo));
    return policy ? HttpResponse.json(policy) : err("not_found", "用户或 Hosted 仓库不存在", 404);
  }),

  http.put("*/api/v1/users/:id/publish-policies/:repo", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) return denied;
    const body = (await request.json().catch(() => ({}))) as Partial<PublishPolicy>;
    // immutableRelease 已废弃：契约与真实后端都按「只读兼容字段」处理——不要求出现，
    // 出现即拒绝（与真实后端 PUT 端点口径一致），否则前端按契约发来的请求会被误判为缺字段。
    if (body.immutableRelease !== undefined) {
      return err("immutable_release_moved", "不可变 Release 请在仓库配置中更新", 400);
    }
    if (
      typeof body.webLoginDisabled !== "boolean" ||
      !Array.isArray(body.allowedPrefixes) ||
      typeof body.maxAssetsHour !== "number" ||
      typeof body.maxBytesDay !== "number" ||
      typeof body.maxFileBytes !== "number"
    ) {
      return err("bad_request", "发布策略字段不完整", 400);
    }
    const policy = store.setPublishPolicy(Number(params.id), String(params.repo), {
      webLoginDisabled: body.webLoginDisabled,
      allowedPrefixes: body.allowedPrefixes.filter(
        (value): value is string => typeof value === "string",
      ),
      maxAssetsHour: body.maxAssetsHour,
      maxBytesDay: body.maxBytesDay,
      maxFileBytes: body.maxFileBytes,
    });
    return policy ? HttpResponse.json(policy) : err("not_found", "用户或 Hosted 仓库不存在", 404);
  }),

  // 批量应用发布策略。与真实后端同源：先对全部仓库做统一预校验，任一仓库不存在或
  // 不是 hosted 即整体拒绝（4xx，消息点名仓库）；否则逐仓库落库并返回逐仓库结果。
  http.put("*/api/v1/users/:id/publish-policies", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) return denied;
    const body = (await request.json().catch(() => ({}))) as Partial<PublishPolicy> & {
      repositories?: unknown;
    };
    if (!Array.isArray(body.repositories) || body.repositories.length === 0) {
      return err("bad_request", "至少选择一个仓库", 400);
    }
    // immutableRelease 已废弃：契约与真实后端都按「只读兼容字段」处理——不要求出现，
    // 出现即拒绝（与真实后端 PUT 端点口径一致），否则前端按契约发来的请求会被误判为缺字段。
    if (body.immutableRelease !== undefined) {
      return err("immutable_release_moved", "不可变 Release 请在仓库配置中更新", 400);
    }
    if (
      typeof body.webLoginDisabled !== "boolean" ||
      !Array.isArray(body.allowedPrefixes) ||
      typeof body.maxAssetsHour !== "number" ||
      typeof body.maxBytesDay !== "number" ||
      typeof body.maxFileBytes !== "number"
    ) {
      return err("bad_request", "发布策略字段不完整", 400);
    }
    const repositories = body.repositories.filter(
      (value): value is string => typeof value === "string",
    );
    if (repositories.length === 0) {
      return err("bad_request", "至少选择一个仓库", 400);
    }
    const results = store.setPublishPolicies(Number(params.id), repositories, {
      webLoginDisabled: body.webLoginDisabled,
      allowedPrefixes: body.allowedPrefixes.filter(
        (value): value is string => typeof value === "string",
      ),
      maxAssetsHour: body.maxAssetsHour,
      maxBytesDay: body.maxBytesDay,
      maxFileBytes: body.maxFileBytes,
    });
    if (!results) {
      return err("not_found", "用户不存在", 404);
    }
    if (results.missing) {
      return err("not_found", `仓库 ${results.missing}：仓库不存在`, 404);
    }
    if (results.notHosted) {
      return err(
        "validation_error",
        `仓库 ${results.notHosted}：不是 Hosted 仓库，无法配置发布策略`,
        400,
      );
    }
    return HttpResponse.json({ results: results.results });
  }),

  // —— 用户组：八个端点均仅管理员可用 ——
  http.get("*/api/v1/user-groups", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const url = new URL(request.url);
    return HttpResponse.json(
      store.listUserGroups(intParam(url, "page", 1), intParam(url, "page_size", 20)),
    );
  }),

  http.post("*/api/v1/user-groups", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as CreateUserGroupBody;
    if (!body.name || !body.name.trim()) {
      return err("bad_request", "组名必填", 400);
    }
    const group = store.createUserGroup(body.name.trim(), body.description ?? "");
    return group ? HttpResponse.json(group, { status: 201 }) : err("conflict", "组名已存在", 409);
  }),

  http.get("*/api/v1/user-groups/:id", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const group = store.findUserGroup(Number(params.id));
    return group ? HttpResponse.json(group) : err("not_found", "用户组不存在", 404);
  }),

  http.patch("*/api/v1/user-groups/:id", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as UpdateUserGroupBody;
    // 空串表示「不改该字段」；改名为已存在的组名由 store 返回 null（转 409）。
    const group = store.updateUserGroup(Number(params.id), {
      name: body.name ?? "",
      description: body.description ?? "",
    });
    return group ? HttpResponse.json(group) : err("conflict", "组名已存在或用户组不存在", 409);
  }),

  http.delete("*/api/v1/user-groups/:id", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    return store.deleteUserGroup(Number(params.id))
      ? new HttpResponse(null, { status: 204 })
      : err("not_found", "用户组不存在", 404);
  }),

  http.get("*/api/v1/user-groups/:id/members", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    if (!store.findUserGroup(Number(params.id))) {
      return err("not_found", "用户组不存在", 404);
    }
    return HttpResponse.json(store.listUserGroupMembers(Number(params.id)));
  }),

  http.post("*/api/v1/user-groups/:id/members", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as AddUserGroupMemberBody;
    if (typeof body.userId !== "number") {
      return err("bad_request", "用户 ID 必填", 400);
    }
    const member = store.addUserGroupMember(Number(params.id), body.userId);
    return member
      ? HttpResponse.json(member, { status: 201 })
      : err("conflict", "用户不存在或已在该组内", 409);
  }),

  http.delete("*/api/v1/user-groups/:id/members/:userId", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    return store.removeUserGroupMember(Number(params.id), Number(params.userId))
      ? new HttpResponse(null, { status: 204 })
      : err("not_found", "成员不存在", 404);
  }),

  // —— API Token ——
  http.get("*/api/v1/tokens", ({ request }) => {
    const denied = unauthorized(request);
    if (denied) {
      return denied;
    }
    return HttpResponse.json(
      isEmptyScenario(request) ? { items: [] } : store.listTokens(mockUserId(request)!),
    );
  }),

  http.post("*/api/v1/tokens", async ({ request }) => {
    const denied = unauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as {
      name?: string;
      expiresDays?: number;
    };
    if (!body.name) {
      return err("bad_request", "令牌名称必填", 400);
    }
    return HttpResponse.json(store.createToken(mockUserId(request)!, body.name, body.expiresDays), {
      status: 201,
    });
  }),

  http.delete("*/api/v1/tokens/:id", ({ request, params }) => {
    const denied = unauthorized(request);
    if (denied) {
      return denied;
    }
    return store.deleteToken(Number(params.id), mockUserId(request)!)
      ? new HttpResponse(null, { status: 204 })
      : err("not_found", "令牌不存在", 404);
  }),

  // —— 仓库 ——
  // 匿名（无 Bearer）也可列仓库——开关开时返回匿名可读集合，关时 401。
  http.get("*/api/v1/repositories", ({ request }) => {
    const url = new URL(request.url);
    const page = intParam(url, "page", 1);
    const pageSize = intParam(url, "page_size", 20);
    // 数据量档位由 store 自己物化（`store.reconcileVolumeRepositories`：模块加载 + 档位变更时
    // 各对账一次），这里不再需要放大列表——克隆仓库是 store 里真实存在的条目，列表与按名查询
    // 看到的是同一份数据。
    const userId = mockUserId(request);
    if (userId === undefined) {
      if (request.headers.has("Authorization") || !store.anonymousAccess()) {
        return err("unauthorized", "未认证", 401);
      }
      if (isEmptyScenario(request)) {
        return HttpResponse.json({ items: [], total: 0 });
      }
      return HttpResponse.json(store.listAnonymousRepositories(page, pageSize));
    }
    if (isEmptyScenario(request)) {
      return HttpResponse.json({ items: [], total: 0 });
    }
    // 先取全量再排序分页（sort/order 参数生效，表头排序与排序下拉共用）。
    const source =
      userId === MOCK_ADMIN_ID
        ? store.listRepositories(1, 100_000).items
        : store.listAccessibleRepositories(userId, 1, 100_000).items;
    // 列表出口同样要补 outboundProxyName：真实后端在列表里按 NameMap() 批量补全，
    // 只在 create/update 装饰会让 mock 下「绑定代理名称」在列表/详情页始终缺失。
    // 必须在排序前装饰——sortRepoItems 接受的是精简的 RepoLike。
    const sorted = sortRepoItems(
      source.map(decorateRepoOutboundProxyName),
      url.searchParams.get("sort"),
      url.searchParams.get("order") === "desc",
    );
    const start = (page - 1) * pageSize;
    return HttpResponse.json({
      items: sorted.slice(start, start + pageSize),
      total: sorted.length,
    });
  }),

  // 公开仓库列表（侧边栏公开导航；开关关时与真实端点一致返回 401）。
  // 响应携带 pinnedNames（全局置顶且匿名可读的仓库名），使公开页也能展示置顶。
  http.get("*/api/v1/public/repositories", ({ request }) => {
    if (!store.anonymousAccess()) {
      return err("unauthorized", "匿名访问已关闭", 401);
    }
    if (isEmptyScenario(request)) {
      return HttpResponse.json({ items: [], total: 0, pinnedNames: [] });
    }
    // 档位克隆同样是真实仓库，公开导航与登录态列表口径一致。
    return HttpResponse.json({
      ...store.listAnonymousRepositories(1, 100),
      pinnedNames: store.globalPinnedNames(),
    });
  }),

  // —— 置顶仓库（用户级 + 全局兜底，迁移 0043）——

  // 当前用户的置顶：登录用户读自己的；匿名回退全局置顶（与后端一致）。
  http.get("*/api/v1/me/pinned-repositories", ({ request }) => {
    const userId = mockUserId(request);
    return HttpResponse.json(store.pinnedResponse(userId ?? null));
  }),

  // 覆盖式写入当前用户的置顶，仅登录用户（匿名 401——匿名没有归属主体）。
  http.put("*/api/v1/me/pinned-repositories", async ({ request }) => {
    const denied = unauthorized(request);
    if (denied) {
      return denied;
    }
    const userId = mockUserId(request);
    if (userId === undefined) {
      return err("unauthorized", "未认证", 401);
    }
    const body = (await request.json().catch(() => ({}))) as { repositoryIds?: number[] };
    if (!Array.isArray(body.repositoryIds)) {
      return err("bad_request", "repositoryIds 必填", 400);
    }
    const saved = store.setPinned(userId, body.repositoryIds);
    if (saved === null) {
      return err("not_found", "资源不存在", 404);
    }
    return HttpResponse.json(store.pinnedResponse(userId));
  }),

  // 全局置顶：读（admin）、覆盖写（admin）。
  http.get(
    "*/api/v1/settings/pinned-repositories",
    ({ request }) => adminUnauthorized(request) ?? HttpResponse.json(store.pinnedResponse(null)),
  ),

  http.put("*/api/v1/settings/pinned-repositories", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as { repositoryIds?: number[] };
    if (!Array.isArray(body.repositoryIds)) {
      return err("bad_request", "repositoryIds 必填", 400);
    }
    const saved = store.setPinned(null, body.repositoryIds);
    if (saved === null) {
      return err("not_found", "资源不存在", 404);
    }
    return HttpResponse.json(store.pinnedResponse(null));
  }),

  // —— 匿名访问全局开关（admin）——
  http.get(
    "*/api/v1/settings/anonymous-access",
    ({ request }) =>
      adminUnauthorized(request) ?? HttpResponse.json({ enabled: store.anonymousAccess() }),
  ),

  http.put("*/api/v1/settings/anonymous-access", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as { enabled?: boolean };
    if (typeof body.enabled !== "boolean") {
      return err("bad_request", "enabled 必填", 400);
    }
    return HttpResponse.json({ enabled: store.setAnonymousAccess(body.enabled) });
  }),

  // 实例基础设置：供开发态设置页完整预览，敏感部署配置不在此返回。
  http.get("*/api/v1/settings", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const base = isEmptyScenario(request)
      ? { ...store.settings(), anonymousAccess: false, publicUrl: "" }
      : store.settings();
    // 后端会回显「数值 + 单位」与人类表达，界面据此回填两个控件。
    // devmock 必须同口径返回，否则前端拿不到 value/unit，只能退回"按秒显示"。
    const parts = mockDurationToParts(base.backupAutoInterval);
    return HttpResponse.json({
      ...base,
      // mihomo 路径配置（实例级）：mock 的 store.settings() 里没有这个字段，
      // 这里单独回显本文件保存的值。不回显的话，保存成功后再打开编辑弹窗会回填空值，
      // 看起来像「保存没生效」（前端现在用配置值而不是生效路径回填，会直接暴露这一点）。
      mihomoBin: mockMihomoBin,
      // devmock 模拟「部署者已显式开启 API 配置」的实例：保持开发态编辑入口可用。
      // 需要验证禁用态的场景应在测试里直接控制该字段，而不是把 mock 写死成关闭。
      mihomoBinEditable: true,
      backupAutoIntervalExpr: mockFormatDurationHuman(base.backupAutoInterval),
      backupAutoIntervalValue: parts.value,
      backupAutoIntervalUnit: parts.unit,
      // 最近一次成功备份包的大小，供界面估算容量占用。
      backupLatestPackageBytes:
        mockBackups.find((b) => b.status === "done" && (b.sizeBytes ?? 0) > 0)?.sizeBytes ?? 0,
    });
  }),

  // 设置变更历史（非契约端点，见 GET /api/v1/settings/history）。
  // 注册在 PUT /settings 之前：MSW 按注册顺序匹配，放在前面可避免
  // 后续加入通配 handler 时把 `/settings/history` 误捕获成设置读写。
  http.get("*/api/v1/settings/history", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const url = new URL(request.url);
    const key = url.searchParams.get("key") ?? "";
    const limit = Number(url.searchParams.get("limit") ?? "20") || 20;
    if (!key) {
      return HttpResponse.json({ error: "缺少 key 参数" }, { status: 400 });
    }
    return HttpResponse.json({
      key,
      entries: (mockSettingHistory[key] ?? []).slice(0, Math.min(limit, 100)),
    });
  }),

  http.put("*/api/v1/settings", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as {
      anonymousAccess?: boolean;
      publicUrl?: string;
      upstreamTimeout?: number;
      allowedHosts?: string[];
      originTokenEnabled?: boolean;
      originTokenHeader?: string;
      originTokenValue?: string;
      backupAutoInterval?: number;
      backupKeepLast?: number;
      backupRetentionDays?: number;
      // 间隔的人类表达（"5m"/"2h"/"1d"…），优先级高于秒字段。
      backupAutoIntervalExpr?: string;
      // 受管 mihomo 可执行文件路径（实例级，与代理池无关；空串 = 回到自动探测）。
      mihomoBin?: string;
      // 运行期策略与发布准入配额（逐项保存时每次只带一个键）。
      blobGcInterval?: number;
      storageCleanupInterval?: number;
      backupOrphanCleanupInterval?: number;
      trashGcInterval?: number;
      upstreamProbeInterval?: number;
      backupOrphanGraceHours?: number;
      storageMetadataRetentionDays?: number;
      storageTempMaxAgeHours?: number;
      trashRetentionDays?: number;
      trashMaxBytes?: number;
      autoBlockBaseSeconds?: number;
      searchTimeoutSeconds?: number;
      capacityCacheTtlSeconds?: number;
      admissionRepoPendingCount?: number;
      admissionTotalPendingCount?: number;
    };
    const current = store.settings();
    // mihomo 路径由本文件独立保存（mock 的 store.settings() 没有该字段）。
    // 用 typeof 判断而不是真值：空串是合法值（= 回到自动探测），`body.mihomoBin || ...`
    // 会把用户的「清空」操作吞掉。
    if (typeof body.mihomoBin === "string") {
      mockMihomoBin = body.mihomoBin.trim();
    }
    // 表达式优先：与后端 resolveBackupAutoInterval 的口径一致。
    const nextInterval = (() => {
      if (typeof body.backupAutoIntervalExpr === "string") {
        const parsed = parseMockDurationExpression(body.backupAutoIntervalExpr);
        if (parsed !== null) return parsed;
      }
      return typeof body.backupAutoInterval === "number"
        ? body.backupAutoInterval
        : current.backupAutoInterval;
    })();
    const updated = store.updateSettings({
      anonymousAccess:
        typeof body.anonymousAccess === "boolean" ? body.anonymousAccess : current.anonymousAccess,
      publicUrl: typeof body.publicUrl === "string" ? body.publicUrl : current.publicUrl,
      upstreamTimeout:
        typeof body.upstreamTimeout === "number" ? body.upstreamTimeout : current.upstreamTimeout,
      allowedHosts: Array.isArray(body.allowedHosts)
        ? body.allowedHosts.map((item) => String(item).trim()).filter(Boolean)
        : current.allowedHosts,
      originTokenEnabled:
        typeof body.originTokenEnabled === "boolean"
          ? body.originTokenEnabled
          : current.originTokenEnabled,
      originTokenHeader:
        typeof body.originTokenHeader === "string"
          ? body.originTokenHeader
          : current.originTokenHeader,
      originTokenValue:
        typeof body.originTokenValue === "string"
          ? body.originTokenValue
          : current.originTokenValue,
      // 三项都按 `typeof === "number"` 判断而非真值判断——0 是合法取值
      // （关闭 / 不限制），用 `body.x || current.x` 会把 0 悄悄吞回存量值。
      backupAutoInterval: nextInterval,
      backupKeepLast:
        typeof body.backupKeepLast === "number" ? body.backupKeepLast : current.backupKeepLast,
      backupRetentionDays:
        typeof body.backupRetentionDays === "number"
          ? body.backupRetentionDays
          : current.backupRetentionDays,
      // 运行期策略与发布准入配额同口径：用 `typeof === "number"` 而非真值判断，
      // 否则 0（禁用作业 / 不限制）会被当成"没传"而悄悄保留旧值。
      blobGcInterval: num(body.blobGcInterval, current.blobGcInterval),
      storageCleanupInterval: num(body.storageCleanupInterval, current.storageCleanupInterval),
      backupOrphanCleanupInterval: num(
        body.backupOrphanCleanupInterval,
        current.backupOrphanCleanupInterval,
      ),
      trashGcInterval: num(body.trashGcInterval, current.trashGcInterval),
      upstreamProbeInterval: num(body.upstreamProbeInterval, current.upstreamProbeInterval),
      backupOrphanGraceHours: num(body.backupOrphanGraceHours, current.backupOrphanGraceHours),
      storageMetadataRetentionDays: num(
        body.storageMetadataRetentionDays,
        current.storageMetadataRetentionDays,
      ),
      storageTempMaxAgeHours: num(body.storageTempMaxAgeHours, current.storageTempMaxAgeHours),
      trashRetentionDays: num(body.trashRetentionDays, current.trashRetentionDays),
      trashMaxBytes: num(body.trashMaxBytes, current.trashMaxBytes),
      autoBlockBaseSeconds: num(body.autoBlockBaseSeconds, current.autoBlockBaseSeconds),
      searchTimeoutSeconds: num(body.searchTimeoutSeconds, current.searchTimeoutSeconds),
      capacityCacheTtlSeconds: num(body.capacityCacheTtlSeconds, current.capacityCacheTtlSeconds),
      admissionRepoPendingCount: num(
        body.admissionRepoPendingCount,
        current.admissionRepoPendingCount,
      ),
      admissionTotalPendingCount: num(
        body.admissionTotalPendingCount,
        current.admissionTotalPendingCount,
      ),
    });
    // 响应里带上 mihomoBin，与 GET /settings 同口径：前端保存后会重拉并据此回填。
    return HttpResponse.json({ ...updated, mihomoBin: mockMihomoBin });
  }),

  // 当前节点统一审计观测。旧 /audit-logs 仍保留在下方兼容既有页面。
  http.get("*/api/v1/observability/audit/summary", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) return denied;
    const query = auditQuery(new URL(request.url));
    return query
      ? HttpResponse.json(
          isEmptyScenario(request)
            ? observabilityStore.emptySummary(query)
            : observabilityStore.summary(query),
        )
      : err("bad_request", "审计筛选条件或时间范围无效", 400);
  }),

  http.get("*/api/v1/observability/audit/events", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) return denied;
    const url = new URL(request.url);
    const query = auditQuery(url);
    const page = auditPage(url, "audit-cursor-");
    if (!query || !page) return err("bad_request", "审计筛选条件或分页参数无效", 400);
    const snapshot = url.searchParams.get("snapshot") ?? undefined;
    const result = isEmptyScenario(request)
      ? observabilityStore.emptyEvents(query, snapshot)
      : observabilityStore.events(query, snapshot, page.offset, page.limit);
    return result === "stale"
      ? err("attention_stale", "审计快照与当前筛选条件不匹配", 409)
      : HttpResponse.json(result);
  }),

  http.get("*/api/v1/observability/audit/attentions", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) return denied;
    const url = new URL(request.url);
    const query = auditQuery(url);
    const page = auditPage(url, "audit-attention-cursor-");
    if (!query || !page) return err("bad_request", "审计筛选条件或分页参数无效", 400);
    const snapshot = url.searchParams.get("snapshot") ?? undefined;
    const result = isEmptyScenario(request)
      ? observabilityStore.attentions(query, snapshot, 0, page.limit)
      : observabilityStore.attentions(query, snapshot, page.offset, page.limit);
    return result === "stale"
      ? err("attention_stale", "审计快照与当前筛选条件不匹配", 409)
      : HttpResponse.json(result);
  }),

  http.get("*/api/v1/observability/audit/events/:eventId", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) return denied;
    const eventId = String(params.eventId ?? "");
    const result = observabilityStore.eventDetail(eventId);
    return result ? HttpResponse.json(result) : err("not_found", "审计事件不存在", 404);
  }),

  http.get("*/api/v1/observability/audit/attention/:attentionId", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) return denied;
    const page = auditPage(new URL(request.url), "attention-cursor-");
    if (!page) return err("bad_request", "审计分页参数无效", 400);
    if (isEmptyScenario(request)) return err("not_found", "风险关注批次不存在", 404);
    const result = observabilityStore.attention(
      String(params.attentionId ?? ""),
      page.offset,
      page.limit,
    );
    if (result === "stale") return err("attention_stale", "风险关注批次快照不可重建", 409);
    return result ? HttpResponse.json(result) : err("not_found", "风险关注批次不存在", 404);
  }),

  http.put("*/api/v1/observability/audit/attention-acknowledgements", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) return denied;
    const body = (await request.json().catch(() => ({}))) as { attentionId?: unknown };
    if (typeof body.attentionId !== "string" || body.attentionId.trim() === "") {
      return err("bad_request", "attentionId 必填", 400);
    }
    const actor = acknowledgementActor(request);
    if (!actor) return err("forbidden", "需要管理员权限", 403);
    const result = observabilityStore.acknowledge(body.attentionId, actor);
    return result === "stale"
      ? err("attention_stale", "风险关注批次快照不可重建", 409)
      : HttpResponse.json(result);
  }),

  http.get("*/api/v1/observability/audit/notifications", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) return denied;
    const query = notificationQuery(new URL(request.url));
    if (!query) return err("bad_request", "通知筛选条件或分页参数无效", 400);
    return HttpResponse.json(
      isEmptyScenario(request)
        ? observabilityStore.emptyNotifications(query)
        : observabilityStore.notifications(query),
    );
  }),

  http.get("*/api/v1/observability/dashboard", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) return denied;
    const now = new Date();
    const minute = new Date(now.getTime() - 60_000).toISOString();
    // v0.8.0：上游自动阻止告警样例（与 t1 测试站一致），展示去重面板与阻止窗口。
    const blockedAt = (minutesAgo: number) =>
      new Date(now.getTime() - minutesAgo * 60_000).toISOString();
    const blockedUntil = new Date(now.getTime() + 40 * 60_000).toISOString();
    // 每次请求前移快照序号：让页眉刷新后 KPI 与趋势都有可见变化（此前数值恒定，
    // 刷新完全看不出区别）。序号 0 为确定性基线——测试断言与 resetStore 都依赖它。
    const tick = nextSnapshotTick("dashboard");
    const jitter = (salt: number, amplitude: number) => snapshotJitter(tick, salt, amplitude);
    // 趋势样例：12 个桶（每桶 5 分钟），让趋势图呈真实曲线而非单点。
    // 数据量档位会放大桶数（大档 192 桶），用于验证前端渲染护栏。
    const BUCKETS = 12 * mockVolumeFactor();
    const bucketRange = (i: number) => {
      const end = new Date(now.getTime() - (BUCKETS - 1 - i) * 5 * 60_000);
      const start = new Date(end.getTime() - 5 * 60_000);
      return { from: start.toISOString(), to: end.toISOString() };
    };
    const trendBuckets = Array.from({ length: BUCKETS }, (_, i) => {
      const wave = Math.sin(i / 1.8);
      // 每个桶用独立 salt 抖动，整条曲线形状每次刷新都会变。
      const requestCount = Math.max(6, Math.round(96 + wave * 26 + i * 2) + jitter(100 + i, 7));
      const downloadCount = Math.max(4, Math.round(requestCount * 0.72) + jitter(200 + i, 5));
      const cacheHitCount = Math.round(downloadCount * 0.85);
      return {
        ...bucketRange(i),
        requestCount,
        downloadCount,
        failureCount: Math.max(0, (i % 5 === 3 ? 2 : i % 3 === 0 ? 1 : 0) + jitter(300 + i, 1)),
        cacheHitCount,
        cacheMissCount: Math.max(0, downloadCount - cacheHitCount),
      };
    });
    // 仓库数必须与列表同源：档位放大会把种子物化成更多真实仓库，
    // 写死 9 会让「仪表盘说 9、仓库列表说 144」当场对不上。
    const repositoryTotal = store.listRepositories(1, 1).total;
    const capacityTrendBuckets = Array.from({ length: BUCKETS }, (_, i) => ({
      ...bucketRange(i),
      repositoryCount: repositoryTotal,
      assetCount: 28416 + jitter(400 + i, 260),
      logicalBytes: 86_000_000_000 + i * 620_000_000 + jitter(500 + i, 3_000_000_000),
    }));
    return HttpResponse.json({
      from: new Date(now.getTime() - 86_400_000).toISOString(),
      to: now.toISOString(),
      effectiveBucket: "minute",
      current: {
        from: minute,
        to: now.toISOString(),
        repositoryCount: repositoryTotal,
        assetCount: 28416 + jitter(1, 240),
        logicalBytes: 92771293542 + jitter(2, 6_000_000_000),
      },
      kpi: {
        repositoryCount: repositoryTotal,
        assetCount: 28416 + jitter(1, 240),
        logicalBytes: 92771293542 + jitter(2, 6_000_000_000),
        requestCount: 128 + jitter(3, 22),
        downloadCount: 92 + jitter(4, 16),
        failureCount: Math.max(0, 1 + jitter(5, 2)),
        // 沿用 78/84 的分母口径，只抖分子（幅度远小于 84，不会越界成 >100%）。
        cacheHitRate: (78 + jitter(6, 5)) / 84,
      },
      requestTrend: trendBuckets,
      // 下载累计趋势（与 requestTrend 同桶口径；预览数据取请求趋势的下载分量做基线，
      // 保证「下载 ≤ 请求」的直觉关系，且刷新时随快照序号抖动）。
      downloadTrend: trendBuckets.map((bucket, index) => ({
        from: bucket.from,
        to: bucket.to,
        downloadCount: Math.max(
          0,
          Math.round(bucket.downloadCount * (0.6 + jitter(index + 40, 3) / 20)),
        ),
      })),
      capacityTrend: capacityTrendBuckets,
      alerts: [
        {
          code: "upstream_auto_blocked",
          severity: "warning",
          source: "repository:maven-papermc",
          observedAt: now.toISOString(),
          firstObservedAt: blockedAt(26),
          blockedUntil,
        },
        {
          code: "upstream_auto_blocked",
          severity: "warning",
          source: "repository:maven-central",
          observedAt: now.toISOString(),
          firstObservedAt: blockedAt(51),
          blockedUntil,
        },
        {
          code: "upstream_auto_blocked",
          severity: "warning",
          source: "repository:maven-airgame",
          observedAt: now.toISOString(),
          firstObservedAt: blockedAt(77),
          blockedUntil,
        },
        {
          code: "upstream_auto_blocked",
          severity: "critical",
          source: "repository:docker-hub",
          observedAt: now.toISOString(),
          firstObservedAt: blockedAt(103),
          blockedUntil,
        },
        {
          code: "upstream_auto_blocked",
          severity: "warning",
          source: "repository:pypi-mirror",
          observedAt: now.toISOString(),
          firstObservedAt: blockedAt(132),
          blockedUntil,
        },
      ],
    });
  }),

  http.get("*/api/v1/observability/downloads/by-client", () => {
    // 来源聚合（独立来源口径）。预览数据给固定来源集 + 快照抖动，
    // 便于验证 Top 排名与族分布渲染；真实口径以服务端为准。
    const tick = nextSnapshotTick("download-clients");
    const jitter = (salt: number, amplitude: number) => snapshotJitter(tick, salt, amplitude);
    return HttpResponse.json({
      topIps: [
        { ip: "10.0.0.12", count: 46 + jitter(70, 8) },
        { ip: "10.0.0.31", count: 28 + jitter(71, 6) },
        { ip: "10.0.0.7", count: 19 + jitter(72, 5) },
        { ip: "10.0.1.5", count: 9 + jitter(73, 3) },
      ],
      families: [
        { family: "maven", count: 62 + jitter(74, 9) },
        { family: "gradle", count: 24 + jitter(75, 5) },
        { family: "curl", count: 11 + jitter(76, 3) },
        { family: "npm", count: 6 + jitter(77, 2) },
        { family: "browser", count: 3 + jitter(78, 1) },
      ],
    });
  }),

  http.get("*/api/v1/observability/downloads/trend", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) return denied;
    const url = new URL(request.url);
    const window = downloadTrendWindow(url);
    if (!window) return err("bad_request", "下载趋势时间范围无效", 400);
    const rawGroupBy = url.searchParams.get("groupBy") ?? "family";
    if (rawGroupBy !== "family" && rawGroupBy !== "ip") {
      return err("bad_request", "groupBy 仅支持 family 或 ip", 400);
    }
    const groupBy = rawGroupBy;
    const repo = url.searchParams.get("repo");
    const groups =
      groupBy === "family"
        ? ["maven", "gradle", "docker", "npm", "pip"]
        : ["10.0.2.15", "10.0.2.28", "10.0.3.7", "10.0.4.19", "10.0.5.3"];
    const effectiveBucket = downloadTrendBucket(window);
    const buckets = downloadTrendBuckets(window, effectiveBucket);
    const points: DownloadGroupedTrendResponse["points"] = [];
    if (!isEmptyScenario(request) && (repo === null || store.findRepository(repo))) {
      const repoSalt = repo === null ? 0 : downloadTrendHash(repo) % 7;
      const bases = groupBy === "family" ? [4, 3, 3, 2, 1] : [3, 3, 2, 2, 1];
      for (let bucketIndex = 0; bucketIndex < buckets.length; bucketIndex += 1) {
        const bucket = buckets[bucketIndex]!;
        for (let groupIndex = 0; groupIndex < groups.length; groupIndex += 1) {
          const wave = Math.sin(bucketIndex / 2.4 + groupIndex * 0.85);
          const count = Math.max(
            0,
            Math.round(
              bases[groupIndex]! +
                wave * 1.6 +
                ((bucketIndex * 7 + groupIndex * 3 + repoSalt) % 3) -
                1,
            ),
          );
          if (count > 0) points.push({ ...bucket, group: groups[groupIndex]!, count });
        }
      }
    }
    // 饼图 totals 必须逐组等于 points 的全窗口求和，并按降序返回，确保饼图与时序总量一致。
    const totals = [
      ...points.reduce((counts, point) => {
        counts.set(point.group, (counts.get(point.group) ?? 0) + point.count);
        return counts;
      }, new Map<string, number>()),
    ]
      .map(([group, count]) => ({ group, count }))
      .sort((left, right) => right.count - left.count || left.group.localeCompare(right.group));
    const response: DownloadGroupedTrendResponse = {
      from: window.from,
      to: window.to,
      effectiveBucket,
      groupBy,
      points,
      totals,
    };
    return HttpResponse.json(response);
  }),

  http.get("*/api/v1/observability/host", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) return denied;
    const now = new Date();
    const minute = new Date(now.getTime() - 60_000).toISOString();
    // 与 dashboard 同源：每次请求前移快照序号，让刷新后 CPU/内存/网络曲线都有可见变化。
    const tick = nextSnapshotTick("host");
    const jitter = (salt: number, amplitude: number) => snapshotJitter(tick, salt, amplitude);
    // 按请求窗口自适应生成 48 个采样桶（桶宽 = 窗口/48），任何档位都有足够样本支撑拖选聚焦。
    const url = new URL(request.url);
    const parsedFrom = Date.parse(url.searchParams.get("from") ?? "");
    const parsedTo = Date.parse(url.searchParams.get("to") ?? "");
    const windowTo = Number.isFinite(parsedTo) ? parsedTo : now.getTime();
    const windowFrom = Number.isFinite(parsedFrom)
      ? Math.min(parsedFrom, windowTo - 3_600_000)
      : windowTo - 86_400_000;
    const span = Math.max(windowTo - windowFrom, 3_600_000);
    // 选定网卡（interface 参数）：省略时速率与总量按全部非回环网卡聚合；指定时只按该网卡。
    const requestedInterface = url.searchParams.get("interface");
    const SAMPLES = 48 * mockVolumeFactor();
    const step = span / SAMPLES;
    const samples: components["schemas"]["HostMetricPoint"][] = Array.from(
      { length: SAMPLES },
      (_, i) => {
        const end = new Date(windowFrom + step * (i + 1));
        const start = new Date(end.getTime() - step);
        const wave = Math.sin(i / 3.2);
        const drift = Math.sin(i / 11);
        // 采样序号取模 48：数据量档位会放大桶数（大档 768），若不取模，
        // 单调递减的内存 / 磁盘序列会穿过 0 变成负数，曲线形状也不对。
        const slot = i % 48;
        // 容量字段与后端同口径：已用 = 同一采样点 total − available（前端只展示不复算）。
        // 桶序取模 48 使 available 呈锯齿，已用随 slot 单调上升后再回落，与既有曲线一致。
        const memoryTotal = 17179869184;
        const memoryAvailable =
          6871947673 - slot * 1024 * 1024 * 37 + jitter(100 + slot, 120 * 1024 * 1024);
        const diskTotal = 1073741824000; // 数据目录所在卷固定 1 TiB
        const diskAvailable =
          536870912000 - slot * 1024 * 1024 * 173 + jitter(200 + slot, 400 * 1024 * 1024);
        // 逐网卡累计总量 = 基数 + 常量速率 × 累计时长，不加抖动：保证总量随采样单调不减，
        // 与后端「自网卡启动以来的累计计数」一致。速率仍带抖动，让曲线有可见变化。
        const elapsedSeconds = (step * (i + 1)) / 1000;
        const interfaces = MOCK_HOST_INTERFACES.map((iface, interfaceIndex) => {
          const shape = 1 + 0.4 * Math.sin(i / 3.2 + interfaceIndex);
          return {
            name: iface.name,
            receiveBytesTotal: iface.receiveBase + Math.round(iface.receiveRate * elapsedSeconds),
            transmitBytesTotal:
              iface.transmitBase + Math.round(iface.transmitRate * elapsedSeconds),
            receiveBytesPerSecond: Math.max(
              0,
              Math.round(iface.receiveRate * shape) + jitter(300 + interfaceIndex * 20 + slot, 900),
            ),
            transmitBytesPerSecond: Math.max(
              0,
              Math.round(iface.transmitRate * shape) +
                jitter(400 + interfaceIndex * 20 + slot, 500),
            ),
          };
        });
        // 全部网卡聚合 = 各网卡求和（与后端 host_metric_minute 的聚合口径一致）。
        const aggregate = interfaces.reduce(
          (total, item) => ({
            receiveBytesPerSecond: total.receiveBytesPerSecond + item.receiveBytesPerSecond,
            transmitBytesPerSecond: total.transmitBytesPerSecond + item.transmitBytesPerSecond,
            receiveBytesTotal: total.receiveBytesTotal + item.receiveBytesTotal,
            transmitBytesTotal: total.transmitBytesTotal + item.transmitBytesTotal,
          }),
          {
            receiveBytesPerSecond: 0,
            transmitBytesPerSecond: 0,
            receiveBytesTotal: 0,
            transmitBytesTotal: 0,
          },
        );
        const selected = requestedInterface
          ? interfaces.find((item) => item.name === requestedInterface)
          : undefined;
        // 指定网卡时速率与总量都按该网卡；未知网卡不留假 0，整组置 null。
        const network = requestedInterface
          ? {
              receiveBytesPerSecond: selected?.receiveBytesPerSecond ?? null,
              transmitBytesPerSecond: selected?.transmitBytesPerSecond ?? null,
              receiveBytesTotal: selected?.receiveBytesTotal ?? null,
              transmitBytesTotal: selected?.transmitBytesTotal ?? null,
            }
          : aggregate;
        return {
          from: start.toISOString(),
          to: end.toISOString(),
          hostState: { state: "ok" },
          networkState: { state: "ok" },
          processState: { state: "ok" },
          readinessState: { state: "ok" },
          cpuPercent:
            Math.round(
              Math.max(5, Math.min(95, 42 + wave * 14 + drift * 10 + jitter(10 + slot, 6))) * 10,
            ) / 10,
          memoryTotalBytes: memoryTotal,
          memoryAvailableBytes: memoryAvailable,
          memoryUsedBytes: memoryTotal - memoryAvailable,
          diskTotalBytes: diskTotal,
          diskAvailableBytes: diskAvailable,
          diskUsedBytes: diskTotal - diskAvailable,
          networkReceiveBytesPerSecond: network.receiveBytesPerSecond,
          networkTransmitBytesPerSecond: network.transmitBytesPerSecond,
          networkReceiveBytesTotal: network.receiveBytesTotal,
          networkTransmitBytesTotal: network.transmitBytesTotal,
          processRssBytes: 67108864 + slot * 1024 * 512 + jitter(500 + slot, 3 * 1024 * 1024),
          processCpuPercent:
            Math.round(
              Math.max(0, 1.2 + wave * 0.5 + drift * 0.8 + jitter(600 + slot, 0.4)) * 100,
            ) / 100,
          // 进程运行时长（挂钟口径，仅本进程）：随桶时间单调增长，序列起点为 1 小时。
          processUptimeSeconds: Math.max(60, Math.round(((i + 1) * step) / 1000) + 3600),
          goroutineCount: Math.max(1, 37 + (slot % 4) + jitter(700 + slot, 3)),
        };
      },
    );
    const latest = samples[SAMPLES - 1];
    // 可用网卡列表与各网卡累计总量取窗口末端：选择器需要**全部**网卡，故不受 interface 过滤影响。
    const lastElapsedSeconds = (step * SAMPLES) / 1000;
    const response: components["schemas"]["HostMonitoring"] = {
      hostState: "healthy",
      latestSampleAt: minute,
      effectiveBucket: "minute",
      latest,
      samples,
      networkInterfaces: MOCK_HOST_INTERFACES.map((iface) => ({
        name: iface.name,
        receiveBytesTotal: iface.receiveBase + Math.round(iface.receiveRate * lastElapsedSeconds),
        transmitBytesTotal:
          iface.transmitBase + Math.round(iface.transmitRate * lastElapsedSeconds),
      })),
    };
    return HttpResponse.json(response);
  }),

  // 管理审计日志（非 OpenAPI 端点，仅管理员可读）。
  http.get("*/api/v1/audit-logs", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    if (isEmptyScenario(request)) {
      return HttpResponse.json({ items: [], total: 0 });
    }
    const url = new URL(request.url);
    const limitParam = integerQuery(url, "limit");
    const offsetParam = integerQuery(url, "offset");
    if (limitParam.invalid || offsetParam.invalid) {
      return err("bad_request", "limit、offset 须为整数", 400);
    }
    const { items } = mockAuditLogList();
    const from = url.searchParams.get("from");
    const to = url.searchParams.get("to");
    const filtered = items.filter(
      (item) =>
        (!url.searchParams.get("actor") || item.actor === url.searchParams.get("actor")) &&
        (!url.searchParams.get("userId") ||
          String(item.userId ?? "") === url.searchParams.get("userId")) &&
        (!url.searchParams.get("authSource") ||
          item.authSource === url.searchParams.get("authSource")) &&
        (!url.searchParams.get("tokenId") ||
          String(item.tokenId ?? "") === url.searchParams.get("tokenId")) &&
        (!url.searchParams.get("action") || item.action === url.searchParams.get("action")) &&
        (!url.searchParams.get("repo") || item.repo === url.searchParams.get("repo")) &&
        (!url.searchParams.get("result") || item.result === url.searchParams.get("result")) &&
        (!url.searchParams.get("ip") || item.ip === url.searchParams.get("ip")) &&
        (!from || item.ts >= from) &&
        (!to || item.ts <= to),
    );
    const requestedLimit = limitParam.value ?? 50;
    const limit = requestedLimit > 0 && requestedLimit <= 200 ? requestedLimit : 50;
    const requestedOffset = offsetParam.value ?? 0;
    const offset = requestedOffset >= 0 ? requestedOffset : 0;
    // 不做档位放大：该端点当前**无前端消费者**（审计中心走 observability 端点），
    // 而"只在响应里放大"会产出与种子共享 eventId 的克隆（`scaleList` 只偏移数值 id），
    // 一旦被接线就是「按 id 钻取命中另一条事件」的陷阱。域放大统一走 store 物化。
    return HttpResponse.json({
      items: filtered.slice(offset, offset + limit),
      total: filtered.length,
    });
  }),

  http.post("*/api/v1/repositories", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as CreateRepoBody;
    if (!body.name || !body.format || !body.type) {
      return err("bad_request", "名称 / 格式 / 类型必填", 400);
    }
    // 与真实后端 validateConfig 对齐：创建路径不接受 -1（继承是更新独有的语义），
    // 且代理绑定须存在、启用，hosted/group 不得携带代理与 TTL（#3 / #B5-8）。
    const proxyInvalid = validateRepoOutboundProxy(body.type, body.outboundProxyId);
    if (proxyInvalid) {
      return proxyInvalid;
    }
    const ttlInvalid = validateRepoNegativeCacheTtl(body.type, body.negativeCacheTtlSeconds, false);
    if (ttlInvalid) {
      return ttlInvalid;
    }
    const repo = store.createRepository({
      name: body.name,
      format: body.format,
      type: body.type,
      visibility: body.visibility,
      description: body.description,
      remoteUrl: body.remoteUrl,
      members: body.members,
      aliases: body.aliases,
      quotaBytes: body.quotaBytes,
      quotaAssets: body.quotaAssets,
      cacheRetentionDays: body.cacheRetentionDays,
      outboundProxyId: body.outboundProxyId,
      negativeCacheTtlSeconds: body.negativeCacheTtlSeconds,
    });
    if (!repo) {
      return err("conflict", "仓库名已存在", 409);
    }
    return HttpResponse.json(decorateRepoOutboundProxyName(repo), { status: 201 });
  }),

  // 开发态返回当前实例启动时启用的格式。
  http.get("*/api/v1/formats/enabled", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    return HttpResponse.json({ formats: ["raw", "maven", "npm"] });
  }),

  http.patch("*/api/v1/repositories/:name", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as {
      visibility?: Repository["visibility"];
      description?: string;
      remoteUrl?: string;
      outboundProxyId?: number;
      negativeCacheTtlSeconds?: number;
      members?: string[];
      aliases?: string[];
      /** 存储配额局部补丁（缺省 = 不修改，0 = 改为不限）。 */
      quotaBytes?: number;
      quotaAssets?: number;
      /** 代理缓存保留天数局部补丁（缺省 = 不修改，0 = 关闭）。 */
      cacheRetentionDays?: number;
    };
    // 类型从既有仓库读取：代理绑定与 TTL 的合法性都取决于仓库类型。
    const existing = store.findRepository(String(params.name));
    if (!existing) {
      return err("not_found", "仓库不存在", 404);
    }
    const proxyInvalid = validateRepoOutboundProxy(existing.type, body.outboundProxyId);
    if (proxyInvalid) {
      return proxyInvalid;
    }
    // 更新路径允许 -1（恢复继承），这是 proxy 独有的哨兵值（#B5-8）。
    const ttlInvalid = validateRepoNegativeCacheTtl(
      existing.type,
      body.negativeCacheTtlSeconds,
      true,
    );
    if (ttlInvalid) {
      return ttlInvalid;
    }
    const repo = store.updateRepository(String(params.name), body);
    return repo
      ? HttpResponse.json(decorateRepoOutboundProxyName(repo))
      : err("not_found", "仓库不存在", 404);
  }),

  // 仓库重命名（仅管理员）：旧名自动转为别名，仍可通过旧名解析到该仓库。
  http.post("*/api/v1/repositories/:name/rename", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as { newName?: string };
    if (!body.newName || !body.newName.trim()) {
      return err("bad_request", "新名称不能为空", 400);
    }
    const result = store.renameRepository(String(params.name), body.newName.trim());
    if (result === null) {
      return err("not_found", "仓库不存在", 404);
    }
    if (result === "conflict") {
      return err("conflict", "名称已被占用", 409);
    }
    return HttpResponse.json(result);
  }),

  http.delete("*/api/v1/repositories/:name", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    return store.deleteRepository(String(params.name))
      ? new HttpResponse(null, { status: 204 })
      : err("not_found", "仓库不存在", 404);
  }),

  http.post("*/api/v1/repositories/:name/cleanup", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const deleted = store.cleanupEmptyMavenArtifacts(String(params.name));
    if (deleted === null) {
      return err("not_found", "仓库不存在", 404);
    }
    if (deleted === "conflict") {
      return err("bad_request", "仅 Maven hosted 仓库可清理", 400);
    }
    return HttpResponse.json({ deleted });
  }),

  // —— Maven 版本清理与包名批量清理（仅管理员）——
  //
  // 三个端点此前全部缺失，导致「Maven 版本清理」「Maven 包清理」两个 Tab 在本地
  // 一点就报错，无法验收。仓库类型校验严格对齐后端：非 Maven hosted 一律 409
  // `repository_not_writable`（不是 400，也不是静默通过）——version 清理与包搜索
  // 都只对 hosted 有意义，proxy/group 在本地若"看起来可用"，线上才发现不能删。
  http.get("*/api/v1/repositories/:name/maven-versions/plan", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const repo = store.findRepository(String(params.name));
    if (!repo) {
      return err("not_found", "仓库不存在", 404);
    }
    if (repo.format !== "maven" || repo.type !== "hosted") {
      return err("repository_not_writable", "仅 Maven hosted 仓库可清理版本", 409);
    }
    const url = new URL(request.url);
    const groupId = url.searchParams.get("groupId") ?? "";
    const artifactId = url.searchParams.get("artifactId") ?? "";
    const version = url.searchParams.get("version") ?? "";
    const buildId = url.searchParams.get("buildId") ?? undefined;
    // 用坐标里的 artifact/version 派生一批看起来像真的文件名，
    // 让「按类别」「SNAPSHOT 历史构建」「逐文件勾选」在本地都有东西可看。
    const dir = `${groupId.replaceAll(".", "/")}/${artifactId}/${version}`;
    const isSnapshot = version.endsWith("-SNAPSHOT");
    const stem = `${artifactId}-${isSnapshot ? (buildId ?? version) : version}`;
    const files = [
      {
        path: `${dir}/${stem}.jar`,
        size: 2_167_993,
        category: "primary" as const,
        ...(buildId ? { buildId } : {}),
      },
      {
        path: `${dir}/${stem}.pom`,
        size: 4_182,
        category: "metadata" as const,
        ...(buildId ? { buildId } : {}),
      },
      {
        path: `${dir}/${stem}-sources.jar`,
        size: 182_331,
        category: "classifier" as const,
        ...(buildId ? { buildId } : {}),
      },
      {
        path: `${dir}/${stem}.jar.sha1`,
        size: 40,
        category: "checksum" as const,
        checksumType: "sha1",
      },
      {
        path: `${dir}/${stem}.jar.md5`,
        size: 32,
        category: "checksum" as const,
        checksumType: "md5",
      },
    ];
    const totalBytes = files.reduce((sum, f) => sum + f.size, 0);
    return HttpResponse.json({
      coordinate: { groupId, artifactId, version, ...(buildId ? { buildId } : {}) },
      repository: String(params.name),
      directory: dir,
      files,
      categories: [
        { category: "primary", fileCount: 1, bytes: 2_167_993 },
        { category: "metadata", fileCount: 1, bytes: 4_182 },
        { category: "classifier", fileCount: 1, bytes: 182_331 },
        { category: "checksum", fileCount: 2, bytes: 72 },
      ],
      snapshotBuilds: isSnapshot
        ? [
            { buildId: "SNAPSHOT", fileCount: 2, bytes: 4_182 },
            { buildId: "20261030.101500-3", fileCount: 3, bytes: 2_350_324 },
          ]
        : [],
      literalSnapshotFiles: isSnapshot ? 2 : 0,
      totalFiles: files.length,
      totalBytes,
      exists: true,
    });
  }),

  http.post("*/api/v1/repositories/:name/maven-versions/trash", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const repo = store.findRepository(String(params.name));
    if (!repo) {
      return err("not_found", "仓库不存在", 404);
    }
    if (repo.format !== "maven" || repo.type !== "hosted") {
      return err("repository_not_writable", "仅 Maven hosted 仓库可清理版本", 409);
    }
    const body = (await request.json().catch(() => null)) as { paths?: unknown } | null;
    const paths = Array.isArray(body?.paths) ? (body.paths as string[]) : [];
    if (paths.length === 0) {
      return err("bad_request", "paths 不能为空", 400);
    }
    // 落进回收站列表：只回成功不落数据，「移入 → 在回收站看到 → 恢复」这条闭环就验不到。
    // 路径里带 *-SNAPSHOT 目录段的按单次快照构建记账，其余按整版本。
    const scope = paths.some((p) => p.includes("-SNAPSHOT/"))
      ? ("snapshot_build" as const)
      : ("whole_version" as const);
    appendAssetTrashEntries(String(params.name), paths, scope);
    return HttpResponse.json({
      operationId: `mock-${Date.now()}`,
      repository: String(params.name),
      trashed: paths.length,
      batches: 1,
      bytes: paths.length * 2_000_000,
      archivePath: `/data/asset-trash/${Date.now()}`,
    });
  }),

  http.get("*/api/v1/repositories/:name/maven-packages/search", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const repo = store.findRepository(String(params.name));
    if (!repo) {
      return err("not_found", "仓库不存在", 404);
    }
    if (repo.format !== "maven" || repo.type !== "hosted") {
      return err("repository_not_writable", "仅 Maven hosted 仓库可按包搜索", 409);
    }
    const url = new URL(request.url);
    // 至少要有 groupId 或 artifactId —— 与后端一致的 400。
    const groupId = url.searchParams.get("groupId") ?? "";
    const artifactId = url.searchParams.get("artifactId") ?? "";
    if (!groupId.trim() && !artifactId.trim()) {
      return err("validation_failed", "至少填写 groupId 或 artifactId", 400);
    }
    const g = groupId || "com.example";
    const a = artifactId || "demo";
    const snapshotOnly = url.searchParams.get("snapshotOnly") === "true";
    const all = [
      { version: "1.18.1", files: 6, bytes: 2_354_506, literal: 0, builds: 0, suspect: false },
      { version: "1.18.0", files: 6, bytes: 2_350_112, literal: 0, builds: 0, suspect: false },
      // 疑似幽灵快照：有字面 SNAPSHOT 文件却没有任何时间戳构建——正是要标红的那种。
      { version: "1.17-SNAPSHOT", files: 2, bytes: 4_182, literal: 2, builds: 0, suspect: true },
      { version: "1.17.0", files: 6, bytes: 2_167_993, literal: 0, builds: 0, suspect: false },
      {
        version: "2.0.0-SNAPSHOT",
        files: 5,
        bytes: 2_352_506,
        literal: 1,
        builds: 3,
        suspect: false,
      },
    ];
    const filtered = snapshotOnly ? all.filter((v) => v.version.includes("SNAPSHOT")) : all;
    const versions = filtered.map((v) => ({
      coordinate: { groupId: g, artifactId: a, version: v.version },
      versionDir: `${g.replaceAll(".", "/")}/${a}/${v.version}`,
      fileCount: v.files,
      bytes: v.bytes,
      updatedAt: "2026-10-30 09:12:00",
      createdAt: "2026-09-01 00:00:00",
      literalSnapshotFiles: v.literal,
      timestampBuilds: v.builds,
      suspect: v.suspect,
    }));
    return HttpResponse.json({
      query: { groupId: g, artifactId: a },
      repository: String(params.name),
      artifactDirs: [`${g.replaceAll(".", "/")}/${a}`],
      versions,
      totalVersions: versions.length,
      matchedBytes: versions.reduce((sum, v) => sum + v.bytes, 0),
      truncated: false,
    });
  }),

  http.post(
    "*/api/v1/repositories/:name/maven-versions/trash-batch",
    async ({ request, params }) => {
      const denied = adminUnauthorized(request);
      if (denied) {
        return denied;
      }
      const repo = store.findRepository(String(params.name));
      if (!repo) {
        return err("not_found", "仓库不存在", 404);
      }
      if (repo.format !== "maven" || repo.type !== "hosted") {
        return err("repository_not_writable", "仅 Maven hosted 仓库可批量清理", 409);
      }
      const body = (await request.json().catch(() => null)) as { versions?: unknown } | null;
      const versions = Array.isArray(body?.versions) ? (body.versions as unknown[]) : [];
      if (versions.length === 0) {
        return err("bad_request", "versions 不能为空", 400);
      }
      // 部分成功是正常结果：留一个失败样本，让"部分完成"的黄色通知在本地可见。
      // 全部成功反而掩盖了这条分支——而它正是批量清理最该被验收的路径。
      const failures =
        versions.length > 1
          ? [
              {
                coordinate: { groupId: "com.example", artifactId: "demo", version: "1.17.0" },
                reason: "该版本已被并发删除",
              },
            ]
          : [];
      // 成功的版本按 plan 同源的文件清单落进回收站；失败坐标不进回收站。
      const failedKeys = new Set(
        failures.map(
          (f) => `${f.coordinate.groupId}:${f.coordinate.artifactId}:${f.coordinate.version}`,
        ),
      );
      for (const raw of versions) {
        const coord = raw as {
          groupId?: string;
          artifactId?: string;
          version?: string;
          buildId?: string;
        };
        const key = `${coord.groupId ?? ""}:${coord.artifactId ?? ""}:${coord.version ?? ""}`;
        if (!coord.groupId || !coord.artifactId || !coord.version || failedKeys.has(key)) {
          continue;
        }
        appendAssetTrashEntries(
          String(params.name),
          mockMavenVersionFilePaths(coord.groupId, coord.artifactId, coord.version, coord.buildId),
          coord.buildId ? "snapshot_build" : "whole_version",
        );
      }
      return HttpResponse.json({
        operationId: `mock-${Date.now()}`,
        trashedVersions: Math.max(0, versions.length - failures.length),
        trashedFiles: (versions.length - failures.length) * 6,
        freedBytes: (versions.length - failures.length) * 2_000_000,
        failures,
      });
    },
  ),

  // 仓库 online/offline 开关（仅管理员；本地运维状态，不参与复制）。
  http.put("*/api/v1/repositories/:name/online", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as { online?: boolean };
    if (typeof body.online !== "boolean") {
      return err("bad_request", "online 必填", 400);
    }
    const repo = store.setOnline(String(params.name), body.online);
    return repo ? HttpResponse.json(repo) : err("not_found", "仓库不存在", 404);
  }),

  // 手动重测仓库上游连接（仅管理员；仅 online 的 proxy 可重测）。
  http.post("*/api/v1/repositories/:name/recheck-connection", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const repo = store.findRepository(String(params.name));
    if (!repo) {
      return err("not_found", "仓库不存在", 404);
    }
    if (repo.type !== "proxy") {
      return err("bad_request", "仅 proxy 仓库可重测连接", 400);
    }
    if (repo.online === false) {
      return err("bad_request", "仓库已离线，请先上线后再重测", 400);
    }
    const status = store.recheckConnection(String(params.name));
    return status ? HttpResponse.json(status) : err("bad_request", "无法重测连接", 400);
  }),

  http.get("*/api/v1/repositories/:name/acl", ({ request, params }) => {
    const denied = repositoryActionUnauthorized(request, String(params.name), "admin");
    if (denied) {
      return denied;
    }
    if (isEmptyScenario(request)) {
      return store.findRepository(String(params.name))
        ? HttpResponse.json({ items: [] })
        : err("not_found", "仓库不存在", 404);
    }
    const items = store.getAcl(String(params.name));
    return items ? HttpResponse.json({ items }) : err("not_found", "仓库不存在", 404);
  }),

  http.put("*/api/v1/repositories/:name/acl", async ({ request, params }) => {
    const denied = repositoryActionUnauthorized(request, String(params.name), "admin");
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as { items?: AclEntry[] };
    if (!Array.isArray(body.items)) {
      return err("bad_request", "items 必填", 400);
    }
    const items = store.setAcl(String(params.name), body.items);
    return items ? HttpResponse.json({ items }) : err("not_found", "仓库不存在", 404);
  }),

  http.get("*/api/v1/repositories/:name/assets", ({ request, params }) => {
    const denied = repositoryReadUnauthorized(request, String(params.name));
    if (denied) {
      return denied;
    }
    if (isEmptyScenario(request)) {
      return store.findRepository(String(params.name))
        ? HttpResponse.json({ items: [], total: 0 })
        : err("not_found", "仓库不存在", 404);
    }
    const url = new URL(request.url);
    const result = store.listAssets(
      String(params.name),
      url.searchParams.get("prefix") ?? "",
      intParam(url, "page", 1),
      intParam(url, "page_size", 20),
    );
    return result ? HttpResponse.json(result) : err("not_found", "仓库不存在", 404);
  }),

  http.post("*/api/v1/repositories/:name/delete-preview", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) return denied;
    const body = (await request.json()) as AssetOperationBody & { scope?: string };
    const plan = store.previewDelete(
      String(params.name),
      body.scope === "assets"
        ? body.targets?.map((item) => ({ type: item.type!, path: item.path! }))
        : undefined,
    );
    return plan ? HttpResponse.json(plan) : err("not_found", "仓库不存在", 404);
  }),

  http.post("*/api/v1/repositories/:name/assets/operations", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as AssetOperationBody;
    if (!isValidAssetOperationBody(body)) {
      return err("bad_request", "制品操作参数不合法", 400);
    }
    const result = store.applyAssetOperation(String(params.name), {
      action: body.action,
      targets: body.targets.map((target) => ({ type: target.type!, path: target.path! })),
      destinationPath: body.destinationPath,
      newPath: body.newPath,
    });
    if (result === null) {
      return err("not_found", "仓库不存在", 404);
    }
    if (result === "invalid") {
      return err("bad_request", "制品操作参数不合法", 400);
    }
    if (result === "conflict") {
      return err("conflict", "制品操作与当前仓库状态冲突", 409);
    }
    return HttpResponse.json(result);
  }),

  // 已弃用的批量删除兼容入口，委托统一原子操作。
  http.post("*/api/v1/repositories/:name/assets/batch-delete", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as {
      paths?: string[];
      overrideReason?: string;
    };
    if (!Array.isArray(body.paths) || body.paths.length === 0) {
      return err("bad_request", "paths 不能为空", 400);
    }
    if (body.paths.length > 500) {
      return err("bad_request", "paths 单次最多 500 条", 400);
    }
    if (body.paths.some((p) => typeof p !== "string" || p === "")) {
      return err("bad_request", "paths 中存在空路径", 400);
    }
    if (!body.overrideReason?.trim() || body.overrideReason.length > 512) {
      return err("bad_request", "overrideReason 必填且长度不得超过 512", 400);
    }
    const result = store.applyAssetOperation(String(params.name), {
      action: "delete",
      targets: body.paths.map((path) => ({ type: "raw_path", path })),
    });
    if (result === null) {
      return err("not_found", "仓库不存在", 404);
    }
    if (result === "invalid") {
      return err("bad_request", "制品操作参数不合法", 400);
    }
    if (result === "conflict") {
      return err("conflict", "制品操作与当前仓库状态冲突", 409);
    }
    return HttpResponse.json({ deleted: result.affected, failed: [] });
  }),

  // 仓库下载趋势沿用仓库树的读取权限，返回全时段累计与所选小时窗口趋势。
  http.get("*/api/v1/repositories/:name/download-trend", ({ request, params }) => {
    const name = String(params.name);
    const denied = repositoryReadUnauthorized(request, name);
    if (denied) return denied;
    const window = downloadTrendWindow(new URL(request.url));
    if (!window) return err("bad_request", "下载趋势时间范围无效", 400);
    const effectiveBucket = downloadTrendBucket(window);
    const buckets = downloadTrendBuckets(window, effectiveBucket);
    const hash = downloadTrendHash(name);
    // 累计值是全时段口径；仓库名哈希只用于稳定区分预览数据，不与所选 24 小时趋势相加。
    const totalDownloadCount = isEmptyScenario(request) ? 0 : 120_000 + (hash % 40_000);
    const trend: DownloadTrendPoint[] = buckets.map((bucket, index) => {
      const isQuietBucket = (index + (hash % 11)) % 17 === 0;
      const wave = Math.sin(index / 2.3 + (hash % 9));
      return {
        ...bucket,
        downloadCount: isEmptyScenario(request)
          ? 0
          : isQuietBucket
            ? 0
            : Math.max(0, Math.round(34 + (hash % 13) + wave * 18 + ((index * 5) % 9) - 4)),
      };
    });
    const response: RepositoryDownloadTrendResponse = {
      from: window.from,
      to: window.to,
      effectiveBucket,
      totalDownloadCount,
      trend,
    };
    return HttpResponse.json(response);
  }),

  // 目录懒加载。匿名仅在全局开关开启且仓库 public 时可读。
  http.get("*/api/v1/repositories/:name/tree", ({ request, params }) => {
    const name = String(params.name);
    const denied = repositoryReadUnauthorized(request, name);
    if (denied) {
      return denied;
    }
    if (isEmptyScenario(request)) {
      return store.findRepository(name)
        ? HttpResponse.json({ directories: [], files: [] })
        : err("not_found", "仓库不存在", 404);
    }
    const url = new URL(request.url);
    const entry = store.listDirectory(name, url.searchParams.get("prefix") ?? "");
    return entry ? HttpResponse.json(entry) : err("not_found", "仓库不存在", 404);
  }),

  http.get("*/api/v1/repositories/:name/usage", ({ request, params }) => {
    const denied = repositoryReadUnauthorized(request, String(params.name));
    if (denied) {
      return denied;
    }
    const url = new URL(request.url);
    const repo = store.findRepository(String(params.name));
    if (!repo) return err("not_found", "仓库不存在", 404);
    const userId = mockUserId(request);
    const canPublish =
      userId !== undefined &&
      repo.type === "hosted" &&
      repo.online !== false &&
      !mockFreeze.frozen &&
      currentDevMockScenario(request) !== "standby_read_only" &&
      (isGlobalAdmin(userId) || store.canAccess(repo.name, userId, "publish") === true);
    const result = store.usage(repo.name, url.origin);
    if (!result) return err("not_found", "仓库不存在", 404);
    return HttpResponse.json({
      ...result,
      canPublish,
      snippets: result.snippets.filter((s) => canPublish || s.group !== "publish"),
    });
  }),

  // Maven 网页上传（服务端生成 pom/校验和/metadata；mock 仅登记 asset 摘要）。
  http.post("*/api/v1/repositories/:name/maven-upload", async ({ request, params }) => {
    const denied = repositoryActionUnauthorized(request, String(params.name), "write");
    if (denied) {
      return denied;
    }
    const form = await request.formData();
    const groupId = String(form.get("groupId") ?? "").trim();
    const artifactId = String(form.get("artifactId") ?? "").trim();
    const version = String(form.get("version") ?? "").trim();
    const packaging = String(form.get("packaging") ?? "").trim() || "jar";
    const file = form.get("file");
    if (!groupId || !artifactId || !version || !(file instanceof File)) {
      return err("invalid_gav", "groupId/artifactId/version 与 file 必填", 400);
    }
    if (version.toUpperCase().includes("-SNAPSHOT")) {
      return err("snapshot_not_supported", "网页上传仅限 release 版本", 400);
    }
    const result = store.uploadMavenArtifact(
      String(params.name),
      groupId,
      artifactId,
      version,
      packaging,
      file.size,
    );
    if (result === null) {
      return err("not_found", "仓库不存在", 404);
    }
    if (result === "conflict") {
      return err("not_maven_hosted", "仅 Maven hosted 仓库支持网页上传", 409);
    }
    return HttpResponse.json(result, { status: 201 });
  }),

  http.put("*/api/v1/repositories/:name/content", async ({ request, params }) => {
    const repo = String(params.name);
    const denied = repositoryActionUnauthorized(request, repo, "publish");
    if (denied) return denied;
    const path = webTransferPath(request);
    if (!path) return err("invalid_path", "请提供有效文件路径", 400);
    const file = await request.blob();
    const asset = store.putRawAsset(repo, path, file.size, file.type);
    if (!asset) return err("not_found", "仓库不存在", 404);
    if (asset === "conflict") return err("not_raw_hosted", "仅 Raw 托管仓支持此上传方式", 409);
    webTransferBytes.set(asset, file);
    return HttpResponse.json(
      {
        repository: repo,
        path: asset.path,
        hash: asset.hash,
        size: asset.size,
        contentType: asset.contentType,
      },
      { status: 201 },
    );
  }),
  http.get("*/api/v1/repositories/:name/content", ({ request, params }) => {
    const repo = String(params.name);
    const denied = repositoryActionUnauthorized(request, repo, "read");
    if (denied) return denied;
    const path = webTransferPath(request);
    if (!path) return err("invalid_path", "请提供有效文件路径", 400);
    const asset = store.listAssets(repo, path, 1, 1)?.items[0];
    const body = asset?.path === path ? webTransferBytes.get(asset) : undefined;
    if (!body) return err("not_found", "此模拟条目未提供文件内容", 404);
    return new HttpResponse(body, {
      headers: {
        "Content-Type": "application/octet-stream",
        "Content-Disposition": "attachment",
        "Cache-Control": "private, no-store",
        "X-Content-Type-Options": "nosniff",
      },
    });
  }),

  // —— Raw 协议写入（开发态只维护浏览树摘要）——
  http.put("*/repository/*", async ({ request }) => {
    const target = rawProtocolTarget(request);
    if (!target) {
      return err("not_found", "制品路径不存在", 404);
    }
    const denied = repositoryActionUnauthorized(request, target.repository, "write");
    if (denied) {
      return denied;
    }
    const content = await request.arrayBuffer();
    const asset = store.putRawAsset(
      target.repository,
      target.path,
      content.byteLength,
      request.headers.get("content-type") ?? "application/octet-stream",
    );
    if (asset === null) {
      return err("not_found", "仓库不存在", 404);
    }
    if (asset === "conflict") {
      return err("conflict", "仅 Raw hosted 仓库支持此协议写入", 409);
    }
    return HttpResponse.json({
      repository: target.repository,
      path: asset.path,
      hash: asset.hash,
      size: asset.size,
      contentType: asset.contentType,
    });
  }),

  http.delete("*/repository/*", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const target = rawProtocolTarget(request);
    if (!target) {
      return err("not_found", "制品路径不存在", 404);
    }
    const deleted = store.deleteRawAsset(target.repository, target.path);
    if (deleted === null) {
      return err("not_found", "仓库不存在", 404);
    }
    if (deleted === "conflict") {
      return err("conflict", "仅 Raw hosted 仓库支持此协议删除", 409);
    }
    return deleted ? new HttpResponse(null, { status: 204 }) : err("not_found", "制品不存在", 404);
  }),

  // —— 迁移任务（0.4.0 foundation）——
  http.get("*/api/v1/migrations", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    if (isEmptyScenario(request)) {
      return HttpResponse.json({ items: [], total: 0 });
    }
    prepareMigrationFixtureScenario(request);
    const url = new URL(request.url);
    return HttpResponse.json(
      store.listMigrations(intParam(url, "page", 1), intParam(url, "page_size", 20)),
    );
  }),

  http.post("*/api/v1/migrations", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as {
      sourceType?: MigrationTask["sourceType"];
      sourceConfig?: MigrationSourceConfig;
      sourceAuth?: MigrationSourceAuth;
      credentialRef?: string;
      conflictPolicy?: MigrationTask["conflictPolicy"];
      plan?: MigrationPlan;
    };
    if (!body.sourceType) {
      return err("bad_request", "sourceType 必填", 400);
    }
    const task = store.createMigration({
      sourceType: body.sourceType,
      sourceConfig: body.sourceConfig,
      sourceAuth: body.sourceAuth,
      credentialRef: body.credentialRef,
      conflictPolicy: body.conflictPolicy,
      plan: body.plan,
    });
    return HttpResponse.json(task, { status: 201 });
  }),

  http.post("*/api/v1/migrations/discover", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as {
      sourceType?: MigrationTask["sourceType"];
      sourceConfig?: MigrationSourceConfig;
      sourceAuth?: MigrationSourceAuth;
      credentialRef?: string;
      conflictPolicy?: MigrationTask["conflictPolicy"];
    };
    if (!body.sourceType) {
      return err("bad_request", "sourceType 必填", 400);
    }
    return HttpResponse.json(
      store.discoverMigration({
        sourceType: body.sourceType,
        sourceConfig: body.sourceConfig,
        sourceAuth: body.sourceAuth,
        credentialRef: body.credentialRef,
        conflictPolicy: body.conflictPolicy,
      }),
    );
  }),

  http.post("*/api/v1/migrations/remote-repositories", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as {
      sourceConfig?: RemoteNexusSourceConfig;
      sourceAuth?: MigrationSourceAuth;
      credentialRef?: string;
    };
    if (!body.sourceConfig) {
      return err("bad_request", "sourceConfig 必填", 400);
    }
    return HttpResponse.json({
      items: [
        { name: "maven-releases", format: "maven", type: "hosted" },
        { name: "npm-hosted", format: "npm", type: "hosted" },
      ],
      total: 2,
    });
  }),

  http.get("*/api/v1/migrations/:id", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const id = Number(params.id);
    if (isEmptyScenario(request)) {
      const task = emptyMigrationTask(id);
      return task ? HttpResponse.json(task) : err("not_found", "任务不存在", 404);
    }
    prepareMigrationFixtureScenario(request);
    const task = store.findMigration(id);
    return task ? HttpResponse.json(task) : err("not_found", "任务不存在", 404);
  }),

  http.post("*/api/v1/migrations/:id/start", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    prepareMigrationFixtureScenario(request);
    const body = (await request.json().catch(() => ({}))) as {
      includeRepositories?: string[];
    };
    const result = store.startMigration(Number(params.id), body.includeRepositories);
    if (result === "not_found") {
      return err("not_found", "任务不存在", 404);
    }
    if (result === "conflict") {
      return err("conflict", "仅 planned 可 start", 409);
    }
    return HttpResponse.json(result);
  }),

  http.post("*/api/v1/migrations/:id/resume", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    prepareMigrationFixtureScenario(request);
    const result = store.resumeMigration(Number(params.id));
    if (result === "not_found") {
      return err("not_found", "任务不存在", 404);
    }
    if (result === "conflict") {
      return err("conflict", "仅 failed/cancelled 可 resume", 409);
    }
    return HttpResponse.json(result);
  }),

  http.post("*/api/v1/migrations/:id/cancel", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    prepareMigrationFixtureScenario(request);
    const result = store.cancelMigration(Number(params.id));
    if (result === "not_found") {
      return err("not_found", "任务不存在", 404);
    }
    if (result === "conflict") {
      return err("conflict", "当前状态不可 cancel", 409);
    }
    return HttpResponse.json(result);
  }),

  http.get("*/api/v1/migrations/:id/report", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const id = Number(params.id);
    if (isEmptyScenario(request)) {
      const report = emptyMigrationReport(id);
      return report ? HttpResponse.json(report) : err("not_found", "任务不存在", 404);
    }
    prepareMigrationFixtureScenario(request);
    const report = store.migrationReport(id);
    return report ? HttpResponse.json(report) : err("not_found", "任务不存在", 404);
  }),

  http.post("*/api/v1/migrations/:id/finalize", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    prepareMigrationFixtureScenario(request);
    const result = store.finalizeMigration(Number(params.id));
    if (result === "not_found") {
      return err("not_found", "任务不存在", 404);
    }
    if (result === "conflict") {
      return err("conflict", "仅 completed 可 finalize", 409);
    }
    return HttpResponse.json(result);
  }),

  // —— 存储治理运维作业面（admin）——
  // 作业清单由 store 的"注册表"决定；手动触发复用后端语义：未知作业名 404、正在运行 409。
  //
  // 存储体检快照：前端维护页的体检 Tab 完全依赖它，缺这条路由会让该 Tab 永远停在
  // 「加载失败」，本地无法验收任何健康页改动。数值刻意取"有垃圾但也有正常数据"的
  // 组合，这样 KPI 卡、可回收占比面板与各类清理按钮在本地都能看到非空态。
  http.get("*/api/v1/maintenance/storage-health", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    return HttpResponse.json({
      orphanBlobs: 3,
      orphanBlobBytes: 2_516_582,
      quarantinedBlobs: 12,
      quarantinedBytes: 15_728_640,
      emptyDirs: 21,
      preRestoreDirs: 3,
      preRestoreBytes: 5_242_880,
      backupUploadsBytes: 10_020_101,
      backupImportsBytes: 0,
      backupDrillBytes: 0,
      totalBytes: 179_247_950,
    });
  }),

  // 清理任务历史：体检页的「最近清理活动」与「清理任务」Tab 都读它。
  // 缺这条路由时请求会落到 SPA 回退、拿到 index.html，前端解析失败后显示
  // 「刷新失败」——看起来像功能坏了，实际只是 mock 少了一条。
  // 给 3 条不同状态（成功 / 失败 / 中断）的样本，让状态徽章与分页计数都能验收；
  // 数量不足以触发分页，翻页控件仍走真实逻辑（>1 页才出现）。
  http.get("*/api/v1/maintenance/clean-tasks", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const url = new URL(request.url);
    const page = Number(url.searchParams.get("page") ?? "1");
    const pageSize = Number(url.searchParams.get("page_size") ?? "20");
    const items = [
      {
        ID: 3,
        Kind: "empty_dirs",
        Status: "succeeded",
        TotalItems: 21,
        ProcessedItems: 21,
        FreedBytes: 0,
        ErrorMessage: null,
        CreatedAt: "2026-10-30 09:12:00",
        StartedAt: "2026-10-30 09:12:00",
        FinishedAt: "2026-10-30 09:12:01",
      },
      {
        ID: 2,
        Kind: "stale_uploads",
        Status: "failed",
        TotalItems: 5,
        ProcessedItems: 2,
        FreedBytes: 0,
        ErrorMessage: "磁盘只读",
        CreatedAt: "2026-10-29 22:40:00",
        StartedAt: "2026-10-29 22:40:00",
        FinishedAt: "2026-10-29 22:40:02",
      },
      {
        ID: 1,
        Kind: "pre_restore",
        Status: "interrupted",
        TotalItems: 3,
        ProcessedItems: 1,
        FreedBytes: 5_242_880,
        ErrorMessage: null,
        CreatedAt: "2026-10-29 18:05:00",
        StartedAt: "2026-10-29 18:05:00",
        FinishedAt: null,
      },
    ];
    const start = (page - 1) * pageSize;
    return HttpResponse.json({
      items: items.slice(start, start + pageSize),
      total: items.length,
      page,
      pageSize,
    });
  }),

  // —— 存储清理（预览 / 执行）与两类回收站 ——
  //
  // 这一组此前全部缺失，导致维护页的三个 Tab（体检的清理按钮、回收站、Maven 两个面板）
  // 在本地一律走 SPA 回退、拿到 index.html 后报「刷新失败」——看起来像功能坏了。
  //
  // 语义严格对齐后端，缺一不可：
  //   - 未知类别 → 400（后端 `collectCandidates` 的 default 分支返回 `ErrValidation`）；
  //   - ids 为空 → 400（不是静默成功）；
  //   - 权限 → 401 / 403（`adminUnauthorized`）。
  // 状态码写错会让本地"看起来能用"、线上才发现差异，这正是 mock 最该避免的失败模式。
  http.post("*/api/v1/maintenance/cleanup/preview", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => null)) as { kind?: string } | null;
    if (!body || typeof body.kind !== "string") {
      return err("bad_request", "请求体格式错误", 400);
    }
    const items = cleanupCandidates(body.kind);
    // 未知类别与"已知但没候选"必须分开：前者是调用方写错了 kind（400），
    // 后者是正常的空结果（200 + 空清单）。
    if (items.length === 0 && !isKnownCleanupKind(body.kind)) {
      return err("validation_failed", `未知的清理类别 ${body.kind}`, 400);
    }
    return HttpResponse.json({
      kind: body.kind,
      items,
      itemCount: items.length,
      freedBytes: items.reduce((sum, item) => sum + item.bytes, 0),
      skipped: [],
    });
  }),

  http.post("*/api/v1/maintenance/cleanup", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => null)) as { kind?: string } | null;
    if (!body || typeof body.kind !== "string" || !isKnownCleanupKind(body.kind)) {
      return err("validation_failed", `未知的清理类别 ${String(body?.kind)}`, 400);
    }
    // 202 + taskId：语义是"已受理"，是否跑完要看 clean-tasks。与后端一致，
    // 不因为"四类候选都是毫秒级"就改回 200。
    return HttpResponse.json({ taskId: 1, status: "succeeded" }, { status: 202 });
  }),

  http.get("*/api/v1/maintenance/trash", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const url = new URL(request.url);
    const page = Math.max(1, Number(url.searchParams.get("page") ?? "1") || 1);
    const pageSizeRaw = Number(url.searchParams.get("page_size") ?? "20") || 20;
    // 与后端同样把 size 钳在 [1, 100]：不钳的话前端传 1000 本地"能用"、
    // 线上被截到 100，又是一处只在生产暴露的差异。
    const pageSize = Math.min(Math.max(1, pageSizeRaw), 100);
    const start = (page - 1) * pageSize;
    const items = MOCK_TRASH_ENTRIES.slice(start, start + pageSize);
    return HttpResponse.json({
      items,
      total: MOCK_TRASH_ENTRIES.length,
      page,
      pageSize,
      stats: { entries: MOCK_TRASH_ENTRIES.length, bytes: MOCK_TRASH_BYTES },
    });
  }),

  http.post("*/api/v1/maintenance/trash/restore", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const ids = await readIds(request);
    if (ids === null) {
      return err("bad_request", "ids 不能为空", 400);
    }
    return HttpResponse.json({ restored: ids.length, conflicts: [], missing: [] });
  }),

  http.post("*/api/v1/maintenance/trash/purge", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const ids = await readIds(request);
    if (ids === null) {
      return err("bad_request", "ids 不能为空", 400);
    }
    return HttpResponse.json({ purged: ids.length, freedBytes: 0 });
  }),

  http.post("*/api/v1/maintenance/trash/purge-all", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    return HttpResponse.json({ purged: MOCK_TRASH_ENTRIES.length, freedBytes: MOCK_TRASH_BYTES });
  }),

  // —— 资产回收站（Maven 版本软删除）——
  http.get("*/api/v1/maintenance/asset-trash", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const url = new URL(request.url);
    const page = Math.max(1, Number(url.searchParams.get("page") ?? "1") || 1);
    // 注意参数名：资产回收站用 `pageSize`（camel），存储回收站用 `page_size`（snake），
    // 这是后端既有形状，不能统一——统一了本地就会掩盖真实契约。
    const pageSizeRaw = Number(url.searchParams.get("pageSize") ?? "20") || 20;
    const pageSize = Math.min(Math.max(1, pageSizeRaw), 100);
    const start = (page - 1) * pageSize;
    const items = MOCK_ASSET_TRASH_ENTRIES.slice(start, start + pageSize);
    return HttpResponse.json({
      items,
      total: MOCK_ASSET_TRASH_ENTRIES.length,
      page,
      pageSize,
      stats: {
        entries: MOCK_ASSET_TRASH_ENTRIES.length,
        bytes: MOCK_ASSET_TRASH_ENTRIES.reduce((sum, e) => sum + e.size, 0),
      },
    });
  }),

  http.post("*/api/v1/maintenance/asset-trash/restore", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const ids = await readIds(request);
    if (ids === null) {
      return err("bad_request", "ids 必填且不能为空", 400);
    }
    // 恢复后条目必须从列表消失：列表只装 staged 状态，restored/purged 不再返回。
    removeAssetTrashEntries(ids);
    return HttpResponse.json({ restored: ids.length, conflicts: [], missing: [] });
  }),

  http.post("*/api/v1/maintenance/asset-trash/purge", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const ids = await readIds(request);
    if (ids === null) {
      return err("bad_request", "ids 必填且不能为空", 400);
    }
    removeAssetTrashEntries(ids);
    return HttpResponse.json({ purged: ids.length, freedBytes: 0 });
  }),

  http.get("*/api/v1/maintenance/jobs", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    return HttpResponse.json({ jobs: store.maintenanceJobs() });
  }),

  http.post("*/api/v1/maintenance/jobs/:name/run", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const result = store.runMaintenanceJob(String(params.name));
    if (result === "not_found") {
      return err("not_found", "作业不存在", 404);
    }
    if (result === "running") {
      return err("job_running", "作业正在运行", 409);
    }
    // 202 只表示已受理；是否跑完请看清单里的 running。
    return HttpResponse.json({ name: result.name, started: true }, { status: 202 });
  }),

  // —— 节点备份与搬迁——
  // —— 写入冻结窗口（admin）——
  // 冻结期间节点拒绝本地业务与管理写入，但放行读 / 登录 / 备份导入路径。
  http.get(
    "*/api/v1/maintenance/freeze",
    ({ request }) => adminUnauthorized(request) ?? HttpResponse.json(mockFreeze),
  ),

  http.post("*/api/v1/maintenance/freeze", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as {
      until?: string;
      ttlSeconds?: number;
      reason?: string;
    };
    const now = new Date();
    // 窗口必须有界：until 优先；否则 ttlSeconds（缺省 7200，上限 24h）；契约层也不允许无限期。
    let until: string;
    if (typeof body.until === "string" && body.until.length > 0) {
      until = body.until;
    } else {
      const ttl = Math.min(Math.max(body.ttlSeconds ?? 7200, 60), 86400);
      until = new Date(now.getTime() + ttl * 1000).toISOString();
    }
    mockFreeze = {
      frozen: true,
      frozenAt: now.toISOString(),
      until,
      ...(body.reason ? { reason: body.reason } : {}),
    };
    return HttpResponse.json(mockFreeze);
  }),

  http.delete("*/api/v1/maintenance/freeze", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    // 幂等：未冻结时同样返回 200 与当前（未冻结）状态。
    mockFreeze = { frozen: false };
    return HttpResponse.json(mockFreeze);
  }),

  // —— 一键重启（admin）——
  // mock 环境没有可重启的进程，故如实返回**降级**结果（supported:false + 可复制命令）：
  // 这正是真实世界里"容器部署 / 无 systemctl"时的形态，也是界面必须能处理的那条分支。
  // 若这里假装 supported:true，前端探活会一直等一个永不重启的 mock，把降级路径漏测掉。
  // 只读探测：与 POST 同结构，但**绝不排定重启**（预览环境没有可重启的进程）。
  // 界面用它显示"本机可用命令"，故这里也如实给降级结果。
  http.get("*/api/v1/maintenance/restart", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    return HttpResponse.json({
      supported: false,
      command: "sudo systemctl restart jianartifact",
      reason: "预览环境不提供自动重启",
      scope: "system",
    });
  }),

  http.post("*/api/v1/maintenance/restart", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    return HttpResponse.json({
      supported: false,
      command: "sudo systemctl restart jianartifact",
      reason: "预览环境不提供自动重启",
      scope: "system",
    });
  }),

  // —— 待重启生效的恢复状态（admin）——
  // 与下面 /backups/import 等一样必须早于 `*/api/v1/backups/:id`，否则会被 :id 通配吞掉。
  // 默认 pending=false（绝大多数时候如此），由导入/上传的终态推进来翻转，
  // 这样开发环境也能复现"导入成功后按钮转橙、再导入被拒"的完整链路。
  http.get("*/api/v1/backups/restore-status", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    if (!mockPendingRestore) {
      // 未暂存时只回 pending，其余字段一律省略（契约要求：不返回零值占位，
      // 否则前端会把 0001-01-01 当成真实时间渲染出来）。
      return HttpResponse.json({ pending: false });
    }
    return HttpResponse.json({
      pending: true,
      packageId: mockPendingRestore.packageId,
      origin: mockPendingRestore.origin,
      stagedAt: mockPendingRestore.stagedAt,
    });
  }),

  // —— 备份包内容预览（admin）——
  // 返回包内仓库/账号/制品样例。必须早于 `*/api/v1/backups/:id`，否则被 :id 通配吞掉。
  http.get("*/api/v1/backups/:id/preview", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const id = String(params.id);
    const pkg = mockBackups.find((b) => b.packageId === id);
    if (!pkg) {
      return err("not_found", "备份包不存在", 404);
    }
    return HttpResponse.json({
      manifest: {
        packageId: pkg.packageId,
        mode: pkg.mode,
        appVersion: pkg.appVersion,
        dbSchemaVersion: pkg.dbSchemaVersion,
        createdAt: pkg.createdAt,
      },
      repositories: [
        { name: "raw-releases", format: "raw", type: "hosted" },
        { name: "maven-central", format: "maven", type: "proxy" },
      ],
      users: [
        { username: "admin", role: "admin", status: "active" },
        { username: "developer", role: "user", status: "active" },
      ],
      sampleAssets: ["pkg/item-a/1.0.0/a.jar", "pkg/item-b/2.0.0/b.pom"],
      totalAssets: pkg.counts?.assets ?? 0,
      blobBytes: pkg.sizeBytes,
    });
  }),

  // —— 包内容与本机差异（admin）——
  // 必须早于 `*/api/v1/backups/:id`，否则被 :id 通配吞掉。
  http.get("*/api/v1/backups/:id/diff", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const id = String(params.id);
    const pkg = mockBackups.find((b) => b.packageId === id);
    if (!pkg) {
      return err("not_found", "备份包不存在", 404);
    }
    const url = new URL(request.url);
    const scope = url.searchParams.get("scope") ?? "summary";
    const kind = url.searchParams.get("kind") ?? "";
    const page = Number(url.searchParams.get("page") ?? "1");
    const pageSize = Math.min(Number(url.searchParams.get("pageSize") ?? "50"), 200);

    const summary = {
      packageId: id,
      metadataOnly: true,
      repositories: { onlyInPackage: 1, onlyLocal: 0, changed: 0, same: 1 },
      assets: { onlyInPackage: 3, onlyLocal: 2, changed: 1, same: 10 },
      users: { onlyInPackage: 0, onlyLocal: 1, changed: 0, same: 2 },
    };
    if (scope === "summary") {
      return HttpResponse.json(summary);
    }
    // 明细：生成确定的假数据，便于测试断言分页。
    const buckets: Record<
      string,
      { onlyInPackage: number; onlyLocal: number; changed: number; same: number }
    > = {
      repositories: summary.repositories,
      assets: summary.assets,
      users: summary.users,
    };
    const total = buckets[scope]?.[kind as "onlyInPackage"] ?? 0;
    const items = [];
    for (let i = (page - 1) * pageSize; i < Math.min(page * pageSize, total); i++) {
      items.push({
        key: `${scope}-${kind}-${i + 1}`,
        detail: kind === "changed" ? "本机 100 → 包内 200" : "1024 字节",
      });
    }
    return HttpResponse.json({
      packageId: id,
      metadataOnly: true,
      detail: { items, total, truncated: page * pageSize < total },
    });
  }),

  // —— 未管理备份包（admin）——
  // 这些包在磁盘上有包体但登记表无记录。mock 里用一组固定候选模拟"历史残留"。
  // 必须早于 `*/api/v1/backups/:id`，否则 unmanaged 会被 :id 通配吞掉。
  http.get("*/api/v1/backups/unmanaged", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const items = mockUnmanagedBackups.filter(
      (it) => !mockBackups.some((b) => b.packageId === it.fileId),
    );
    return HttpResponse.json({ items, total: items.length });
  }),

  http.post("*/api/v1/backups/adopt", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as { fileIds?: string[] };
    const ids = body.fileIds ?? [];
    const items: Array<{
      fileId: string;
      packageId: string;
      adopted: boolean;
      skipped: boolean;
      reason?: string;
    }> = [];
    let adopted = 0;
    let skipped = 0;
    let failed = 0;
    for (const fileId of ids) {
      const cand = mockUnmanagedBackups.find((it) => it.fileId === fileId);
      if (!cand) {
        items.push({ fileId, packageId: "", adopted: false, skipped: false, reason: "包不存在" });
        failed += 1;
        continue;
      }
      if (!cand.valid) {
        items.push({
          fileId,
          packageId: "",
          adopted: false,
          skipped: true,
          reason: "归档无法打开或不是本产品的节点备份包",
        });
        skipped += 1;
        continue;
      }
      if (mockBackups.some((b) => b.packageId === cand.fileId)) {
        items.push({
          fileId,
          packageId: cand.fileId,
          adopted: false,
          skipped: true,
          reason: "该包已在管理列表中",
        });
        skipped += 1;
        continue;
      }
      // 导入 = 补建登记行，包随之出现在列表里。
      mockBackups.unshift({
        packageId: cand.fileId,
        mode: "hot",
        origin: "manual",
        status: "done",
        label: "导入的未管理包",
        sizeBytes: cand.sizeBytes,
        counts: {
          users: 1,
          tokens: 0,
          repositories: 1,
          acls: 0,
          assets: 1,
          formatMetadata: 0,
        },
        nodeId: "np-demo",
        appVersion: MOCK_APP_VERSION,
        dbSchemaVersion: MOCK_SCHEMA_VERSION,
        createdAt: cand.modifiedAt,
        finishedAt: cand.modifiedAt,
      });
      items.push({ fileId, packageId: cand.fileId, adopted: true, skipped: false });
      adopted += 1;
    }
    return HttpResponse.json({ items, adopted, skipped, failed });
  }),

  // —— 用本机已有的备份包恢复（admin）——
  // 补的是"页面上明明有包，却没有任何按钮能用它恢复"这个缺口（实测反馈"只能备份无法恢复"）。
  // 语义与其它三条恢复通道一致：受理 → 暂存 → 写 restore.pending → 需重启生效，
  // 故这里也置位 mockPendingRestore，让"待重启"提示与 409 防护在开发环境同样可见。
  // 必须早于 `*/api/v1/backups/:id`，否则会被 :id 通配吞掉。
  http.post("*/api/v1/backups/:id/restore", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    if (mockPendingRestore) {
      return err("restore_pending", "已存在待生效的备份恢复，请先重启服务完成替换", 409);
    }
    const id = String(params.id);
    const pkg = mockBackups.find((b) => b.packageId === id);
    if (!pkg) {
      return err("not_found", "备份包不存在", 404);
    }
    // 只有 done 的包能作为恢复源——与后端一致（生成中/失败的包内容不可靠）。
    if (pkg.status !== "done") {
      return err("backup_not_done", "备份包未生成完成或已失败，不能作为恢复源", 409);
    }
    const body = (await request.json().catch(() => ({}))) as {
      overwrite?: boolean;
      deep?: boolean;
    };
    const importId = `imp-${new Date()
      .toISOString()
      .replace(/[-:T.]/g, "")
      .slice(0, 14)}-${String(++mockImportSeq).padStart(3, "0")}`;
    const record: BackupImport = {
      importId,
      origin: "local",
      status: "queued",
      operator: store.findUser(mockUserId(request) ?? 0)?.username ?? "admin",
      overwrite: body.overwrite === true,
      deep: body.deep === true,
      totalBytes: 73_400_320,
      fetchedBytes: 0,
      blobCount: 0,
      // 本机包恢复：源就是本机这个包本身，故 packageId 直接是它，无需从别处带回。
      packageId: id,
      createdAt: new Date().toISOString(),
      updatedAt: new Date().toISOString(),
    };
    mockImports.unshift(record);
    advanceMockImport(importId);
    return HttpResponse.json(record, { status: 202 });
  }),

  // —— 从 URL 导入备份包（admin）——
  // 注意路由注册顺序：必须早于 `*/api/v1/backups/:id`，否则 /backups/imports
  // 会被 :id 通配吞掉（与 gin 上实测一致的静默吞路由问题）。
  http.post("*/api/v1/backups/import", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    // 已有待生效恢复时拒绝叠加第二次——与后端一致（409 restore_pending）。
    // 不复现这条，前端就测不出"待重启期间导入被拒"的分支。
    if (mockPendingRestore) {
      return err("restore_pending", "已存在待生效的备份恢复，请先重启服务完成替换", 409);
    }
    const body = (await request.json().catch(() => ({}))) as {
      sourceUrl?: string;
      overwrite?: boolean;
      deep?: boolean;
      expectedSha256?: string;
    };
    if (!body.sourceUrl || body.sourceUrl.trim().length === 0) {
      return err("bad_request", "备份包地址必填", 400);
    }
    const operator = store.findUser(mockUserId(request) ?? 0)?.username ?? "admin";
    const importId = `imp-${new Date()
      .toISOString()
      .replace(/[-:T.]/g, "")
      .slice(0, 14)}-${String(++mockImportSeq).padStart(3, "0")}`;
    const record: BackupImport = {
      importId,
      origin: "url",
      status: "queued",
      sourceUrl: body.sourceUrl,
      operator,
      overwrite: body.overwrite ?? false,
      deep: body.deep ?? false,
      totalBytes: 73_400_320,
      fetchedBytes: 0,
      blobCount: 0,
      packageId: "",
      createdAt: new Date().toISOString(),
      updatedAt: new Date().toISOString(),
    };
    mockImports.unshift(record);
    advanceMockImport(importId);
    // 受理即返回 202；拉取进度由定时器推进，前端轮询可见。
    return HttpResponse.json(record, { status: 202 });
  }),

  http.get("*/api/v1/backups/imports", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const url = new URL(request.url);
    const page = intParam(url, "page", 1);
    const pageSize = intParam(url, "page_size", 20);
    // 最近优先：按创建时间倒序。
    const sorted = [...mockImports].sort(
      (a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt),
    );
    const start = (page - 1) * pageSize;
    return HttpResponse.json({
      items: sorted.slice(start, start + pageSize),
      total: sorted.length,
    });
  }),

  http.get("*/api/v1/backups/imports/:id", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const found = mockImports.find((item) => item.importId === String(params.id));
    return found ? HttpResponse.json(found) : err("not_found", "导入记录不存在", 404);
  }),

  // —— 分片上传备份包（第三通道，admin）——
  // 路由注册顺序：必须早于 `*/api/v1/backups/:id`，否则 `POST /api/v1/backups/uploads`
  // 会被 :id 通配吞掉（与 gin 上实测一致的静默吞路由问题，同 backups/imports 的处理）。
  http.post("*/api/v1/backups/uploads", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as {
      fileName?: string;
      totalBytes?: number;
      sha256?: string;
    };
    if (!body.fileName || (body.totalBytes ?? 0) <= 0) {
      return err("bad_request", "fileName 与 totalBytes 必填", 400);
    }
    const uploadId = `up-${new Date()
      .toISOString()
      .replace(/[-:T.]/g, "")
      .slice(0, 14)}-${String(++mockUploadIdCounter).padStart(4, "0")}`;
    const session: MockUploadSession = {
      uploadId,
      fileName: body.fileName,
      totalBytes: body.totalBytes ?? 0,
      // 服务端决定的分片大小：前端必须用它切分，不得硬编码。
      chunkSize: UPLOAD_CHUNK_SIZE,
      uploadedChunks: [],
      status: "initialized",
      expiresAt: new Date(Date.now() + 60 * 60 * 1000).toISOString(),
    };
    mockUploads[uploadId] = session;
    return HttpResponse.json(session, { status: 201 });
  }),

  http.put("*/api/v1/backups/uploads/:id/chunks/:index", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const session = mockUploads[String(params.id)];
    if (!session) {
      return err("not_found", "上传会话不存在", 404);
    }
    if (session.status === "completed" || session.status === "aborted") {
      return err("conflict", "会话已终态，无法继续上传", 409);
    }
    const totalChunks = Math.ceil(session.totalBytes / session.chunkSize);
    const index = Number(params.index);
    if (!Number.isInteger(index) || index < 0 || index >= totalChunks) {
      return err("chunk_index_out_of_range", `片号越界：应为 0..${totalChunks - 1}`, 400);
    }
    const buf = await request.arrayBuffer().catch(() => null);
    const size = buf?.byteLength ?? 0;
    if (size === 0) {
      return err("empty_chunk", "分片体为空", 400);
    }
    if (size > session.chunkSize) {
      return err("chunk_oversize", "单片体积超出 chunkSize 上限", 400);
    }
    session.status = "receiving";
    // uploadedChunks 以实际已收分片为准，按升序去重。
    if (!session.uploadedChunks.includes(index)) {
      session.uploadedChunks.push(index);
    }
    session.uploadedChunks.sort((a, b) => a - b);
    return HttpResponse.json(session, { status: 200 });
  }),

  http.get("*/api/v1/backups/uploads/:id", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const session = mockUploads[String(params.id)];
    // abort 后记录保留供审计：仍返回 200 + status=aborted，而非 404。
    return session ? HttpResponse.json(session) : err("not_found", "上传会话不存在", 404);
  }),

  http.post("*/api/v1/backups/uploads/:id/complete", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const session = mockUploads[String(params.id)];
    if (!session) {
      return err("not_found", "上传会话不存在", 404);
    }
    if (session.status === "aborted") {
      return err("conflict", "会话已取消，无法完成", 409);
    }
    const totalChunks = Math.ceil(session.totalBytes / session.chunkSize);
    const missing: number[] = [];
    for (let i = 0; i < totalChunks; i += 1) {
      if (!session.uploadedChunks.includes(i)) {
        missing.push(i);
      }
    }
    if (missing.length > 0) {
      return err("chunks_missing", `缺少分片：${missing.join(",")}`, 400);
    }
    const body = (await request.json().catch(() => ({}))) as {
      sha256?: string;
      overwrite?: boolean;
      deep?: boolean;
    };
    session.status = "completed";
    const operator = store.findUser(mockUserId(request) ?? 0)?.username ?? "admin";
    // complete 不再产生导入记录，只把包收进备份列表。
    // 因此这里直接返回一条 done 回执，并把包并入备份包列表（下方 push），
    // 不再走 advanceMockImport 的 queued→…→pending_restart 状态机。
    const importId = `imp-${new Date()
      .toISOString()
      .replace(/[-:T.]/g, "")
      .slice(0, 14)}-${String(++mockImportSeq).padStart(3, "0")}`;
    const packageId = `bk-${new Date()
      .toISOString()
      .replace(/[-:T.]/g, "")
      .slice(0, 14)}-${String(mockImportSeq).padStart(6, "0")}`;
    const record: BackupImport = {
      importId,
      origin: "upload",
      status: "done",
      operator,
      overwrite: body.overwrite ?? false,
      deep: body.deep ?? false,
      totalBytes: session.totalBytes,
      fetchedBytes: session.totalBytes,
      blobCount: 0,
      packageId,
      createdAt: new Date().toISOString(),
      updatedAt: new Date().toISOString(),
    };
    // 包进备份列表：这才是界面接下来要看到的东西。
    mockBackups.unshift({
      packageId,
      mode: "hot",
      origin: "manual",
      status: "done",
      label: "上传的备份包",
      sizeBytes: session.totalBytes,
      counts: {
        users: 1,
        tokens: 0,
        repositories: 1,
        acls: 0,
        assets: 1,
        formatMetadata: 0,
      },
      nodeId: "np-demo",
      appVersion: MOCK_APP_VERSION,
      dbSchemaVersion: MOCK_SCHEMA_VERSION,
      createdAt: new Date().toISOString(),
      finishedAt: new Date().toISOString(),
    });
    return HttpResponse.json(record, { status: 200 });
  }),

  http.post("*/api/v1/backups/uploads/:id/abort", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const session = mockUploads[String(params.id)];
    if (!session) {
      return err("not_found", "上传会话不存在", 404);
    }
    // 置 aborted 并清分片；记录保留供审计（GET 仍返回 200 + status=aborted）。
    session.status = "aborted";
    session.uploadedChunks = [];
    return new HttpResponse(null, { status: 204 });
  }),

  http.get("*/api/v1/backups", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    if (isEmptyScenario(request)) {
      return HttpResponse.json({ items: [], total: 0 });
    }
    const url = new URL(request.url);
    const page = intParam(url, "page", 1);
    const pageSize = intParam(url, "page_size", 20);
    const start = (page - 1) * pageSize;
    return HttpResponse.json({
      items: mockBackups.slice(start, start + pageSize),
      total: mockBackups.length,
    });
  }),

  http.post("*/api/v1/backups", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as {
      mode?: BackupPackage["mode"];
      label?: string;
    };
    if (body.mode !== "hot" && body.mode !== "frozen") {
      return err("validation_error", "未知备份模式", 400);
    }
    const created = createMockBackup(body.mode, body.label ?? "");
    mockBackups.unshift(created);
    advanceMockBackup(created.packageId);
    return HttpResponse.json(created, { status: 201 });
  }),

  http.get("*/api/v1/backups/:id", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const found = findMockBackup(String(params.id));
    return found ? HttpResponse.json(found) : err("not_found", "备份包不存在", 404);
  }),

  http.delete("*/api/v1/backups/:id", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const index = mockBackups.findIndex((item) => item.packageId === String(params.id));
    if (index < 0) {
      return err("not_found", "备份包不存在", 404);
    }
    mockBackups.splice(index, 1);
    return new HttpResponse(null, { status: 204 });
  }),

  http.post("*/api/v1/backups/:id/link", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const found = findMockBackup(String(params.id));
    if (!found) {
      return err("not_found", "备份包不存在", 404);
    }
    return HttpResponse.json({
      url: `/api/v1/backups/${found.packageId}/download?exp=${
        Math.floor(Date.now() / 1000) + 1800
      }&token=mock-signature`,
      expiresAt: new Date(Date.now() + 30 * 60 * 1000).toISOString(),
    });
  }),

  // —— 恢复演练（202 + 轮询）——
  // 路由注册顺序与 :id 通配无关（drill / verifications 都在 :id 段之后，不会互相吞），
  // 但仍集中放在备份端点组内，与后端 api.gen.go 的注册顺序对应。
  http.post("*/api/v1/backups/:id/drill", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const packageId = String(params.id);
    const found = findMockBackup(packageId);
    if (!found) {
      return err("not_found", "备份包不存在", 404);
    }
    if (found.status !== "done") {
      return err("backup_not_done", "备份包尚未生成完成，无法演练", 409);
    }
    const body = (await request.json().catch(() => ({}))) as DrillBackupRequest;
    const level = body.level ?? "shallow";
    if (level !== "shallow" && level !== "deep") {
      return err("bad_request", `演练级别只能是 shallow 或 deep，实际 "${level}"`, 400);
    }

    // 后端是"受理后异步跑、报告稍后落库"；这里用定时器复现同一时序，
    // 让前端的轮询逻辑在 devmock 下也被真正走一遍（否则轮询分支从不被执行）。
    // 延迟沿用全局网络档位，使"慢速"档下这条异步时序也一并变慢，便于观察加载态。
    pendingDrills.add(packageId);
    const report = buildDrillReport(packageId, level);
    report.startedAt = new Date().toISOString();
    setTimeout(() => {
      report.finishedAt = new Date().toISOString();
      drillReportsFor(packageId).unshift(report);
      pendingDrills.delete(packageId);
    }, mockNetworkDelayMs());

    const accepted: BackupDrillAccepted = {
      packageId,
      level,
      acceptedAt: report.startedAt,
    };
    return HttpResponse.json(accepted, { status: 202 });
  }),

  http.get("*/api/v1/backups/:id/verifications", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const packageId = String(params.id);
    if (!findMockBackup(packageId)) {
      return err("not_found", "备份包不存在", 404);
    }
    const url = new URL(request.url);
    const page = intParam(url, "page", 1);
    const pageSize = intParam(url, "page_size", 20);
    const all = drillReportsFor(packageId);
    const start = (page - 1) * pageSize;
    return HttpResponse.json({
      items: all.slice(start, start + pageSize),
      total: all.length,
    });
  }),

  http.post("*/api/v1/backups/:id/verify", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const found = findMockBackup(String(params.id));
    if (!found) {
      return err("not_found", "备份包不存在", 404);
    }
    const assets = found.counts?.assets ?? 0;
    return HttpResponse.json({
      ok: true,
      packageId: found.packageId,
      deep: new URL(request.url).searchParams.get("deep") === "true",
      blobs: assets,
      assets,
    });
  }),

  // —— 全局出站代理池（含 Mihomo 协议） ——
  http.get("*/api/v1/outbound-proxies", ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    return HttpResponse.json({
      // 每次响应都实时反查绑定，避免列表页「绑定仓库」列永远为空（#8）。
      items: mockOutboundProxies.map((p) => ({
        ...p,
        boundRepositories: boundRepositoriesOf(p.id),
      })),
      mihomoAvailable: true,
      mihomoVersion: "Mihomo Meta v1.19.0 linux amd64",
      mihomoBinary: "/usr/local/bin/mihomo",
    });
  }),

  http.post("*/api/v1/outbound-proxies", async ({ request }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const body = (await request.json().catch(() => ({}))) as {
      name?: string;
      kind?: "http" | "socks5" | "mihomo";
      description?: string;
      config?: string;
      enabled?: boolean;
    };
    if (!body.name?.trim() || !body.kind || !body.config?.trim()) {
      return err("bad_request", "名称、协议类型与配置必填", 400);
    }
    if (mockOutboundProxies.some((p) => p.name === body.name!.trim())) {
      return err("conflict", "代理名称已存在", 409);
    }
    const now = new Date().toISOString();
    const created: MockOutboundProxy = {
      id: ++mockOutboundProxySeq,
      name: body.name.trim(),
      kind: body.kind,
      description: body.description?.trim() ?? "",
      endpointPreview: maskProxyEndpoint(body.kind, body.config),
      enabled: body.enabled ?? true,
      boundRepositories: [],
      createdAt: now,
      updatedAt: now,
    };
    mockOutboundProxies.push(created);
    return HttpResponse.json(created, { status: 201 });
  }),

  http.put("*/api/v1/outbound-proxies/:id", async ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const id = Number(params.id);
    const target = mockOutboundProxies.find((p) => p.id === id);
    if (!target) {
      return err("not_found", "出站代理不存在", 404);
    }
    const body = (await request.json().catch(() => ({}))) as {
      name?: string;
      kind?: "http" | "socks5" | "mihomo";
      description?: string;
      config?: string;
      enabled?: boolean;
    };
    // PUT 必须补齐 POST 已有的校验，否则前端错误分支无法验证（#9）：
    // 空名 400、重名 409、切换协议类型但不重传 config 400（真实 API 行为）。
    // 用可选链判空：请求体传 null 时 `null !== undefined` 成立，直接 .trim() 会抛
    // TypeError 让 MSW 回 500，而真实 API 对这种输入回 400。
    if (body.name !== undefined && !body.name?.trim()) {
      return err("bad_request", "代理名称不能为空", 400);
    }
    if (body.name !== undefined) {
      const nextName = body.name.trim();
      if (mockOutboundProxies.some((p) => p.id !== id && p.name === nextName)) {
        return err("conflict", "代理名称已存在", 409);
      }
      target.name = nextName;
    }
    if (body.kind !== undefined && body.kind !== target.kind && !body.config?.trim()) {
      return err("bad_request", "切换代理协议类型时必须提供新的代理配置", 400);
    }
    if (body.kind !== undefined) target.kind = body.kind;
    if (body.description !== undefined) target.description = body.description?.trim() ?? "";
    if (body.enabled !== undefined) target.enabled = body.enabled;
    if (body.config?.trim()) {
      target.endpointPreview = maskProxyEndpoint(target.kind, body.config);
    }
    target.updatedAt = new Date().toISOString();
    return HttpResponse.json(target);
  }),

  http.delete("*/api/v1/outbound-proxies/:id", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const id = Number(params.id);
    const idx = mockOutboundProxies.findIndex((p) => p.id === id);
    const target = idx >= 0 ? mockOutboundProxies[idx] : undefined;
    if (!target) {
      return err("not_found", "出站代理不存在", 404);
    }
    // 实时反查仓库绑定，而不是读硬编码的 boundRepositories（#8）。
    const bound = boundRepositoriesOf(id);
    if (bound.length > 0) {
      return err("conflict", `代理仍被以下仓库使用，请先解除绑定：${bound.join(", ")}`, 409);
    }
    mockOutboundProxies.splice(idx, 1);
    return new HttpResponse(null, { status: 204 });
  }),

  http.post("*/api/v1/outbound-proxies/:id/test", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const id = Number(params.id);
    const target = mockOutboundProxies.find((p) => p.id === id);
    if (!target) {
      return err("not_found", "出站代理不存在", 404);
    }
    return HttpResponse.json({
      ok: true,
      statusCode: 200,
      latencyMs: 86,
      message: "上游响应 HTTP 200",
    });
  }),

  // —— 受管 mihomo 观测：实时指标 + 分钟级流量趋势 ——
  //
  // 这两个端点是非契约端点（形状见 apps/server/internal/api/outbound_proxy_stats_handlers.go），
  // 但不加 handler 的后果很吵：设置页每 5s 打一次 /stats，MSW 对未匹配请求按网络错误
  // 透传，控制台被刷红、流量面板永远停在错误态，等于在 mock 模式下无法验收这块 UI。
  //
  // 口径与真实服务端保持一致：非 mihomo 类型 / 无运行实例返回 available=false + reason，
  // 而不是用 0 冒充流量（0 会被读成「确实没流量」，与「读不到」是两回事）。
  http.get("*/api/v1/outbound-proxies/:id/stats", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const id = Number(params.id);
    const target = mockOutboundProxies.find((p) => p.id === id);
    if (!target) {
      return err("not_found", "出站代理不存在", 404);
    }
    if (target.kind !== "mihomo") {
      return HttpResponse.json({
        proxyId: id,
        available: false,
        reason: "该代理类型不提供流量统计（仅 Mihomo 受管节点支持）",
        uploadBytes: 0,
        downloadBytes: 0,
        activeConnections: 0,
      });
    }
    const counters = mockTrafficCounters(id);
    return HttpResponse.json({
      proxyId: id,
      available: true,
      uploadBytes: counters.uploadBytes,
      downloadBytes: counters.downloadBytes,
      activeConnections: 2,
    });
  }),

  http.get("*/api/v1/outbound-proxies/:id/traffic", ({ request, params }) => {
    const denied = adminUnauthorized(request);
    if (denied) {
      return denied;
    }
    const id = Number(params.id);
    const target = mockOutboundProxies.find((p) => p.id === id);
    if (!target) {
      return err("not_found", "出站代理不存在", 404);
    }
    const url = new URL(request.url);
    const toSec = parseMockTrafficTime(url.searchParams.get("to"), Math.floor(Date.now() / 1000));
    const fromSec = parseMockTrafficTime(url.searchParams.get("from"), toSec - 3600);
    // 校验口径与后端一致：from 必须早于 to，跨度上限 7 天。
    if (fromSec >= toSec) {
      return err("bad_request", "from 必须早于 to", 400);
    }
    if (toSec - fromSec > 7 * 24 * 3600) {
      return err("bad_request", "时间跨度不得超过 7 天", 400);
    }
    // 非 mihomo 类型本就没有采样：返回空 points，界面落到「没有采样数据」。
    const points = target.kind === "mihomo" ? mockTrafficPoints(id, fromSec, toSec) : [];
    let totalUpload = 0;
    let totalDownload = 0;
    for (const p of points) {
      totalUpload += p.uploadBytes;
      totalDownload += p.downloadBytes;
    }
    return HttpResponse.json({
      proxyId: id,
      from: new Date(fromSec * 1000).toISOString(),
      to: new Date(toSec * 1000).toISOString(),
      points,
      totalUpload,
      totalDownload,
    });
  }),
];

interface MockOutboundProxy {
  id: number;
  name: string;
  kind: "http" | "socks5" | "mihomo";
  description: string;
  endpointPreview: string;
  enabled: boolean;
  boundRepositories: string[];
  createdAt: string;
  updatedAt: string;
}

const MOCK_MIHOMO_PREVIEW = "vless://hk.example.com:443 (reality)";

// maskProxyEndpoint 生成与真实实现等价的脱敏预览：
// 标准代理地址剥离 userinfo（密码绝不出现在设置页列表与网络面板），
// mihomo 节点固定用一条脱敏样例串。真实 API 走 upstream.ValidateStandardProxyURL，
// 这里做等价收敛，避免 mock 把明文凭据渲染到界面上（#7）。
function maskProxyEndpoint(kind: string, config: string): string {
  if (kind === "mihomo") {
    return MOCK_MIHOMO_PREVIEW;
  }
  const raw = (config ?? "").trim();
  if (!raw) {
    return "";
  }
  try {
    const u = new URL(raw);
    return `${u.protocol}//${u.host}`;
  } catch {
    // 解析不了就不回显原文：宁可空串，也不把可能的凭据漏到界面。
    return "";
  }
}

// boundRepositoriesOf 从仓库 store 实时反查绑定关系。
// 原实现给每个代理硬编码 `boundRepositories: []` 且全仓无写入点，
// 导致「代理仍被引用」的 409 约束永远测不到、删除后还会留下悬空引用（#8）。
function boundRepositoriesOf(id: number): string[] {
  return store
    .listRepositories(1, 10000)
    .items.filter((r) => r.type === "proxy" && r.outboundProxyId === id)
    .map((r) => r.name);
}

// decorateRepoOutboundProxyName 补全仓库的只读展示字段 outboundProxyName。
//
// 该字段由真实后端按 NameByID 批量补全，mock 的 store 看不到代理池（那是本文件的模块级状态），
// 所以在响应出口统一装饰，让 create/update/list 各路径行为一致（#2）。
// 入参用泛型而非具体 Repository：列表端点返回的是精简的 RepoLike，
// 而装饰只依赖 outboundProxyId 一个字段，泛型可让列表与单条响应共用同一个装饰器。
// 返回类型用交叉类型补上只读字段，调用方才能在类型层面看到 outboundProxyName；
// 只写 T 会把装饰出来的字段抹掉，容易误以为响应里没有名称（#5）。
function decorateRepoOutboundProxyName<T extends { outboundProxyId?: number }>(
  repo: T,
): T & { outboundProxyName?: string } {
  if (!repo.outboundProxyId) {
    return repo;
  }
  const proxy = mockOutboundProxies.find((p) => p.id === repo.outboundProxyId);
  return proxy ? { ...repo, outboundProxyName: proxy.name } : repo;
}

let mockOutboundProxySeq = 0;
const mockOutboundProxies: MockOutboundProxy[] = [];

// mockMihomoBin 是「用户配置的 mihomo 路径」这一实例级设置的 mock 值。
//
// 为什么不复用 GET /outbound-proxies 里的 mihomoBinary：那是后端**解析后的生效路径**，
// 两者语义不同（配置值可能为空 = 自动探测，也可能配了但解析失败）。编辑弹窗用配置值
// 回填、用生效路径做提示，mock 必须能分别给出这两个数，否则验收不到「配置失败」分支。
// 默认空串 = 未配置（与真实后端的初始状态一致），此时生效路径仍由代理列表给出。
let mockMihomoBin = "";

// mockOutboundProxiesSeed 返回种子代理池的**新副本**。
// 每次返回新对象，避免 reset 后残留上一条用例的字段改动。
function mockOutboundProxiesSeed(): MockOutboundProxy[] {
  return [
    {
      id: 1,
      name: "local-mihomo-mixed",
      kind: "socks5",
      description: "本机 Mihomo mixed-port 出口",
      endpointPreview: "socks5h://127.0.0.1:7890",
      enabled: true,
      boundRepositories: [],
      createdAt: "2026-01-01T00:00:00Z",
      updatedAt: "2026-01-01T00:00:00Z",
    },
    {
      id: 2,
      name: "hk-reality",
      kind: "mihomo",
      description: "香港 VLESS Reality 节点（托管 Mihomo）",
      endpointPreview: MOCK_MIHOMO_PREVIEW,
      enabled: true,
      boundRepositories: [],
      createdAt: "2026-01-01T00:00:00Z",
      updatedAt: "2026-01-01T00:00:00Z",
    },
  ];
}

// 初始化：种子灌入 + 序号由**当前最大 id** 推导。
// 按条数推导会隐式假设种子 id 恰为 1..n 连续，一旦种子改为非连续 id（如 [1, 2, 5]），
// 新建会先产出 4 再产出 5，第二次即与种子撞 id（#10 / #B5-6）。
mockOutboundProxies.push(...mockOutboundProxiesSeed());
mockOutboundProxySeq = maxOutboundProxyId();

// maxOutboundProxyId 返回当前代理池的最大 id（空池为 0），作为自增序号的起点。
function maxOutboundProxyId(): number {
  return mockOutboundProxies.reduce((max, proxy) => Math.max(max, proxy.id), 0);
}

// resetMockOutboundProxies 复位代理池与序号（对比同文件的 resetMockBackups）。
// 少了它，测试用例间新建/删除的代理会互相污染（#10）。
export function resetMockOutboundProxies(): void {
  mockOutboundProxies.splice(0, mockOutboundProxies.length, ...mockOutboundProxiesSeed());
  mockOutboundProxySeq = maxOutboundProxyId();
  // mihomo 路径同属本文件侧的代理运行配置，一并复位：否则上一条用例保存的路径
  // 会带进下一条用例的编辑弹窗回填值里。
  mockMihomoBin = "";
}

// mockTrafficEpochMs 是本次 mock 会话的时间原点，用于生成**单调递增**的累计字节。
//
// 为什么不能返回固定值：界面显示的速率是相邻两次采样的差分再除以间隔，
// 累计值不变时差分恒为 0，面板会稳定显示 0 B/s——那是「确实没流量」的样子，
// 正好是这次要修的反面。
const mockTrafficEpochMs = Date.now();

// mockTrafficCounters 按「会话已过秒数 × 恒定速率」生成当前累计收发字节。
// 结果随时间单调上升，因此前端算出的速率是一个稳定的正数，能看出曲线在动。
function mockTrafficCounters(id: number): { uploadBytes: number; downloadBytes: number } {
  const elapsedSec = Math.max(Math.floor((Date.now() - mockTrafficEpochMs) / 1000), 1);
  return {
    uploadBytes: elapsedSec * (1024 + id * 64),
    downloadBytes: elapsedSec * (4096 + id * 256),
  };
}

// parseMockTrafficTime 解析 from / to：支持 RFC3339 与 Unix 秒，解析失败用兜底值。
// 与后端 parseTrafficTime 同口径，避免 mock 与真机对同一请求给出不同区间。
function parseMockTrafficTime(raw: string | null, fallbackSec: number): number {
  const text = (raw ?? "").trim();
  if (!text) {
    return fallbackSec;
  }
  if (/^\d+$/.test(text)) {
    return Number(text);
  }
  const parsed = Date.parse(text);
  return Number.isNaN(parsed) ? fallbackSec : Math.floor(parsed / 1000);
}

// mockTrafficPoints 生成分钟桶序列。
//
// 波形由桶序号确定：同一时段的多次查询返回同一份数据，切换 1h/6h/24h 或重试时
// 曲线不会无缘无故换形状（随机值会让人以为是真实流量在变）。
// 少量桶留空（phase 命中 0）以模拟真实数据里的断点，顺带验证图表的缺口处理。
function mockTrafficPoints(
  id: number,
  fromSec: number,
  toSec: number,
): Array<{ bucket: string; uploadBytes: number; downloadBytes: number }> {
  // 对齐到分钟边界：桶按分钟落盘，不对齐会漏算首尾两个桶（与后端一致）。
  const fromBucket = Math.floor(fromSec / 60) * 60;
  const toBucket = Math.floor(toSec / 60) * 60;
  const points: Array<{ bucket: string; uploadBytes: number; downloadBytes: number }> = [];
  for (let bucket = fromBucket; bucket <= toBucket; bucket += 60) {
    const minuteIndex = bucket / 60 + id * 7;
    const phase = minuteIndex % 97;
    if (phase === 0) {
      continue;
    }
    const wave = 1 + Math.sin(phase / 6);
    points.push({
      bucket: new Date(bucket * 1000).toISOString(),
      uploadBytes: Math.round((2 + wave * 3) * 1024),
      downloadBytes: Math.round((6 + wave * 11) * 4096),
    });
  }
  return points;
}
