// 内存态数据存储：为 MSW 处理器提供可增删改查的管理面数据。
// 仅用于开发态（浏览器 worker）与测试（Node server）Mock，不进入生产构建。
// 类型绑定 schema.gen.ts（与 api/openapi.yaml 同源），保证 mock 数据不偏离契约。
import type { components } from "./schema.gen";
import { mockVolumeFactor, subscribeMockConsole } from "./console";
import { resetObservabilityStore } from "./observability";
import {
  buildSearchPackages,
  parseCoordinates,
  searchTermsOf,
  type Coordinates,
  type MockSearchPackage,
} from "./searchPackage";
import { MOCK_APP_VERSION, MOCK_MIGRATION_VERSION } from "./version";

type Schemas = components["schemas"];

export type User = Schemas["User"];
export type Token = Schemas["Token"];
export type TokenCreated = Schemas["TokenCreated"];
export type Repository = Schemas["Repository"];
export type ConnectionStatus = Schemas["ConnectionStatus"];
export type AclEntry = Schemas["AclEntry"];
// 用户组（授权主体）与组成员关系。
export type UserGroup = Schemas["UserGroup"];
export type UserGroupMember = Schemas["UserGroupMember"];
export type StatusInfo = Schemas["StatusInfo"];
export type AssetSummary = Schemas["AssetSummary"];
export type AssetList = Schemas["AssetList"];
export type UsageInfo = Schemas["UsageInfo"];
export type UsageSnippet = Schemas["UsageSnippet"];
export type MigrationTask = Schemas["MigrationTask"];
export type MigrationPlan = Schemas["MigrationPlan"];
export type MigrationReport = Schemas["MigrationReport"];
export type MigrationSourceConfig = Schemas["MigrationSourceConfig"];
export type MigrationSourceAuth = Schemas["MigrationSourceAuth"];
export type MigrationSourceAuthType = Schemas["MigrationSourceAuthType"];
export type RemoteNexusSourceConfig = Schemas["RemoteNexusSourceConfig"];
// 节点备份与搬迁
export type BackupPackage = Schemas["BackupPackage"];
export type BackupPackageList = Schemas["BackupPackageList"];
export type BackupLink = Schemas["BackupLink"];
// 来源列（manual / auto）与恢复演练报告
export type BackupPackageOrigin = Schemas["BackupPackageOrigin"];
export type BackupDrillAccepted = Schemas["BackupDrillAccepted"];
export type BackupDrillCheck = Schemas["BackupDrillCheck"];
export type BackupVerificationLevel = Schemas["BackupVerificationLevel"];
export type BackupVerificationList = Schemas["BackupVerificationList"];
export type BackupVerificationReport = Schemas["BackupVerificationReport"];
export type DrillBackupRequest = Schemas["DrillBackupRequest"];
//  /：写入冻结窗口与从 URL 导入备份包
export type WriteFreezeState = Schemas["WriteFreezeState"];
export type FreezeWritesRequest = Schemas["FreezeWritesRequest"];
export type BackupImport = Schemas["BackupImport"];
export type BackupImportList = Schemas["BackupImportList"];
export type BackupImportStatus = Schemas["BackupImportStatus"];
export type BackupImportOrigin = Schemas["BackupImportOrigin"];
export type CreateBackupImportRequest = Schemas["CreateBackupImportRequest"];
export type PinnedRepositoriesResponse = Schemas["PinnedRepositoriesResponse"];
export type PublicRepositoryList = Schemas["PublicRepositoryList"];
/** 周期作业状态快照（运维作业面）。 */
export type MaintenanceJob = Schemas["MaintenanceJob"];

export interface PublishPolicy {
  userId: number;
  username: string;
  webLoginDisabled: boolean;
  repository: string;
  allowedPrefixes: string[];
  maxAssetsHour: number;
  maxBytesDay: number;
  maxFileBytes: number;
  immutableRelease: boolean;
}

/** 管理端可保存的服务设置；不包含部署和集群机密。 */
export interface ServiceSettings {
  anonymousAccess: boolean;
  publicUrl: string;
  upstreamTimeout: number;
  /** 允许访问的域名白名单（空数组表示不限制）；与真实后端一致按列表存储。 */
  allowedHosts: string[];
  /** 回源 Token 校验；节点本地配置。 */
  originTokenEnabled: boolean;
  originTokenHeader: string;
  originTokenValue: string;
  /** 自动备份间隔（秒），0 = 关闭；三者的 0 都是有意义的取值。 */
  backupAutoInterval: number;
  /** 保留最近 N 份自动备份，0 = 不限制份数。 */
  backupKeepLast: number;
  /** 保留最近 N 天的自动备份，0 = 不限天数。 */
  backupRetentionDays: number;
  // 运行期策略与发布准入配额。与真实后端同口径：单位是秒 / 小时 / 天 / 字节 / 条，
  // 且 0 在多数策略项上是**合法取值**（禁用作业 / 不清理 / 不限制 / 禁用缓存）。
  // 缺了这些字段，开发态的逐项保存会被 mock 丢弃 → 前端兜底成默认值 →
  // 弹出「已按后端上限调整」的错误提示，等于开发态根本验不了这个功能。
  blobGcInterval: number;
  storageCleanupInterval: number;
  backupOrphanCleanupInterval: number;
  trashGcInterval: number;
  upstreamProbeInterval: number;
  backupOrphanGraceHours: number;
  storageMetadataRetentionDays: number;
  storageTempMaxAgeHours: number;
  trashRetentionDays: number;
  trashMaxBytes: number;
  autoBlockBaseSeconds: number;
  searchTimeoutSeconds: number;
  capacityCacheTtlSeconds: number;
  /** 单仓库未完成上传条数上限；正整数，0 无关闭语义。 */
  admissionRepoPendingCount: number;
  /** 全实例未完成上传条数上限；正整数，0 无关闭语义。 */
  admissionTotalPendingCount: number;
}

/** 开发/测试态签发的固定会话令牌明文；鉴权守卫据此放行。 */
export const MOCK_TOKEN = "mock.jwt.token";
/** 第二个管理员会话，仅供审计确认并发 Mock 验收使用。 */
export const MOCK_SECOND_ADMIN_TOKEN = "mock.jwt.token:admin-2";
/** 手动触发作业的模拟执行时延（毫秒），让前端能看到 running 中间态。 */
const MOCK_JOB_RUN_MS = 1200;

interface StoredToken extends Token {
  /** 明文令牌仅签发时返回一次，此处留存以模拟“再次列表不含明文”。 */
  plaintext: string;
  /** 令牌属于创建它的用户，列表和吊销均不得跨主体访问。 */
  ownerId: number;
}

interface State {
  initialized: boolean;
  version: string;
  migrationVersion: string;
  users: User[];
  tokens: StoredToken[];
  repositories: Repository[];
  /**
   * 数据量档位克隆出的仓库名（`<seed>-v<r>`）。它们是**真实存在于 store** 的仓库
   * （不是只在响应里改名的假条目），档位切换时按这份账本回收重放。
   */
  volumeClones: string[];
  /** 上一次物化的档位倍数；1 = 仅种子。用于避免同档重复物化（也会复活被删掉的克隆）。 */
  volumeFactor: number;
  /** proxy 仓库上游连接状态（内存态，按仓库名；hosted/group 不维护）。 */
  connStatus: Record<string, ConnectionStatus>;
  acls: Record<string, AclEntry[]>;
  // 用户组与「组 × 用户」成员关系。members 的 key 是组 ID。
  userGroups: UserGroup[];
  userGroupMembers: Record<number, UserGroupMember[]>;
  assets: Record<string, AssetSummary[]>;
  migrations: MigrationTask[];
  // immutableRelease 已废弃：只读兼容字段，写入记录不再保存（读取时恒为 false）。
  publishPolicies: Record<
    string,
    Omit<PublishPolicy, "userId" | "username" | "repository" | "immutableRelease">
  >;
  seq: {
    user: number;
    token: number;
    repo: number;
    migration: number;
    operation: number;
    /** 用户组自增 ID。 */
    userGroup: number;
  };
  /** 实例级匿名访问开关（默认开）。 */
  anonymousAccessEnabled: boolean;
  /** 管理端服务设置；集群拓扑仍由部署配置决定。 */
  serviceSettings: Omit<ServiceSettings, "anonymousAccess">;
  /** 复制同步调度启停（默认开）。 */
  /**
   * 置顶仓库（迁移 0043 语义）：key 为 `global`（匿名/全局兜底）或 `user:<id>`；
   * value 为仓库 ID 数组（顺序即置顶顺序）。覆盖式写入，与后端一致。
   */
  pinned: Record<string, number[]>;
  /**
   * 调度器已注册的周期作业状态（内存态，仅运维作业面读写）。
   * 与真实后端一致：清单由"注册"决定，计数自进程启动累计（这里即 resetStore 后归零）。
   */
  maintenanceJobs: MaintenanceJob[];
}

/**
 * 种子令牌：expiresAt 按「此刻」相对偏移计算，覆盖全部四种展示状态
 * （已过期 / 7 天内临期 / 正常有效 / 未设有效期）。不能用固定日期——
 * 固定日期会随真实时间推移全部退化为「已过期」，开发态再也看不到临期与正常样例；
 * 相对时间则保证每次重置 store 后四种状态持续可查。
 */
function seedTokens(): StoredToken[] {
  const DAY_MS = 24 * 60 * 60 * 1000;
  const nowMs = Date.now();
  return [
    {
      id: 1,
      name: "ci",
      createdAt: "2026-01-03T00:00:00Z",
      plaintext: "jat_seedci",
      ownerId: 1,
      // 已过期两天：触发红色「已过期」徽标。
      expiresAt: new Date(nowMs - 2 * DAY_MS).toISOString(),
    },
    {
      id: 2,
      name: "publisher-bot",
      createdAt: "2026-01-08T09:12:00Z",
      plaintext: "jat_seedpublisherbot",
      ownerId: 1,
      // 三天后过期：触发黄色「N 天内过期」徽标。
      expiresAt: new Date(nowMs + 3 * DAY_MS).toISOString(),
    },
    {
      id: 3,
      name: "nightly-publisher",
      createdAt: "2026-01-15T02:30:00Z",
      plaintext: "jat_seednightly",
      ownerId: 1,
      // 45 天后过期：正常有效，无徽标。
      expiresAt: new Date(nowMs + 45 * DAY_MS).toISOString(),
    },
    {
      id: 4,
      name: "backup-cron",
      createdAt: "2026-01-22T03:00:00Z",
      plaintext: "jat_seedbackupcron",
      ownerId: 1,
      // 无 expiresAt：过渡期未限期的旧凭据，展示「永不过期」。
    },
  ];
}

function seed(): State {
  return {
    initialized: true,
    version: MOCK_APP_VERSION,
    migrationVersion: MOCK_MIGRATION_VERSION,
    users: [
      {
        id: 1,
        username: "admin",
        role: "admin",
        status: "active",
        webLoginDisabled: false,
        createdAt: "2026-01-01T00:00:00Z",
      },
      {
        id: 2,
        username: "developer",
        role: "user",
        status: "active",
        webLoginDisabled: false,
        createdAt: "2026-01-02T00:00:00Z",
      },
      {
        id: 3,
        username: "admin-2",
        role: "admin",
        status: "active",
        webLoginDisabled: false,
        createdAt: "2026-01-03T00:00:00Z",
      },
      // 状态多样性：停用账号 + 仅协议发布（禁 Web 登录）账号，便于核对列表的停用/受限呈现。
      {
        id: 4,
        username: "ci-runner",
        role: "user",
        status: "disabled",
        webLoginDisabled: true,
        createdAt: "2026-01-05T00:00:00Z",
      },
      {
        id: 5,
        username: "auditor",
        role: "user",
        status: "active",
        webLoginDisabled: true,
        createdAt: "2026-01-07T00:00:00Z",
      },
    ],
    tokens: seedTokens(),
    repositories: [
      {
        id: 1,
        name: "maven-releases",
        format: "maven",
        type: "hosted",
        visibility: "private",
        description: "团队 Maven release 制品库",
        online: true,
        createdAt: "2026-01-01T00:00:00Z",
        artifactCount: 1284,
        totalSize: 8589934592,
        // 配额样例——字节与制品数都设上限，用量留有约 20% 余量（管理端显示「正常」）。
        quotaBytes: 10737418240,
        quotaAssets: 2000,
      },
      {
        id: 2,
        name: "npm-proxy",
        format: "npm",
        type: "proxy",
        visibility: "public",
        remoteUrl: "https://registry.npmjs.org",
        online: true,
        createdAt: "2026-01-02T00:00:00Z",
        artifactCount: 5240,
        totalSize: 12884901888,
        // 已超限样例（5240 > 5000），用于核对管理端的超限提示与拒绝写入文案。
        quotaAssets: 5000,
      },
      {
        id: 3,
        name: "raw-hosted",
        format: "raw",
        type: "hosted",
        visibility: "private",
        online: true,
        createdAt: "2026-01-03T00:00:00Z",
        artifactCount: 82,
        totalSize: 1503238144,
        // 只设字节配额、不设制品数配额（缺省 = 不限），且用量已达 93%
        // （1.4 GiB / 1.5 GiB）→ 用于核对「接近上限」的橙色预警样式（阈值 90%）。
        quotaBytes: 1610612736,
      },
      // v0.8.0：补充仓库状态面板样例——与 dashboard 告警对应的被阻止 proxy + 状态多样性。
      // 种子总数控制在 9（PAGE_SIZE=10 内），保证新建仓库后仍出现在列表第 1 页。
      {
        id: 4,
        name: "maven-papermc",
        format: "maven",
        type: "proxy",
        visibility: "public",
        remoteUrl: "https://papermc.io/repo/v2/releases",
        online: true,
        createdAt: "2026-01-04T00:00:00Z",
        artifactCount: 980,
        totalSize: 4294967296,
      },
      {
        id: 5,
        name: "maven-central",
        format: "maven",
        type: "proxy",
        visibility: "public",
        remoteUrl: "https://repo1.maven.org/maven2",
        online: true,
        createdAt: "2026-01-04T00:00:00Z",
        artifactCount: 12480,
        totalSize: 38654706022,
        // 代理缓存保留 30 天（0/缺省 = 关闭代理缓存保留），供管理端演示保留天数表单项。
        cacheRetentionDays: 30,
      },
      {
        id: 6,
        name: "maven-airgame",
        format: "maven",
        type: "proxy",
        visibility: "public",
        remoteUrl: "https://dl.airgame.io/repository/public",
        online: true,
        createdAt: "2026-01-05T00:00:00Z",
        artifactCount: 620,
        totalSize: 2147483648,
      },
      {
        id: 7,
        name: "docker-hub",
        format: "docker",
        type: "proxy",
        visibility: "public",
        remoteUrl: "https://registry-1.docker.io",
        online: true,
        createdAt: "2026-01-05T00:00:00Z",
        artifactCount: 3860,
        totalSize: 15032385536,
      },
      {
        id: 8,
        name: "pypi-mirror",
        format: "pypi",
        type: "proxy",
        visibility: "public",
        remoteUrl: "https://pypi.org/simple",
        online: true,
        createdAt: "2026-01-06T00:00:00Z",
        artifactCount: 2140,
        totalSize: 6442450944,
      },
      {
        id: 9,
        name: "gomod-proxy",
        format: "gomod",
        type: "proxy",
        visibility: "public",
        remoteUrl: "https://proxy.golang.org",
        online: true,
        createdAt: "2026-01-06T00:00:00Z",
        artifactCount: 1730,
        totalSize: 3221225472,
      },
    ],
    // 只保留 maven-releases 一条：ACL 直接决定"普通用户可读仓库"与"私有仓库 403"的权限语义，
    // 契约测试按此断言（可读仓库数、raw-hosted 拒绝读），不宜为了列表好看而增补。
    volumeClones: [],
    volumeFactor: 1,
    acls: { "maven-releases": [{ subjectId: 2, action: "read" }] },
    // 种子留一个组，便于演示「组主体」的 ACL 与成员管理。
    userGroups: [
      {
        id: 1,
        name: "release-team",
        description: "负责发布窗口的团队",
        createdAt: "2026-01-01T00:00:00Z",
      },
    ],
    userGroupMembers: {
      // 成员必须是 store 里真实存在的用户（id 2 = developer）：加成员端点会校验这一点。
      1: [{ userId: 2, username: "developer", createdAt: "2026-01-01T00:00:00Z" }],
    },
    connStatus: {
      // 各 proxy 上游连接状态内存态——2 可用 / 3 自动阻止 / 1 半开 / 1 不可用，
      // 供列表徽章与状态面板演示。
      // 半开（HALF_OPEN）与自动阻止同属阻止态但需可区分，故种子里专门留一个被阻止仓库
      // 处于半开，让状态面板/环形图/徽章的半开分支有真数据可渲染（否则新枚举在 mock 里从不出现）。
      "npm-proxy": { status: "AVAILABLE", description: "上游可用" },
      "gomod-proxy": { status: "AVAILABLE", description: "上游可用" },
      "maven-papermc": {
        status: "HALF_OPEN",
        description: "阻止窗口已到，正在试探上游",
      },
      "maven-central": {
        status: "AUTO_BLOCKED",
        description: "上游连续不可达，已进入自动阻止窗口",
      },
      "docker-hub": { status: "AUTO_BLOCKED", description: "上游连续不可达，已进入自动阻止窗口" },
      "pypi-mirror": { status: "AUTO_BLOCKED", description: "上游连续不可达，已进入自动阻止窗口" },
      "maven-airgame": { status: "UNAVAILABLE", description: "上游暂时不可用" },
    },
    assets: {
      "maven-releases": [
        {
          path: "com/example/app/1.0.0/app-1.0.0.jar",
          size: 20480,
          hash: "1cbc8dc671bf6bff02cdb5132104dd0d08bdf2b8b89a95b68d9aaf6fe1fe1761",
          contentType: "application/java-archive",
          updatedAt: "2026-01-04T00:00:00Z",
        },
        {
          path: "com/example/app/1.0.0/app-1.0.0.pom",
          size: 512,
          hash: "ed680a8fa52ee95ef74cf9daf6d7cdaca7b4a09753de686ddfc435ae9c715c9b",
          contentType: "application/xml",
          updatedAt: "2026-01-04T00:00:00Z",
        },
        {
          path: "com/example/app/1.1.0/app-1.1.0.jar",
          size: 22528,
          hash: "e8712134d8087f4518ac45dda8d3277e4fcb70b5364fa3bb9295f91efbfd32eb",
          contentType: "application/java-archive",
          updatedAt: "2026-01-09T11:20:00Z",
        },
        {
          path: "com/example/app/1.1.0/app-1.1.0.pom",
          size: 528,
          hash: "57473262901c16971ac9c5e80746df56d83173ca2b76bc33060da74c6e6e76eb",
          contentType: "application/xml",
          updatedAt: "2026-01-09T11:20:00Z",
        },
        {
          path: "com/example/checkout/2.4.1/checkout-2.4.1.jar",
          size: 4124672,
          hash: "053b808e770b5b6fb364dd9a14fe8a48fe6c99d2738ce3ae29d7b2116c485820",
          contentType: "application/java-archive",
          updatedAt: "2026-01-12T08:41:00Z",
        },
        {
          path: "com/example/checkout/2.4.1/checkout-2.4.1.pom",
          size: 6842,
          hash: "6ebea2e581d698304487205fe1dc1565008310cd749996732d52a9f0082ff6f6",
          contentType: "application/xml",
          updatedAt: "2026-01-12T08:41:00Z",
        },
        {
          path: "com/example/payment/1.9.0/payment-1.9.0.jar",
          size: 3586112,
          hash: "b3f744c3ac81b2f81ee71181dc083742f37a836fe7281cccaf2ba32351dd3efc",
          contentType: "application/java-archive",
          updatedAt: "2026-01-18T14:05:00Z",
        },
        {
          path: "com/example/payment/1.9.0/payment-1.9.0.pom",
          size: 5917,
          hash: "13f4b91ecd5adf2074bcf8dd791aaedc1e1d73c3514b75cb2b6b74d8ff340eff",
          contentType: "application/xml",
          updatedAt: "2026-01-18T14:05:00Z",
        },
        {
          path: "com/example/maven-metadata.xml",
          size: 2184,
          hash: "dd5d5aa25ddcd7a81d6287d4e4387913baffde2e2d27d10ec24425d94e6eb8f9",
          contentType: "application/xml",
          updatedAt: "2026-01-18T14:06:00Z",
        },
        {
          path: "org/example/shared/0.9.3/shared-0.9.3.jar",
          size: 786432,
          hash: "98d9d7b7103993b4829df0865486374004a354ae0d8357d6fbd14b601f6a7988",
          contentType: "application/java-archive",
          updatedAt: "2026-01-20T10:15:00Z",
        },
        {
          path: "org/example/shared/0.9.3/shared-0.9.3.pom",
          size: 4912,
          hash: "837a064c1143d43a6afb3d590d7ebf3f73729ecaa1e590261f5d53104f06855a",
          contentType: "application/xml",
          updatedAt: "2026-01-20T10:15:00Z",
        },
      ],
      "maven-central": [
        {
          path: "org/springframework/spring-core/6.1.4/spring-core-6.1.4.jar",
          size: 1884160,
          hash: "36329256388fe22d55d4676e3480b05dd48c7c5920e16b3d573f4cb78ba0acb0",
          contentType: "application/java-archive",
          updatedAt: "2026-01-07T03:12:00Z",
        },
        {
          path: "org/springframework/spring-core/6.1.4/spring-core-6.1.4.pom",
          size: 8142,
          hash: "774a85251d32937c13b927f7a1647f000b043d8efc424f88346dffa78e8ee151",
          contentType: "application/xml",
          updatedAt: "2026-01-07T03:12:00Z",
        },
        {
          path: "org/springframework/boot/spring-boot/3.2.3/spring-boot-3.2.3.jar",
          size: 1622016,
          hash: "c6f4606b9b447278bb1009f6f34b36903c5bc65249000be978c35f37aa911c3c",
          contentType: "application/java-archive",
          updatedAt: "2026-01-08T05:44:00Z",
        },
        {
          path: "org/apache/commons/commons-lang3/3.14.0/commons-lang3-3.14.0.jar",
          size: 638976,
          hash: "f199cdea6934f44fb2533b2b42ad6505aa2df6b0cc3f972758e79298adeb9bdf",
          contentType: "application/java-archive",
          updatedAt: "2026-01-08T05:44:00Z",
        },
        {
          path: "com/google/guava/guava/33.0.0-jre/guava-33.0.0-jre.jar",
          size: 3047424,
          hash: "83db20da90aade643b38a43615f1213dc7df070131f714739f2f3461e8fac967",
          contentType: "application/java-archive",
          updatedAt: "2026-01-11T19:02:00Z",
        },
        {
          path: "org/junit/jupiter/junit-jupiter/5.10.2/junit-jupiter-5.10.2.jar",
          size: 152576,
          hash: "05762f34064779092b8a297e4fff898fdbd9a3ec96b598edc6e56d17cec174b6",
          contentType: "application/java-archive",
          updatedAt: "2026-01-14T07:31:00Z",
        },
      ],
      "npm-proxy": [
        {
          path: "lodash/-/lodash-4.17.21.tgz",
          size: 1048576,
          hash: "79ea61c0b99294ed81dfe3f3fda27ac3b06a9114d8331ac1e250fcf4a343fdcb",
          contentType: "application/gzip",
          updatedAt: "2026-01-06T12:00:00Z",
        },
        {
          path: "react/-/react-18.3.1.tgz",
          size: 312320,
          hash: "ab7f0f00c84658fc653aa912529ee01e810f6cb16ae5420e50a6ccff2884c80d",
          contentType: "application/gzip",
          updatedAt: "2026-01-06T12:01:00Z",
        },
        {
          path: "react-dom/-/react-dom-18.3.1.tgz",
          size: 1286144,
          hash: "63cc1510605b36094239fa9c8f99350ab68ab264efd4103c34e8e169977084a6",
          contentType: "application/gzip",
          updatedAt: "2026-01-06T12:01:00Z",
        },
        {
          path: "typescript/-/typescript-5.6.3.tgz",
          size: 12582912,
          hash: "3f636e4073df06cc84dc0b22c868e63624acb934c357ee7c96c2dd87e216d554",
          contentType: "application/gzip",
          updatedAt: "2026-01-10T09:22:00Z",
        },
        {
          path: "vite/-/vite-5.4.10.tgz",
          size: 2621440,
          hash: "d42b6979e3693680821e602ccdf560aa5d879d6990f285987b1649949ed56ed4",
          contentType: "application/gzip",
          updatedAt: "2026-01-10T09:23:00Z",
        },
        {
          path: "axios/-/axios-1.7.7.tgz",
          size: 528384,
          hash: "352116a932af5f30fa3ee67b4c07fa51c7d0043c920b8357a9c1a5760580e7a2",
          contentType: "application/gzip",
          updatedAt: "2026-01-13T16:48:00Z",
        },
      ],
      "docker-hub": [
        {
          path: "library/nginx/manifests/1.27-alpine",
          size: 4096,
          hash: "a1c1f751df6a47222e503ba6261a5c8b76a8c0f5e1aa7a50915d77a8f92717d6",
          contentType: "application/vnd.oci.image.manifest.v1+json",
          updatedAt: "2026-01-07T21:10:00Z",
        },
        {
          path: "library/nginx/blobs/sha256/9f1b7c1e4d2a8b3c5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d",
          size: 52428800,
          hash: "06ade8bf37bb1ed853d9dd2461d36afeed3c250c1f7538caf1a80d6193819320",
          contentType: "application/octet-stream",
          updatedAt: "2026-01-07T21:10:00Z",
        },
        {
          path: "library/redis/manifests/7.4-alpine",
          size: 3842,
          hash: "426d54a3941540d9da9659b3d83e1735147798a3e9d0188e0bda80d0a23b12bf",
          contentType: "application/vnd.oci.image.manifest.v1+json",
          updatedAt: "2026-01-09T04:35:00Z",
        },
        {
          path: "library/redis/blobs/sha256/1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a2b",
          size: 41943040,
          hash: "6a1ed0b8e00e19d0d1b0a71762fa6e39d0ebad3be846d77f8aa7fb69b66e078b",
          contentType: "application/octet-stream",
          updatedAt: "2026-01-09T04:35:00Z",
        },
        {
          path: "library/postgres/manifests/16-alpine",
          size: 4224,
          hash: "7eb084c7fdd46f2e2e26d2a917929f3fad2d68883e2246f89cb6f0c10c458c1f",
          contentType: "application/vnd.oci.image.manifest.v1+json",
          updatedAt: "2026-01-15T18:27:00Z",
        },
        {
          path: "library/postgres/blobs/sha256/2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a2b3c",
          size: 89128960,
          hash: "ad00aa9b75f500a16aa0b800e718111bb66bd250c112478539e0be94c3c5d9b6",
          contentType: "application/octet-stream",
          updatedAt: "2026-01-15T18:27:00Z",
        },
      ],
      "pypi-mirror": [
        {
          path: "packages/requests/2.32.3/requests-2.32.3-py3-none-any.whl",
          size: 131072,
          hash: "e62d9e2447f350a1f60297d03a75f743a315a13a1479307bbe3a46c105693467",
          contentType: "application/octet-stream",
          updatedAt: "2026-01-06T22:40:00Z",
        },
        {
          path: "packages/requests/2.32.3/requests-2.32.3.tar.gz",
          size: 112640,
          hash: "99a9e40585e54243e6edcb74cfcd660a7196758710a85e1dbb567a61134aa826",
          contentType: "application/gzip",
          updatedAt: "2026-01-06T22:40:00Z",
        },
        {
          path: "packages/flask/3.0.3/flask-3.0.3-py3-none-any.whl",
          size: 98304,
          hash: "54ebd9adbe71deb0ede99bc9cff45c8c62a77088b678ae80de67777654f79466",
          contentType: "application/octet-stream",
          updatedAt: "2026-01-12T11:05:00Z",
        },
        {
          path: "packages/numpy/2.1.2/numpy-2.1.2-cp312-cp312-manylinux.whl",
          size: 18874368,
          hash: "a5be53614ecff89bf9fde896229cc5774437c7af359d5fdbd17f89c9afe0e73a",
          contentType: "application/octet-stream",
          updatedAt: "2026-01-19T13:55:00Z",
        },
      ],
      "gomod-proxy": [
        {
          path: "github.com/gin-gonic/gin/@v/v1.10.0.zip",
          size: 786432,
          hash: "72316caa9195882196afb4bee4b535b9a2cc62314f6a3e1a2a5c00a265e82662",
          contentType: "application/zip",
          updatedAt: "2026-01-05T15:12:00Z",
        },
        {
          path: "github.com/gin-gonic/gin/@v/v1.10.0.mod",
          size: 4096,
          hash: "a9132f5ed8ba8e8d90320e83d146516bb9856b2f75505c5c5b828656349df67a",
          contentType: "text/plain",
          updatedAt: "2026-01-05T15:12:00Z",
        },
        {
          path: "github.com/stretchr/testify/@v/v1.9.0.zip",
          size: 524288,
          hash: "8b20ca37de061ee880868326b90497157045a91f41f3011aece05e4369e6a3f2",
          contentType: "application/zip",
          updatedAt: "2026-01-11T06:38:00Z",
        },
        {
          path: "golang.org/x/sync/@v/v0.8.0.zip",
          size: 262144,
          hash: "86967709469802a3def05d4a4b37fc080ffdc19901667cda7677ac51b943078e",
          contentType: "application/zip",
          updatedAt: "2026-01-17T20:14:00Z",
        },
      ],
      "maven-papermc": [
        {
          path: "com/destroystokyo/paper/paper-api/1.20.1-R0.1-SNAPSHOT/paper-api-1.20.1-R0.1-SNAPSHOT.jar",
          size: 2097152,
          hash: "c43e094a5d15f55a1c1414f87f1f2f204c9a3048104763ba3ba9ab01ee61a6b7",
          contentType: "application/java-archive",
          updatedAt: "2026-01-08T17:20:00Z",
        },
        {
          path: "com/destroystokyo/paper/paper-api/1.20.1-R0.1-SNAPSHOT/paper-api-1.20.1-R0.1-SNAPSHOT.pom",
          size: 6144,
          hash: "831c4357ab2782f8d558593ef049e21c33e0a5dc75416a6e69dd61539e8ee67d",
          contentType: "application/xml",
          updatedAt: "2026-01-08T17:20:00Z",
        },
        {
          path: "io/papermc/paper/paper-server/1.20.1-R0.1-SNAPSHOT/paper-server-1.20.1-R0.1-SNAPSHOT.jar",
          size: 52428800,
          hash: "1a9f67c491fbc323848b5a7aa312ea7baf759aa7f976d30b7935cc43e91c2ea1",
          contentType: "application/java-archive",
          updatedAt: "2026-01-08T17:21:00Z",
        },
      ],
      "maven-airgame": [
        {
          path: "com/airgame/api/airgame-api/2.1.0/airgame-api-2.1.0.jar",
          size: 1572864,
          hash: "76bdcbe2f4e5bc3ef3e5fccd65797db4bfc9d1bb93573668b282f44ad664040c",
          contentType: "application/java-archive",
          updatedAt: "2026-01-10T14:33:00Z",
        },
        {
          path: "com/airgame/api/airgame-api/2.1.0/airgame-api-2.1.0.pom",
          size: 3584,
          hash: "c8e9be6f03abf532dfbb55ac9d62e271a2c2ed6d8370f6312564a08de86d1afd",
          contentType: "application/xml",
          updatedAt: "2026-01-10T14:33:00Z",
        },
        {
          path: "com/airgame/core/airgame-core/2.1.0/airgame-core-2.1.0.jar",
          size: 8388608,
          hash: "5ad1b0a34bc24762731e9ce37af563add2fefd6fe1215679005e62afb0bd298f",
          contentType: "application/java-archive",
          updatedAt: "2026-01-10T14:34:00Z",
        },
      ],
      "raw-hosted": [
        {
          path: "docs/release-notes-2.4.1.md",
          size: 18432,
          hash: "456da5a4748d3f84166838d9d8d50bb93a5b07018412bc0e2992e7dfc568bb1c",
          contentType: "text/markdown",
          updatedAt: "2026-01-13T10:02:00Z",
        },
        {
          path: "configs/production/app.yaml",
          size: 4096,
          hash: "d0585de88e5814efb63a0852ff0e13be5d8031247ceedb07370b0f123ee4d9dc",
          contentType: "application/yaml",
          updatedAt: "2026-01-16T07:45:00Z",
        },
        {
          path: "artifacts/installer/2.4.1/setup.exe",
          size: 41943040,
          hash: "e148f0e2888d886e29b0ef709a460af9add5f53d46a07bdb01d598de26fb8f88",
          contentType: "application/octet-stream",
          updatedAt: "2026-01-21T09:18:00Z",
        },
        {
          path: "artifacts/installer/2.4.1/setup.exe.sha256",
          size: 64,
          hash: "6d91ed186a9fe2089952f8ac00bed4d1564dd61b5c5172247bc1bfebf7ff5da5",
          contentType: "text/plain",
          updatedAt: "2026-01-21T09:18:00Z",
        },
      ],
    },
    migrations: [],
    publishPolicies: {},
    seq: { user: 5, token: 4, repo: 9, migration: 0, operation: 0, userGroup: 1 },
    anonymousAccessEnabled: true,
    // 种子置顶：全局置顶 maven-central 与 npm-proxy（均为 public，公开页据此展示置顶）。
    // key 口径：`global` 为全局/匿名兜底，`user:<id>` 为某登录用户的私有置顶（默认无）。
    pinned: { global: [5, 2] },
    serviceSettings: {
      publicUrl: "https://repo.example.com",
      upstreamTimeout: 30,
      allowedHosts: [],
      originTokenEnabled: false,
      originTokenHeader: "",
      originTokenValue: "",
      // 间隔刻意给 0（关闭）——这是最容易被"空值兜底"写法吞掉的值，
      // 让 mock 默认就落在该分支上，摘要必须显示"已关闭"而不是默认档位。
      backupAutoInterval: 0,
      backupKeepLast: 7,
      backupRetentionDays: 30,
      // 运行期策略与发布准入配额使用后端默认值。
      blobGcInterval: 86400,
      storageCleanupInterval: 86400,
      backupOrphanCleanupInterval: 86400,
      trashGcInterval: 86400,
      upstreamProbeInterval: 60,
      backupOrphanGraceHours: 1,
      storageMetadataRetentionDays: 7,
      storageTempMaxAgeHours: 24,
      trashRetentionDays: 7,
      trashMaxBytes: 2 * 1024 ** 3,
      autoBlockBaseSeconds: 40,
      searchTimeoutSeconds: 10,
      capacityCacheTtlSeconds: 30,
      admissionRepoPendingCount: 4096,
      admissionTotalPendingCount: 32768,
    },
    // 与后端已注册的作业一一对应（blob-gc / storage-cleanup，默认间隔均为每日一次）。
    // 覆盖两种展示分支：blob-gc 执行过且最近一次失败（lastError 有值），
    // storage-cleanup 从未执行过（三个可空字段为 null）。
    maintenanceJobs: [
      {
        name: "blob-gc",
        intervalSeconds: 86400,
        running: false,
        runs: 3,
        failures: 1,
        lastStartedAt: "2026-01-05T02:00:00Z",
        lastFinishedAt: "2026-01-05T02:00:03Z",
        lastError: "扫描活动目录失败：磁盘不可读",
      },
      {
        name: "storage-cleanup",
        intervalSeconds: 86400,
        running: false,
        runs: 0,
        failures: 0,
        lastStartedAt: null,
        lastFinishedAt: null,
        lastError: null,
      },
    ],
  };
}

let state: State = seed();

/** 观测数据的快照通道：各端点独立计数，互不干扰。 */
export type SnapshotChannel = "dashboard" | "host" | "download-clients";

/**
 * 快照序号：每次对应端点被请求时递增，驱动一个确定性抖动。
 *
 * 存在的意义：mock 数值若恒定，点页眉刷新后画面没有任何变化，就无法判断刷新是否真的
 * 生效。序号让每次刷新都产生可见的数据变动。
 *
 * **两点约束**：
 * 1. 各端点**独立计数**——同一个页面里先发的列表请求不该吃掉仪表盘的基线序号；
 * 2. **序号 0 是确定性基线快照**，契约测试与前端断言都基于它，因此 `resetStore`
 *    必须把所有通道一并归零，否则同一文件内的后续用例会拿到抖动后的值而断言失败。
 */
const snapshotTicks: Record<SnapshotChannel, number> = {
  dashboard: 0,
  host: 0,
  "download-clients": 0,
};

/** 取某通道的当前快照序号并前移；该通道首次调用恒返回 0（基线快照）。 */
export function nextSnapshotTick(channel: SnapshotChannel): number {
  const current = snapshotTicks[channel];
  snapshotTicks[channel] = current + 1;
  return current;
}

/**
 * 以快照序号为种子的确定性抖动：返回 `[-amplitude, amplitude]` 的整数，序号 0 恒为 0。
 * 用确定性哈希而非 Math.random，保证同一快照序号内多次渲染结果一致（不闪烁）。
 */
export function snapshotJitter(tick: number, salt: number, amplitude: number): number {
  if (tick === 0 || amplitude === 0) return 0;
  const noise = Math.sin(tick * 12.9898 + salt * 78.233) * 43758.5453;
  const unit = noise - Math.floor(noise);
  return Math.round((unit * 2 - 1) * amplitude);
}

/** 重置为初始种子数据；测试用例间隔离状态时调用。 */
export function resetStore(): void {
  state = seed();
  snapshotTicks.dashboard = 0;
  snapshotTicks.host = 0;
  resetObservabilityStore();
  // 种子重建后按当前档位重新物化，避免"档位是大量、store 只剩种子"的不一致。
  reconcileVolumeRepositories(mockVolumeFactor());
}

/** 清空 user 表并复位为未初始化，用于验收“空库自举”路径。 */
export function emptyStore(): void {
  state = seed();
  state.users = [];
  state.tokens = [];
  state.initialized = false;
  state.migrations = [];
  state.seq = { user: 0, token: 0, repo: 3, migration: 0, operation: 0, userGroup: 0 };
  reconcileVolumeRepositories(mockVolumeFactor());
}

function nowIso(): string {
  return new Date().toISOString();
}

/** 固定生命周期夹具仅服务开发态预览和测试，不改变默认空迁移种子。 */
function migrationLifecycleFixtures(): MigrationTask[] {
  const plan: MigrationPlan = {
    repositories: [{ name: "maven-releases", format: "maven", type: "hosted", estimatedAssets: 2 }],
    warnings: [],
    stats: { repositoryCount: 1, estimatedAssets: 2 },
    estimated: true,
  };
  const createdAt = "2026-08-26T00:00:00Z";
  return [
    {
      id: 1,
      status: "planned",
      sourceType: "online_rest",
      conflictPolicy: "skip",
      createdAt,
      updatedAt: createdAt,
      plan,
    },
    {
      id: 2,
      status: "running",
      sourceType: "offline_dir",
      conflictPolicy: "skip",
      createdAt,
      updatedAt: createdAt,
      startedAt: createdAt,
      plan,
    },
    {
      id: 3,
      status: "failed",
      sourceType: "online_rest",
      conflictPolicy: "skip",
      createdAt,
      updatedAt: createdAt,
      startedAt: createdAt,
      finishedAt: createdAt,
      errorMessage: "迁移执行失败，未完成项可在失败明细中查看",
      plan,
    },
    {
      id: 4,
      status: "cancelled",
      sourceType: "offline_bundle",
      conflictPolicy: "skip",
      createdAt,
      updatedAt: createdAt,
      startedAt: createdAt,
      finishedAt: createdAt,
      errorMessage: "用户取消",
      plan,
    },
    {
      id: 5,
      status: "completed",
      sourceType: "online_rest",
      conflictPolicy: "skip",
      createdAt,
      updatedAt: createdAt,
      startedAt: createdAt,
      finishedAt: createdAt,
      plan,
    },
  ];
}

function pageSlice<T>(items: T[], page: number, pageSize: number): T[] {
  const start = (page - 1) * pageSize;
  return items.slice(start, start + pageSize);
}

type MockAssetOperationTarget = {
  type:
    "raw_path" | "maven_version" | "maven_artifact" | "npm_package" | "npm_version" | "asset_path";
  path: string;
};

type MockAssetOperation = {
  action: "delete" | "move" | "rename";
  targets: MockAssetOperationTarget[];
  destinationPath?: string;
  newPath?: string;
};

function normalizedPath(path: string): string {
  return path.replace(/^\/+|\/+$/g, "");
}

/** 转义正则元字符：仓库名允许 `+.` 等字符，拼进 RegExp 前必须转义。 */
function escapeRegExp(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

// 动作由三档扩为六档，而 devmock 的仓库守卫仍只判三档（细化动作的
// 门控目前只在后端 domain 层），因此 `accessRank` 按**六档全量**给出排名：
// 未在本表里显式登记的档位（publish / delete / acl_manage）各自独立，
// 取比 read 更低的 rank 0 会让它们互相放行，故给它们单独一档——只有完全相同的
// 动作、或更高位的管理档（write / admin）才能满足。
//
// `satisfies` 在这里是**契约漂移的编译期护栏**：契约一旦新增动作而本表漏登记，
// 这行会因键缺失编译失败，而不是在运行期把未知动作静默当成"无权"。
const accessRank = {
  publish: 0,
  delete: 0,
  acl_manage: 0,
  read: 1,
  write: 2,
  admin: 3,
} as const satisfies Record<AclEntry["action"], number>;

function canAccessRepository(
  name: string,
  subjectId: number,
  action: keyof typeof accessRank,
): boolean | null {
  const repository = state.repositories.find((item) => item.name === name);
  if (!repository) return null;
  if (action === "read" && repository.visibility === "public") {
    return subjectId !== 0 || state.anonymousAccessEnabled;
  }
  if (subjectId === 0) return false;
  const granted = (state.acls[name] ?? []).find((item) => item.subjectId === subjectId);
  // 三档之间存在"高档蕴含低档"（write ≥ read、admin ≥ 全部），
  // 而细化档（publish / delete / acl_manage）彼此独立：授予其一不得顺带拿到另一档，
  // 这与后端 satisfyingGrants 的口径一致——故只有 rank 严格更高、或动作完全相同才放行。
  if (!granted) return false;
  const grantedRank = accessRank[granted.action];
  const wantedRank = accessRank[action];
  if (granted.action === action || (action === "publish" && granted.action === "write"))
    return true;
  // admin（最高档）蕴含全部；其余档位只有"严格更高且不在独立档集合内"才蕴含。
  return granted.action === "admin" || (wantedRank > 0 && grantedRank > wantedRank);
}

/**
 * 数据量档位物化（实现见 `store.reconcileVolumeRepositories` 的说明）：把种子仓库展开成
 * **真实存在**的克隆仓库，让「列表里有的东西」都能被按名接口解析。
 *
 * 触发点只有两个：模块加载时按当前档位对账一次、`subscribeMockConsole` 收到档位变更时对账。
 * 不做在请求里（曾经这么干过）：深链直接进仓库详情页时第一条请求就是按名查询
 * （`/usage`、`/tree`），而列表请求可能还没发出来 → 竞态 404。
 */
function reconcileVolumeRepositories(factor: number): void {
  if (state.volumeFactor === factor) return;
  // 1) 回收上一轮克隆。
  for (const clone of state.volumeClones) {
    state.repositories = state.repositories.filter((r) => r.name !== clone);
    delete state.acls[clone];
    delete state.assets[clone];
    delete state.connStatus[clone];
  }
  state.volumeClones = [];
  state.volumeFactor = factor;
  if (factor <= 1) return;
  // 2) 从当前种子（此刻 repositories 里只剩种子）物化。
  const seeds = [...state.repositories];
  for (let round = 1; round < factor; round += 1) {
    for (const seed of seeds) {
      const name = `${seed.name}-v${round}`;
      state.repositories.push({ ...seed, id: seed.id + round * 1_000_000, name });
      const assets = state.assets[seed.name];
      if (assets) {
        state.assets[name] = assets.map((asset) => ({ ...asset }));
      }
      const conn = state.connStatus[seed.name];
      if (conn) {
        state.connStatus[name] = { ...conn };
      }
      const acl = state.acls[seed.name];
      if (acl) {
        state.acls[name] = acl.map((entry) => ({ ...entry }));
      }
      state.volumeClones.push(name);
    }
  }
}

function targetAssetPaths(assets: AssetSummary[], target: MockAssetOperationTarget): string[] {
  const path = normalizedPath(target.path);
  if (!path) return [];
  switch (target.type) {
    case "asset_path":
      return assets.filter((asset) => asset.path === path).map((asset) => asset.path);
    case "raw_path":
    case "maven_version":
    case "maven_artifact":
    case "npm_package":
    case "npm_version":
      return assets
        .filter((asset) => asset.path === path || asset.path.startsWith(`${path}/`))
        .map((asset) => asset.path);
  }
}

function searchTokens(query: string): string[] {
  return query.match(/(?:[^\s"]+|"[^"]*")+/g) ?? [];
}

/** 命中行：仓库 format 一并带上——包级聚合的坐标解析要按仓库格式门控（规格 §3.2）。 */
type SearchMatch = AssetSummary & { repository: string; format: string };

/**
 * 解析搜索表达式并返回命中集合 / 仓库分面 / 普通关键词。
 *
 * 抽出来的原因：文件级列表（`searchAssets`）与包级聚合（`searchPackages`）必须共享
 * **同一套**筛选口径，否则 mock 里会出现"树里的文件与列表条数对不上"这种假 bug。
 */
function collectSearchMatches(
  query: string,
  allowedRepositories?: readonly string[],
): {
  matches: SearchMatch[];
  facets: Map<string, number>;
  terms: string[];
} {
  const tokens = searchTokens(query);
  const repos = new Set<string>();
  const excludedRepos = new Set<string>();
  const formats = new Set<string>();
  const extensions = new Set<string>();
  const excludedExtensions = new Set<string>();
  const versions = new Set<string>();
  const excludedVersions = new Set<string>();
  const terms: string[] = [];
  const excludedTerms: string[] = [];
  for (const rawToken of tokens) {
    const token = rawToken.replace(/^"|"$/g, "");
    if (token.startsWith("repo:")) repos.add(token.slice("repo:".length));
    else if (token.startsWith("-repo:")) excludedRepos.add(token.slice("-repo:".length));
    else if (token.startsWith("format:")) formats.add(token.slice("format:".length));
    else if (token.startsWith("ext:")) extensions.add(token.slice("ext:".length));
    else if (token.startsWith("-ext:")) excludedExtensions.add(token.slice("-ext:".length));
    else if (token.startsWith("version:")) versions.add(token.slice("version:".length));
    else if (token.startsWith("-version:")) excludedVersions.add(token.slice("-version:".length));
    else if (token.startsWith("-")) excludedTerms.push(token.slice(1).toLowerCase());
    else terms.push(token.toLowerCase());
  }
  const allowed = allowedRepositories ? new Set(allowedRepositories) : null;
  const all: SearchMatch[] = state.repositories
    .filter((repo) => !allowed || allowed.has(repo.name))
    .flatMap((repo) =>
      (state.assets[repo.name] ?? []).map((asset) => ({
        repository: repo.name,
        format: repo.format,
        ...asset,
      })),
    );
  const matches = all.filter((asset) => {
    const path = asset.path.toLowerCase();
    const extension = asset.path.split(".").at(-1) ?? "";
    // 版本过滤与后端同口径：取坐标解析出的版本段，**严格相等**（不是子串包含）。
    // 解析不出版本（如 raw 仓库）时视为无版本，只在有 version: 条件时被排除。
    const assetVersion = parseCoordinates(asset)?.version ?? "";
    return (
      (repos.size === 0 || repos.has(asset.repository)) &&
      !excludedRepos.has(asset.repository) &&
      (formats.size === 0 || formats.has(asset.format)) &&
      (extensions.size === 0 || extensions.has(extension)) &&
      !excludedExtensions.has(extension) &&
      (versions.size === 0 || versions.has(assetVersion)) &&
      !excludedVersions.has(assetVersion) &&
      terms.every((term) => path.includes(term)) &&
      excludedTerms.every((term) => !path.includes(term))
    );
  });
  const facets = new Map<string, number>();
  for (const asset of matches) {
    facets.set(asset.repository, (facets.get(asset.repository) ?? 0) + 1);
  }
  return { matches, facets, terms };
}

/**
 * suggest 候选的稳定序：候选值长度（rune 数）升序 → 字典序升序。
 *
 * 长度按 rune 而不是 UTF-16 码元：中文候选按码元算会与「短候选优先」的直觉相反。
 * 字典序用 `<` 比较（码元序），与后端 Go 的字节序一致，且只依赖候选值本身——
 * 不依赖命中行的遍历顺序，因此同一输入每次调用得到同一顺序。
 */
function sortSuggestions<T extends { value: string }>(items: T[]): T[] {
  return items.sort(
    (left, right) =>
      [...left.value].length - [...right.value].length ||
      (left.value < right.value ? -1 : left.value > right.value ? 1 : 0),
  );
}

/**
 * 把解析出的坐标转成「可直接作为搜索词命中该包」的候选值。
 *
 * Maven 的展示坐标是 `group:artifact`，而 asset.path 里存在的是 `group/artifact/...`——
 * 含 `:` 的坐标当关键词搜索是 0 命中，因此取 `:` 之后的部分（artifact）。
 * npm 的坐标本身就是包名，原样返回。
 * 解析不出坐标的行（`kind=file` 的降级伪包）返回空串，调用方据此跳过：它们的「包」
 * 维度就是仓库名，已由仓库名候选覆盖。
 */
function suggestPackageValue(coordinates: Coordinates): string {
  if (coordinates.kind === "file") {
    return "";
  }
  if (coordinates.kind === "maven") {
    const separator = coordinates.coordinate.lastIndexOf(":");
    if (separator >= 0 && separator < coordinates.coordinate.length - 1) {
      return coordinates.coordinate.slice(separator + 1);
    }
  }
  return coordinates.coordinate;
}

/** MD-2 状态合并——offline 优先覆盖为 OFFLINE；hosted 不返回；online 的 proxy 返回内存态。 */
function statusFor(repo: Repository): ConnectionStatus | undefined {
  if (repo.type === "hosted") {
    return undefined;
  }
  if (repo.online === false) {
    return { status: "OFFLINE", description: "已手动离线" };
  }
  return state.connStatus[repo.name] ?? { status: "READY", description: "尚未探测" };
}

/**
 * normalizeNegativeCacheTtl 把负缓存 TTL 归一成「要么是仓库级覆盖、要么继承全局」。
 *
 * 职责分层（#B5-8）：
 * - 合法性（0..3600、-1 仅更新 proxy、hosted/group 不得携带）由 msw 的
 *   `validateRepoNegativeCacheTtl` 在入口判 400，那一层才负责让前端的错误分支可见；
 * - 本函数只是域状态的**兜底归一**，避免任何调用方（含测试直连 store）把越界值写进状态。
 *   因此这里返回 undefined 表示「不设字段（继承全局）」，不代表「请求被接受」。
 */
function normalizeNegativeCacheTtl(value: number | undefined): number | undefined {
  if (value === undefined) {
    return undefined;
  }
  if (!Number.isFinite(value) || value < 0 || value > 3600) {
    return undefined;
  }
  return value;
}

/** 为仓库响应附加连接状态（不修改内部数据）。 */
function decorate(repo: Repository): Repository {
  const status = statusFor(repo);
  return status ? { ...repo, connectionStatus: status } : { ...repo };
}

export const store = {
  status(): StatusInfo {
    return {
      version: state.version,
      ready: true,
      initialized: state.initialized,
      migrationVersion: state.migrationVersion,
      userCount: state.users.length,
      bootstrapAllowed: !state.initialized && state.users.length === 0,
      // 开发环境不接真实 IdP，登录入口保持隐藏（真实 OIDC 流程需顶层跳转，MSW 拦不到）。
      oidcEnabled: false,
    };
  },

  isInitialized(): boolean {
    return state.initialized;
  },

  /** 空库自举：仅在未初始化时创建首个管理员。返回创建的用户或 null（已初始化）。 */
  bootstrap(username: string): User | null {
    if (state.initialized || state.users.length > 0) {
      return null;
    }
    const user: User = {
      id: ++state.seq.user,
      username,
      role: "admin",
      status: "active",
      webLoginDisabled: false,
      createdAt: nowIso(),
    };
    state.users.push(user);
    state.initialized = true;
    return user;
  },

  /** 登录：校验用户名存在且启用即视为成功（口令在 mock 中不校验）。 */
  login(username: string): User | null {
    const user = state.users.find((u) => u.username === username && u.status === "active");
    return user ?? null;
  },

  listUsers(page: number, pageSize: number): { items: User[]; total: number } {
    return { items: pageSlice(state.users, page, pageSize), total: state.users.length };
  },

  findUser(id: number): User | undefined {
    return state.users.find((u) => u.id === id);
  },

  getPublishPolicy(userId: number, repository: string): PublishPolicy | null {
    const user = state.users.find((item) => item.id === userId);
    const repo = state.repositories.find(
      (item) => item.name === repository && item.type === "hosted",
    );
    if (!user || !repo) return null;
    const saved = state.publishPolicies[`${userId}:${repository}`];
    return {
      userId,
      username: user.username,
      webLoginDisabled: user.webLoginDisabled,
      repository,
      allowedPrefixes: saved?.allowedPrefixes ?? [],
      maxAssetsHour: saved?.maxAssetsHour ?? 0,
      maxBytesDay: saved?.maxBytesDay ?? 0,
      maxFileBytes: saved?.maxFileBytes ?? 0,
      // 只读兼容字段：契约保留该键，但不再可写，恒为 false。
      immutableRelease: false,
    };
  },

  setPublishPolicy(
    userId: number,
    repository: string,
    // immutableRelease 已废弃：只读兼容字段，写入路径不再接受（与真实后端一致）。
    patch: Omit<PublishPolicy, "userId" | "username" | "repository" | "immutableRelease">,
  ): PublishPolicy | null {
    const user = state.users.find((item) => item.id === userId);
    if (
      !user ||
      !state.repositories.some((item) => item.name === repository && item.type === "hosted")
    ) {
      return null;
    }
    user.webLoginDisabled = patch.webLoginDisabled;
    state.publishPolicies[`${userId}:${repository}`] = {
      webLoginDisabled: patch.webLoginDisabled,
      allowedPrefixes: [...patch.allowedPrefixes],
      maxAssetsHour: patch.maxAssetsHour,
      maxBytesDay: patch.maxBytesDay,
      maxFileBytes: patch.maxFileBytes,
    };
    return this.getPublishPolicy(userId, repository);
  },

  /**
   * 批量应用同一份发布策略。与真实后端同源：先对全部仓库做统一预校验，
   * 任一仓库不存在（missing）或不是 hosted（notHosted）即整体拒绝，不写任何仓库。
   */
  setPublishPolicies(
    userId: number,
    repositories: string[],
    patch: Omit<PublishPolicy, "userId" | "username" | "repository" | "immutableRelease">,
  ): {
    results: { repository: string; ok: boolean; error?: string }[];
    missing?: string;
    notHosted?: string;
  } | null {
    const user = state.users.find((item) => item.id === userId);
    if (!user) return null;
    const names = [...new Set(repositories.map((name) => name.trim()).filter(Boolean))];
    for (const name of names) {
      const repo = state.repositories.find((item) => item.name === name);
      if (!repo) return { results: [], missing: name };
      if (repo.type !== "hosted") return { results: [], notHosted: name };
    }
    const results = names.map((name) => {
      this.setPublishPolicy(userId, name, patch);
      return { repository: name, ok: true };
    });
    return { results };
  },

  createUser(username: string, role: User["role"]): User | null {
    if (state.users.some((u) => u.username === username)) {
      return null;
    }
    const user: User = {
      id: ++state.seq.user,
      username,
      role,
      status: "active",
      webLoginDisabled: false,
      createdAt: nowIso(),
    };
    state.users.push(user);
    return user;
  },

  updateUser(
    id: number,
    patch: Partial<Pick<User, "role" | "status" | "webLoginDisabled">>,
  ): User | null {
    const user = state.users.find((u) => u.id === id);
    if (!user) {
      return null;
    }
    if (patch.role) {
      user.role = patch.role;
    }
    if (patch.status) {
      user.status = patch.status;
    }
    if (patch.webLoginDisabled !== undefined) {
      user.webLoginDisabled = patch.webLoginDisabled;
    }
    return user;
  },

  deleteUser(id: number): boolean {
    const before = state.users.length;
    state.users = state.users.filter((u) => u.id !== id);
    return state.users.length < before;
  },

  // —— 用户组——

  listUserGroups(page: number, pageSize: number): { items: UserGroup[]; total: number } {
    return { items: pageSlice(state.userGroups, page, pageSize), total: state.userGroups.length };
  },

  findUserGroup(id: number): UserGroup | undefined {
    return state.userGroups.find((g) => g.id === id);
  },

  /** 新建组；组名冲突返回 null（调用方转 409）。 */
  createUserGroup(name: string, description: string): UserGroup | null {
    if (state.userGroups.some((g) => g.name === name)) {
      return null;
    }
    const group: UserGroup = {
      id: ++state.seq.userGroup,
      name,
      description,
      createdAt: nowIso(),
    };
    state.userGroups.push(group);
    state.userGroupMembers[group.id] = [];
    return group;
  },

  /** 空串表示不改该字段（与契约 UpdateUserGroupRequest 同义）。 */
  updateUserGroup(id: number, patch: { name?: string; description?: string }): UserGroup | null {
    const group = state.userGroups.find((g) => g.id === id);
    if (!group) return null;
    if (patch.name) {
      group.name = patch.name;
    }
    if (patch.description) {
      group.description = patch.description;
    }
    return group;
  },

  /** 删组：同时撤掉该组在全部仓库上的 ACL 授权（组都没了，授权必须失效）。 */
  deleteUserGroup(id: number): boolean {
    const before = state.userGroups.length;
    state.userGroups = state.userGroups.filter((g) => g.id !== id);
    if (state.userGroups.length === before) {
      return false;
    }
    delete state.userGroupMembers[id];
    for (const [repo, entries] of Object.entries(state.acls)) {
      const kept = entries.filter((entry) => entry.subjectGroupId !== id);
      state.acls[repo] = kept;
    }
    return true;
  },

  listUserGroupMembers(id: number): { items: UserGroupMember[] } {
    return { items: state.userGroupMembers[id] ?? [] };
  },

  /** 加入成员；用户不存在或已在组内返回 null。 */
  addUserGroupMember(id: number, userId: number): UserGroupMember | null {
    const members = state.userGroupMembers[id];
    if (!members) return null;
    const user = state.users.find((u) => u.id === userId);
    if (!user || members.some((m) => m.userId === userId)) {
      return null;
    }
    const member: UserGroupMember = { userId, username: user.username, createdAt: nowIso() };
    members.push(member);
    return member;
  },

  removeUserGroupMember(id: number, userId: number): boolean {
    const members = state.userGroupMembers[id];
    if (!members) return false;
    const before = members.length;
    state.userGroupMembers[id] = members.filter((m) => m.userId !== userId);
    return members.length < before;
  },

  listTokens(ownerId: number): { items: Token[] } {
    // 列表不含明文：仅回显契约字段，规避明文泄漏。
    return {
      items: state.tokens
        .filter((token) => token.ownerId === ownerId)
        .map((token) => ({
          id: token.id,
          name: token.name,
          createdAt: token.createdAt,
          expiresAt: token.expiresAt,
        })),
    };
  },

  machineTokenOwner(plaintext: string): User | undefined {
    if (!plaintext) return undefined;
    const token = state.tokens.find((item) => item.plaintext === plaintext);
    return token ? state.users.find((user) => user.id === token.ownerId) : undefined;
  },

  isMachineToken(plaintext: string): boolean {
    return this.machineTokenOwner(plaintext) !== undefined;
  },

  createToken(ownerId: number, name: string, expiresDays?: number): TokenCreated {
    const id = ++state.seq.token;
    const plaintext = `jat_${Math.random().toString(36).slice(2, 12)}`;
    // 契约口径：expiresDays 缺省按 30 天、上限 90 天。mock 只镜像默认值口径；
    // 超限校验属于后端职责，前端有效期档位恒在契约范围内，不在 mock 里重复实现校验。
    const days = typeof expiresDays === "number" ? expiresDays : 30;
    const expiresAt = new Date(Date.now() + days * 24 * 60 * 60 * 1000).toISOString();
    const created: StoredToken = { id, name, createdAt: nowIso(), plaintext, ownerId, expiresAt };
    state.tokens.push(created);
    return { id, name, token: plaintext, createdAt: created.createdAt, expiresAt };
  },

  deleteToken(id: number, ownerId: number): boolean {
    const before = state.tokens.length;
    state.tokens = state.tokens.filter((token) => token.id !== id || token.ownerId !== ownerId);
    return state.tokens.length < before;
  },

  /**
   * 数据量档位：把种子仓库**物化**成真实的克隆仓库（`<name>-v<r>`，id 偏移 `r*1_000_000`），
   * 并复制各自的制品树 / 连接状态 / ACL，使所有按名查询（详情、树、清单、ACL、用量、
   * 上传、清理、删除）都能命中。
   *
   * 为什么不沿用「只放大列表响应」的 `scaleList` 做法：那样列表里会出现 store 中并不存在的
   * 仓库，用户点进去后所有按名接口一律 404「仓库不存在」——本方法就是为了消灭这类假条目。
   *
   * 幂等且可回收：档位不变时直接返回（避免同档重复物化，也不会复活已被删除的克隆）；
   * 档位变化时先按账本回收上一轮克隆，再从当前种子重新物化；factor ≤ 1 即只留种子。
   *
   * 局限（有意为之）：克隆是物化时的一份快照，之后对种子做可见性 / 在线状态 / 内容变更
   * 不会自动传播到已存在的克隆；切换档位会按最新种子重建。
   */
  reconcileVolumeRepositories(factor: number): void {
    reconcileVolumeRepositories(factor);
  },

  listRepositories(page: number, pageSize: number): { items: Repository[]; total: number } {
    return {
      items: pageSlice(state.repositories, page, pageSize).map(decorate),
      total: state.repositories.length,
    };
  },

  listAccessibleRepositories(
    subjectId: number,
    page: number,
    pageSize: number,
  ): { items: Repository[]; total: number } {
    const readable = state.repositories.filter((repository) =>
      canAccessRepository(repository.name, subjectId, "read"),
    );
    return {
      items: pageSlice(readable, page, pageSize).map((repository) => ({ ...repository })),
      total: readable.length,
    };
  },

  /** 匿名可读仓库列表（mock 近似：public 即匿名可读）。 */
  listAnonymousRepositories(
    page: number,
    pageSize: number,
  ): { items: Repository[]; total: number } {
    const readable = state.repositories.filter((r) => r.visibility === "public");
    return {
      items: pageSlice(readable, page, pageSize).map((repository) => ({ ...repository })),
      total: readable.length,
    };
  },

  /** 匿名访问全局开关。 */
  anonymousAccess(): boolean {
    return state.anonymousAccessEnabled;
  },

  // —— 置顶仓库（迁移 0043 语义：用户级 + 全局兜底）——

  /** 置顶作用域键：null 表示全局。 */
  pinnedKey(userId: number | null): string {
    return userId === null ? "global" : `user:${userId}`;
  },

  /** 读取某作用域的置顶仓库 ID（按置顶顺序，过滤已被删除的仓库）。 */
  pinnedIds(userId: number | null): number[] {
    const ids = state.pinned[this.pinnedKey(userId)] ?? [];
    return ids.filter((id) => state.repositories.some((r) => r.id === id));
  },

  /** 覆盖式写入某作用域的置顶：去重保序；任一 ID 不存在时返回 null（不改动既有置顶）。 */
  setPinned(userId: number | null, ids: number[]): number[] | null {
    const ordered: number[] = [];
    for (const id of ids) {
      if (!ordered.includes(id)) ordered.push(id);
    }
    if (ordered.some((id) => !state.repositories.some((r) => r.id === id))) {
      return null;
    }
    state.pinned[this.pinnedKey(userId)] = ordered;
    return [...ordered];
  },

  /** 置顶响应的通用组装：ID 顺序保留，名字按当前主名实时解析（已删仓库跳过）。 */
  pinnedResponse(userId: number | null): PinnedRepositoriesResponse {
    const repositoryIds: number[] = [];
    const names: string[] = [];
    for (const id of this.pinnedIds(userId)) {
      const repo = state.repositories.find((r) => r.id === id);
      if (!repo) continue;
      repositoryIds.push(id);
      names.push(repo.name);
    }
    return { repositoryIds, names };
  },

  /** 全局置顶中**匿名可读**（public）的仓库名，供公开列表携带。 */
  globalPinnedNames(): string[] {
    return this.pinnedIds(null)
      .map((id) => state.repositories.find((r) => r.id === id))
      .filter((repo): repo is Repository => repo !== undefined && repo.visibility === "public")
      .map((repo) => repo.name);
  },

  setAnonymousAccess(enabled: boolean): boolean {
    state.anonymousAccessEnabled = enabled;
    return state.anonymousAccessEnabled;
  },

  /** 读取管理端可编辑的服务设置，不返回部署或同步凭据。 */
  settings(): ServiceSettings {
    return { anonymousAccess: state.anonymousAccessEnabled, ...state.serviceSettings };
  },

  /** 保存管理端服务设置；同步间隔保持只读，不由设置页写入。
   *
   * 整体展开而不是逐字段赋值：ServiceSettings 新增字段（如运行期策略与发布准入配额）
   * 时逐字段写法会被静默落下——保存返回 200 却回显旧值，前端只能报
   * 「已按后端上限调整」这种误导提示。展开后新增字段自动持久化。 */
  updateSettings(patch: Omit<ServiceSettings, never>): ServiceSettings {
    state.anonymousAccessEnabled = patch.anonymousAccess;
    const { anonymousAccess: _dropped, ...rest } = patch;
    void _dropped;
    state.serviceSettings = { ...state.serviceSettings, ...rest };
    return this.settings();
  },

  // —— 存储治理运维作业面（admin）——

  /** 周期作业清单（返回副本，避免调用方直接改内部态）。 */
  maintenanceJobs(): MaintenanceJob[] {
    return state.maintenanceJobs.map((job) => ({ ...job }));
  },

  /**
   * 手动触发一次作业。
   * 返回 "not_found" 表示名称未注册；返回 "running" 表示作业正在执行（与后端 409 口径一致）；
   * 其余情况立即置位 running / runs / lastStartedAt，并在 MOCK_JOB_RUN_MS 后模拟执行完成。
   */
  runMaintenanceJob(name: string): MaintenanceJob | "not_found" | "running" {
    const job = state.maintenanceJobs.find((item) => item.name === name);
    if (!job) {
      return "not_found";
    }
    if (job.running) {
      return "running";
    }
    job.running = true;
    job.runs += 1;
    job.lastStartedAt = nowIso();
    // 模拟执行完成：只在同一份 store 快照上回填，避免用例重置后新旧状态互相污染。
    const snapshot = state;
    setTimeout(() => {
      if (state !== snapshot) {
        return;
      }
      const current = state.maintenanceJobs.find((item) => item.name === name);
      if (!current) {
        return;
      }
      // 本轮模拟为成功：running 归位并清空 lastError（与后端"最近一次成功则 lastError 为空"一致）。
      current.running = false;
      current.lastFinishedAt = nowIso();
      current.lastError = undefined;
    }, MOCK_JOB_RUN_MS);
    return { ...job };
  },

  findRepository(name: string): Repository | undefined {
    const repo =
      state.repositories.find((r) => r.name === name) ??
      state.repositories.find((r) => (r.aliases ?? []).includes(name));
    return repo ? decorate(repo) : undefined;
  },

  createRepository(
    input: Pick<Repository, "name" | "format" | "type"> & {
      visibility?: Repository["visibility"];
      description?: string;
      remoteUrl?: string;
      outboundProxyId?: number;
      negativeCacheTtlSeconds?: number;
      members?: string[];
      aliases?: string[];
      quotaBytes?: number;
      quotaAssets?: number;
      cacheRetentionDays?: number;
    },
  ): Repository | null {
    if (state.repositories.some((r) => r.name === input.name)) {
      return null;
    }
    const repo: Repository = {
      id: ++state.seq.repo,
      name: input.name,
      format: input.format,
      type: input.type,
      visibility: input.visibility ?? "private",
      online: true,
      createdAt: nowIso(),
    };
    if (input.description) {
      repo.description = input.description;
    }
    if (input.remoteUrl) {
      repo.remoteUrl = input.remoteUrl;
    }
    if (input.outboundProxyId !== undefined && input.outboundProxyId > 0) {
      repo.outboundProxyId = input.outboundProxyId;
      // outboundProxyName 不在这里赋值：代理池是 msw.ts 的模块级状态，
      // store 看不到它。名称由 msw 的仓库响应装饰阶段统一补全（见 msw.ts 的 decorateRepoOutboundProxyName），
      // 这样 create/update/list 各路径都能拿到一致的只读展示字段（#2）。
    }
    const createdTtl = normalizeNegativeCacheTtl(input.negativeCacheTtlSeconds);
    if (createdTtl !== undefined) {
      repo.negativeCacheTtlSeconds = createdTtl;
    }
    if (input.members && input.members.length > 0) {
      repo.members = input.members;
    }
    if (input.aliases && input.aliases.length > 0) {
      repo.aliases = input.aliases;
    }
    // 存储配额（0/缺省 = 不限）。不限时不写键，与后端"零值即不限"的回显一致。
    if (input.quotaBytes !== undefined && input.quotaBytes > 0) {
      repo.quotaBytes = input.quotaBytes;
    }
    if (input.quotaAssets !== undefined && input.quotaAssets > 0) {
      repo.quotaAssets = input.quotaAssets;
    }
    // 代理缓存保留天数（0/缺省 = 关闭），语义同配额——不限/关闭时不写键。
    if (input.cacheRetentionDays !== undefined && input.cacheRetentionDays > 0) {
      repo.cacheRetentionDays = input.cacheRetentionDays;
    }
    state.repositories.push(repo);
    return decorate(repo);
  },

  updateRepository(
    name: string,
    patch: {
      visibility?: Repository["visibility"];
      description?: string;
      remoteUrl?: string;
      outboundProxyId?: number;
      negativeCacheTtlSeconds?: number;
      members?: string[];
      aliases?: string[];
      quotaBytes?: number;
      quotaAssets?: number;
      cacheRetentionDays?: number;
    },
  ): Repository | null {
    const repo = state.repositories.find((r) => r.name === name);
    if (!repo) {
      return null;
    }
    if (patch.visibility) {
      repo.visibility = patch.visibility;
    }
    // description 传空串表示清空。
    if (patch.description !== undefined) {
      repo.description = patch.description;
    }
    if (patch.remoteUrl !== undefined) {
      repo.remoteUrl = patch.remoteUrl;
    }
    if (patch.outboundProxyId !== undefined) {
      if (patch.outboundProxyId > 0) {
        repo.outboundProxyId = patch.outboundProxyId;
      } else {
        delete repo.outboundProxyId;
      }
    }
    if (patch.negativeCacheTtlSeconds !== undefined) {
      const patchTtl = normalizeNegativeCacheTtl(patch.negativeCacheTtlSeconds);
      if (patchTtl === undefined) {
        // -1（或其它负数）= 恢复继承全局：删除键，与后端 Update 语义一致。
        delete repo.negativeCacheTtlSeconds;
      } else {
        repo.negativeCacheTtlSeconds = patchTtl;
      }
    }
    if (patch.members !== undefined) {
      repo.members = patch.members;
    }
    // 别名覆盖式更新：空数组表示清空（与后端 Update 语义一致）。
    if (patch.aliases !== undefined) {
      repo.aliases = patch.aliases;
    }
    // 配额是局部补丁语义——缺省表示不修改，传 0 表示改为不限（清掉键）。
    if (patch.quotaBytes !== undefined) {
      if (patch.quotaBytes > 0) {
        repo.quotaBytes = patch.quotaBytes;
      } else {
        delete repo.quotaBytes;
      }
    }
    if (patch.quotaAssets !== undefined) {
      if (patch.quotaAssets > 0) {
        repo.quotaAssets = patch.quotaAssets;
      } else {
        delete repo.quotaAssets;
      }
    }
    // 代理缓存保留天数同样按局部补丁处理——缺省不修改，传 0 表示关闭（清掉键）。
    if (patch.cacheRetentionDays !== undefined) {
      if (patch.cacheRetentionDays > 0) {
        repo.cacheRetentionDays = patch.cacheRetentionDays;
      } else {
        delete repo.cacheRetentionDays;
      }
    }
    return decorate(repo);
  },

  /** 重命名仓库：成功后旧名自动登记为别名（与后端语义一致）。
   *  返回 null 表示仓库不存在；返回 "conflict" 表示新名与既有主名/别名冲突。 */
  renameRepository(name: string, newName: string): Repository | null | "conflict" {
    const repo = state.repositories.find((r) => r.name === name);
    if (!repo) {
      return null;
    }
    if (newName !== name) {
      for (const other of state.repositories) {
        if (other.name === newName || (other.aliases ?? []).includes(newName)) {
          return "conflict";
        }
      }
    }
    if (newName !== name) {
      repo.aliases = [...new Set([...(repo.aliases ?? []), name])];
      repo.name = newName;
    }
    return decorate(repo);
  },

  /** 设置仓库 online/offline（节点本地运维状态，不参与复制）。 */
  setOnline(name: string, online: boolean): Repository | null {
    const repo = state.repositories.find((r) => r.name === name);
    if (!repo) {
      return null;
    }
    repo.online = online;
    return decorate(repo);
  },

  /** 手动重测 proxy 仓库上游连接（仅 online proxy）。mock 视上游恒可达，
   *  重测后置为 AVAILABLE 并返回最新状态；非 proxy/offline 返回 null。 */
  recheckConnection(name: string): ConnectionStatus | null {
    const repo = state.repositories.find((r) => r.name === name);
    if (!repo || repo.type !== "proxy" || repo.online === false) {
      return null;
    }
    const status: ConnectionStatus = { status: "AVAILABLE", description: "上游可用" };
    state.connStatus[name] = status;
    return status;
  },

  deleteRepository(name: string): boolean {
    const before = state.repositories.length;
    // 档位克隆（`<name>-v<r>`）是种子的派生物：种子删掉后它们必须一起消失，
    // 否则列表里会留下点击即 404 的孤儿。
    const clonePattern = new RegExp(`^${escapeRegExp(name)}-v\\d+$`);
    const doomed = state.repositories
      .filter((r) => r.name === name || clonePattern.test(r.name))
      .map((r) => r.name);
    state.repositories = state.repositories.filter((r) => !doomed.includes(r.name));
    for (const doomedName of doomed) {
      delete state.acls[doomedName];
      delete state.assets[doomedName];
      delete state.connStatus[doomedName];
    }
    state.volumeClones = state.volumeClones.filter((clone) => !doomed.includes(clone));
    return state.repositories.length < before;
  },

  getAcl(name: string): AclEntry[] | null {
    if (!state.repositories.some((r) => r.name === name)) {
      return null;
    }
    return state.acls[name] ?? [];
  },

  setAcl(name: string, items: AclEntry[]): AclEntry[] | null {
    if (!state.repositories.some((r) => r.name === name)) {
      return null;
    }
    state.acls[name] = items;
    return items;
  },

  canAccess(name: string, subjectId: number, action: keyof typeof accessRank): boolean | null {
    return canAccessRepository(name, subjectId, action);
  },

  readableRepositoryNames(subjectId: number): string[] {
    return state.repositories
      .filter((repository) => canAccessRepository(repository.name, subjectId, "read"))
      .map((repository) => repository.name);
  },

  /** 列出仓库制品（分页 + 可选路径前缀过滤），仓库不存在返回 null。 */
  listAssets(name: string, prefix: string, page: number, pageSize: number): AssetList | null {
    if (!state.repositories.some((r) => r.name === name)) {
      return null;
    }
    const all = (state.assets[name] ?? [])
      .filter((a) => (prefix ? a.path.startsWith(prefix) : true))
      .sort((a, b) => a.path.localeCompare(b.path));
    return { items: pageSlice(all, page, pageSize), total: all.length };
  },

  /** 按目录懒加载——返回指定前缀下当前层的目录（全路径带尾斜杠）与文件，仓库不存在返回 null。 */
  listDirectory(
    name: string,
    prefix: string,
  ): { directories: string[]; files: AssetSummary[] } | null {
    if (!state.repositories.some((r) => r.name === name)) {
      return null;
    }
    const dirs = new Set<string>();
    const files: AssetSummary[] = [];
    for (const asset of state.assets[name] ?? []) {
      if (prefix && !asset.path.startsWith(prefix)) {
        continue;
      }
      const rest = asset.path.slice(prefix.length);
      const slash = rest.indexOf("/");
      if (slash >= 0) {
        dirs.add(prefix + rest.slice(0, slash + 1));
      } else {
        files.push(asset);
      }
    }
    return {
      directories: [...dirs].sort(),
      files: files.sort((a, b) => a.path.localeCompare(b.path)),
    };
  },

  /** 开发态 Raw 协议上传：仅登记树展示所需的制品摘要。 */
  putRawAsset(
    name: string,
    path: string,
    size: number,
    contentType: string,
  ): AssetSummary | "conflict" | null {
    const repo = state.repositories.find((item) => item.name === name);
    const normalized = normalizedPath(path);
    if (!repo || !normalized) {
      return null;
    }
    if (repo.format !== "raw" || repo.type !== "hosted") {
      return "conflict";
    }
    const asset: AssetSummary = {
      path: normalized,
      size,
      hash: `mock-${normalized.replaceAll("/", "-")}`,
      contentType: contentType || "application/octet-stream",
      updatedAt: nowIso(),
    };
    const assets = (state.assets[name] ??= []);
    const existing = assets.findIndex((item) => item.path === normalized);
    if (existing >= 0) {
      assets[existing] = asset;
    } else {
      assets.push(asset);
    }
    return asset;
  },

  /** 开发态 Raw 协议删除：仅支持 Raw hosted 的单一路径。 */
  deleteRawAsset(name: string, path: string): boolean | "conflict" | null {
    const repo = state.repositories.find((item) => item.name === name);
    const normalized = normalizedPath(path);
    if (!repo || !normalized) {
      return null;
    }
    if (repo.format !== "raw" || repo.type !== "hosted") {
      return "conflict";
    }
    const assets = state.assets[name] ?? [];
    const index = assets.findIndex((item) => item.path === normalized);
    if (index < 0) {
      return false;
    }
    assets.splice(index, 1);
    return true;
  },

  /** 开发态统一资产操作：先在副本上规划，全部通过后一次替换内存态。 */
  previewDelete(name: string, targets?: MockAssetOperationTarget[]) {
    const repo = state.repositories.find((item) => item.name === name);
    if (!repo) return null;
    const all = state.assets[name] ?? [];
    const chosen = targets
      ? new Set(targets.flatMap((target) => targetAssetPaths(all, target)))
      : undefined;
    const rows = chosen ? all.filter((row) => chosen.has(row.path)) : all;
    return {
      repository: name,
      type: repo.type,
      format: repo.format,
      aliases: targets ? [] : (repo.aliases ?? []),
      aclCount: targets ? 0 : (this.getAcl(name)?.length ?? 0),
      paths: rows.map((row) => row.path),
      rewrites: [],
      deleted: rows.length,
      bytes: rows.reduce((sum, row) => sum + row.size, 0),
      revision: "a".repeat(64),
    };
  },

  applyAssetOperation(
    name: string,
    operation: MockAssetOperation,
  ): { operationId: string; affected: number } | "conflict" | "invalid" | null {
    const repo = state.repositories.find((item) => item.name === name);
    if (!repo) {
      return null;
    }
    if (
      repo.type !== "hosted" ||
      operation.targets.length === 0 ||
      operation.targets.length > 500
    ) {
      return "invalid";
    }
    const assets = state.assets[name] ?? [];
    const selected = new Set<string>();
    for (const target of operation.targets) {
      const paths = targetAssetPaths(assets, target);
      if (paths.length === 0) {
        return "conflict";
      }
      for (const path of paths) {
        selected.add(path);
      }
    }
    if (selected.size === 0) {
      return "conflict";
    }
    if (selected.size > 500) {
      return "invalid";
    }
    if (operation.action === "delete") {
      state.assets[name] = assets.filter((asset) => !selected.has(asset.path));
      return { operationId: `mock-operation-${++state.seq.operation}`, affected: selected.size };
    }
    if (repo.format !== "raw" || operation.targets.some((target) => target.type !== "raw_path")) {
      return "invalid";
    }
    if (operation.action === "rename" && operation.targets.length !== 1) {
      return "invalid";
    }
    const destination = normalizedPath(
      operation.action === "move" ? (operation.destinationPath ?? "") : (operation.newPath ?? ""),
    );
    if (!destination) {
      return "invalid";
    }
    const replacements = new Map<string, string>();
    for (const target of operation.targets) {
      const sourcePath = normalizedPath(target.path);
      const targetPaths = targetAssetPaths(assets, target);
      const directoryTarget = targetPaths.some((path) => path.startsWith(`${sourcePath}/`));
      for (const path of targetPaths) {
        const next =
          operation.action === "rename"
            ? directoryTarget
              ? `${destination}/${path.slice(sourcePath.length + 1)}`
              : destination
            : directoryTarget
              ? `${destination}/${sourcePath}/${path.slice(sourcePath.length + 1)}`
              : `${destination}/${path.slice(path.lastIndexOf("/") + 1)}`;
        replacements.set(path, next);
      }
    }
    const occupied = new Set(
      assets.filter((asset) => !selected.has(asset.path)).map((asset) => asset.path),
    );
    const replacementPaths = [...replacements.values()];
    if (
      new Set(replacementPaths).size !== replacementPaths.length ||
      replacementPaths.some((path) => occupied.has(path))
    ) {
      return "conflict";
    }
    state.assets[name] = assets.map((asset) => {
      const replacement = replacements.get(asset.path);
      return replacement ? { ...asset, path: replacement, updatedAt: nowIso() } : asset;
    });
    return { operationId: `mock-operation-${++state.seq.operation}`, affected: selected.size };
  },

  /** 开发态 Maven 清理：只移除无 Jar 的版本目录，保留元数据目录。 */
  cleanupEmptyMavenArtifacts(name: string): number | "conflict" | null {
    const repo = state.repositories.find((item) => item.name === name);
    if (!repo) {
      return null;
    }
    if (repo.format !== "maven" || repo.type !== "hosted") {
      return "conflict";
    }
    const assets = state.assets[name] ?? [];
    const versions = new Map<string, AssetSummary[]>();
    for (const asset of assets) {
      if (asset.path.includes("maven-metadata.xml")) continue;
      const slash = asset.path.lastIndexOf("/");
      if (slash <= 0) continue;
      const versionPath = asset.path.slice(0, slash);
      versions.set(versionPath, [...(versions.get(versionPath) ?? []), asset]);
    }
    const emptyPaths = new Set<string>();
    for (const versionAssets of versions.values()) {
      if (!versionAssets.some((asset) => asset.path.endsWith(".jar"))) {
        for (const asset of versionAssets) emptyPaths.add(asset.path);
      }
    }
    if (emptyPaths.size > 0) {
      state.assets[name] = assets.filter((asset) => !emptyPaths.has(asset.path));
    }
    return emptyPaths.size;
  },

  /** 开发态搜索：复用现有表达式字段，提供路径筛选、排序、分页与仓库聚合。 */
  searchAssets(
    query: string,
    sort: string,
    order: "asc" | "desc",
    page: number,
    pageSize: number,
    allowedRepositories?: readonly string[],
  ): {
    items: { repository: string; path: string; size: number; hash: string; updatedAt: string }[];
    total: number;
    facets: { repository: string; count: number }[];
  } {
    const { matches, facets } = collectSearchMatches(query, allowedRepositories);
    const direction = order === "desc" ? -1 : 1;
    matches.sort((left, right) => {
      const leftValue =
        sort === "name"
          ? (left.path.split("/").at(-1) ?? "")
          : sort === "repo"
            ? left.repository
            : sort === "size"
              ? left.size
              : sort === "updated"
                ? left.updatedAt
                : left.path;
      const rightValue =
        sort === "name"
          ? (right.path.split("/").at(-1) ?? "")
          : sort === "repo"
            ? right.repository
            : sort === "size"
              ? right.size
              : sort === "updated"
                ? right.updatedAt
                : right.path;
      return typeof leftValue === "number" && typeof rightValue === "number"
        ? (leftValue - rightValue) * direction
        : String(leftValue).localeCompare(String(rightValue)) * direction;
    });
    return {
      items: pageSlice(matches, page, pageSize).map(
        ({ repository, path, size, hash, updatedAt }) => ({
          repository,
          path,
          size,
          hash,
          updatedAt,
        }),
      ),
      total: matches.length,
      facets: [...facets.entries()]
        .map(([repository, count]) => ({ repository, count }))
        .sort(
          (left, right) =>
            right.count - left.count || left.repository.localeCompare(right.repository),
        ),
    };
  },

  /**
   * 开发态包级聚合（的 `group_by=package`）：与 `searchAssets` 共享命中集合，
   * 按规格 §3.2–§3.5 聚成包 / 版本 / 文件三级结构。
   *
   * `scanned` 是参与聚合的行数；与生产协议一致， `truncated` 恒为 false。
   */
  searchPackages(
    query: string,
    allowedRepositories?: readonly string[],
    params = new URLSearchParams(),
  ) {
    const { matches, terms } = collectSearchMatches(query, allowedRepositories);
    const sources = params.getAll("source"),
      repo = params.get("repository");
    const selected = matches.filter((f) => {
      const c = parseCoordinates(f);
      return (
        (!repo || repo === f.repository) &&
        (!sources.length || sources.includes(f.repository)) &&
        (!params.has("package_kind") || params.get("package_kind") === c.kind) &&
        (!params.has("coordinate") ||
          params.get("coordinate") === (c.kind === "file" ? f.path : c.coordinate)) &&
        (!params.has("package_version") || params.get("package_version") === c.version) &&
        (params.get("hide_snapshots") !== "true" || !c.version.endsWith("-SNAPSHOT"))
      );
    });
    const packets = buildSearchPackages(
      selected,
      terms,
      params.get("package_scope") === "repository",
    );
    const by = params.get("sort"),
      dir = params.get("order") === "desc" ? -1 : 1;
    if (by && params.get("order") !== "relevance") {
      const field = (p: MockSearchPackage) =>
        by === "updated"
          ? p.latestUpdatedAt
          : by === "repo"
            ? (p.repositories[0] ?? "")
            : p.coordinate;
      packets.sort(
        (a, b) =>
          dir * field(a).localeCompare(field(b)) || a.coordinate.localeCompare(b.coordinate),
      );
    }
    const size = Math.min(100, Math.max(1, Number(params.get("page_size")) || 20)),
      start = Math.max(0, (Number(params.get("page")) - 1) * size);
    const packages = packets.slice(start, start + size);
    for (const p of packages) {
      const from = Math.max(0, ((Number(params.get("member_page")) || 1) - 1) * 100);
      let skip = from < p.fileCount ? from : 0,
        remain = 100;
      if (p.files) p.files = p.files.slice(skip, skip + remain);
      p.versions = p.versions.filter((v) => {
        const original = v.files.length;
        v.files = v.files.slice(skip, skip + remain);
        skip = Math.max(0, skip - original);
        remain -= v.files.length;
        return v.files.length > 0;
      });
    }
    return { packages, scanned: selected.length, packageTotal: packets.length };
  },

  /**
   * 开发态搜索建议（`GET /api/v1/search/suggest`）：仓库名与包名两类候选。
   *
   * 口径与后端一致，细节见 docs/API.md 的 suggest 小节：
   *   - `q` trim 后为空 → 空候选（不是 400：suggest 是高频被动调用，空输入是常态）；
   *   - `limit` 缺省 10、夹取到 [1, 20]，非正数回落缺省，**一律不报错**；
   *   - 仓库名候选优先占位（更短、且用户常拿它做 `repo:` 限定），剩余名额给包名；
   *   - 类内按「候选值长度（rune 数）升序 → 字典序升序」排序，类间恒为仓库在前——
   *     因此合并结果**不是**全局有序的（仓库候选 `zzz-repo` 会排在包名候选中 `abc` 之前）。
   *     这条顺序只依赖候选值本身，不依赖命中行的遍历顺序，同一输入的候选顺序稳定；
   *   - 跨类去重：某个包名恰好等于某个仓库名时只保留仓库候选；
   *   - `allowedRepositories` 为 undefined 表示不限（管理员），否则只在该集合内取候选——
   *     无 `read` 权限的仓库**连名字都不出现**。
   *
   * 包名候选的抽取**复用**包级聚合的坐标解析（parseCoordinates），不另写一套规则：
   * Maven 取 `group:artifact` 里 `:` 之后的部分（含 `:` 的坐标当关键词搜是 0 命中），
   * npm 直接取包名，解析不出坐标的（`file` 降级条目）不产出候选。
   * 只有输入含**普通关键词**时才扫包名候选：只输入 `-sources` / `ext:jar` / `repo:x`
   * 时把整仓路径当候选池扫一遍，给出的都是无关包名。
   */
  searchSuggest(
    query: string,
    allowedRepositories: readonly string[] | undefined,
    limit: number,
  ): { type: "package" | "repository"; value: string }[] {
    type Suggestion = { type: "package" | "repository"; value: string };
    const q = query.trim();
    if (!q) {
      return [];
    }
    const capped = limit <= 0 ? 10 : Math.min(limit, 20);
    const allowed = allowedRepositories ? new Set(allowedRepositories) : null;
    const needle = q.toLowerCase();
    const repoCandidates: Suggestion[] = state.repositories
      .filter((repository) => !allowed || allowed.has(repository.name))
      .filter((repository) => repository.name.toLowerCase().includes(needle))
      .map((repository) => ({ type: "repository", value: repository.name }));
    sortSuggestions(repoCandidates);
    const out = repoCandidates.slice(0, capped);
    const remain = capped - out.length;
    if (remain === 0) {
      return out;
    }
    // 没有正向关键词就没有候选驱动条件，直接返回仓库名候选。
    if (searchTermsOf(q).length === 0) {
      return out;
    }
    const used = new Set(out.map((item) => item.value));
    const seen = new Set<string>();
    const packageCandidates: Suggestion[] = [];
    for (const match of collectSearchMatches(q, allowedRepositories).matches) {
      const value = suggestPackageValue(parseCoordinates(match));
      if (!value || used.has(value) || seen.has(value)) {
        continue;
      }
      seen.add(value);
      packageCandidates.push({ type: "package", value });
    }
    sortSuggestions(packageCandidates);
    out.push(...packageCandidates.slice(0, remain));
    return out;
  },

  /** Maven 网页上传——登记主文件/pom/metadata 及各自校验和的 asset 摘要。
   * 仓库不存在返回 null；非 maven hosted 返回 "conflict"。 */
  uploadMavenArtifact(
    name: string,
    groupId: string,
    artifactId: string,
    version: string,
    packaging: string,
    size: number,
  ):
    | { repository: string; groupId: string; artifactId: string; version: string; files: string[] }
    | "conflict"
    | null {
    const repo = state.repositories.find((r) => r.name === name);
    if (!repo) {
      return null;
    }
    if (repo.format !== "maven" || repo.type !== "hosted") {
      return "conflict";
    }
    const artifactDir = `${groupId.replaceAll(".", "/")}/${artifactId}`;
    const versionDir = `${artifactDir}/${version}`;
    const bases: { path: string; size: number; contentType: string }[] = [
      {
        path: `${versionDir}/${artifactId}-${version}.${packaging}`,
        size,
        contentType: "application/java-archive",
      },
    ];
    if (packaging !== "pom") {
      bases.push({
        path: `${versionDir}/${artifactId}-${version}.pom`,
        size: 512,
        contentType: "application/xml",
      });
    }
    bases.push({
      path: `${artifactDir}/maven-metadata.xml`,
      size: 256,
      contentType: "application/xml",
    });

    const now = new Date().toISOString();
    const list = (state.assets[name] ??= []);
    const files: string[] = [];
    for (const base of bases) {
      for (const entry of [
        base,
        { path: `${base.path}.md5`, size: 32, contentType: "text/plain" },
        { path: `${base.path}.sha1`, size: 40, contentType: "text/plain" },
      ]) {
        const summary: AssetSummary = {
          path: entry.path,
          size: entry.size,
          hash: "f0e1d2c3b4a5f0e1d2c3b4a5f0e1d2c3b4a5f0e1d2c3b4a5f0e1d2c3b4a5f0e1",
          contentType: entry.contentType,
          updatedAt: now,
        };
        const idx = list.findIndex((a) => a.path === entry.path);
        if (idx >= 0) {
          list[idx] = summary;
        } else {
          list.push(summary);
        }
        files.push(entry.path);
      }
    }
    return { repository: name, groupId, artifactId, version, files };
  },

  /** 据仓库 format/type 与对外基址组装客户端接入片段，仓库不存在返回 null。 */
  usage(name: string, baseURL: string): UsageInfo | null {
    const repo = state.repositories.find((r) => r.name === name);
    if (!repo) {
      return null;
    }
    // usage 带出描述，供匿名详情页页头展示。
    return {
      format: repo.format,
      type: repo.type,
      ...(repo.description ? { description: repo.description } : {}),
      repositoryUrl:
        baseURL +
        (repo.format === "npm" ? "/npm/" : "/repository/") +
        usageSegment(repo.name) +
        "/",
      snippets: buildUsage(repo, baseURL),
    };
  },

  listMigrations(page: number, pageSize: number): { items: MigrationTask[]; total: number } {
    const sorted = [...state.migrations].sort((a, b) => b.id - a.id);
    return { items: pageSlice(sorted, page, pageSize), total: state.migrations.length };
  },

  /** 装载完整生命周期预览夹具，供开发态手动验收与页面测试调用。 */
  seedMigrationLifecycleFixtures(): void {
    state.migrations = migrationLifecycleFixtures();
    state.seq.migration = state.migrations.length;
  },

  /** normal 场景首次读取时提供固定任务，后续写操作保持同一内存态。 */
  ensureMigrationLifecycleFixtures(): void {
    if (state.migrations.length === 0) {
      this.seedMigrationLifecycleFixtures();
    }
  },

  findMigration(id: number): MigrationTask | undefined {
    return state.migrations.find((m) => m.id === id);
  },

  createMigration(input: {
    sourceType: MigrationTask["sourceType"];
    sourceConfig?: MigrationSourceConfig;
    sourceAuth?: MigrationSourceAuth;
    credentialRef?: string;
    conflictPolicy?: MigrationTask["conflictPolicy"];
    plan?: MigrationPlan;
  }): MigrationTask {
    const now = nowIso();
    const task: MigrationTask = {
      id: ++state.seq.migration,
      status: "planned",
      sourceType: input.sourceType,
      conflictPolicy: input.conflictPolicy ?? "skip",
      createdAt: now,
      updatedAt: now,
    };
    const sourceConfig = safeMigrationSourceConfig(input.sourceConfig);
    if (sourceConfig) {
      task.sourceConfig = sourceConfig;
    }
    const sourceAuthType = migrationSourceAuthType(input.sourceAuth);
    if (sourceAuthType) {
      task.sourceAuthType = sourceAuthType;
    }
    if (input.credentialRef) {
      task.credentialRef = input.credentialRef;
    }
    if (input.plan) {
      task.plan = input.plan;
    }
    state.migrations.push(task);
    return task;
  },

  startMigration(
    id: number,
    includeRepositories?: string[],
  ): MigrationTask | "not_found" | "conflict" {
    const task = state.migrations.find((m) => m.id === id);
    if (!task) {
      return "not_found";
    }
    if (task.status !== "planned") {
      return "conflict";
    }
    // 可选收窄 plan
    if (includeRepositories && includeRepositories.length > 0 && task.plan) {
      const allow = new Set(includeRepositories);
      task.plan = {
        ...task.plan,
        repositories: task.plan.repositories.filter((r) => allow.has(r.name)),
      };
    }
    task.status = "running";
    task.startedAt = nowIso();
    task.updatedAt = nowIso();
    return task;
  },

  resumeMigration(id: number): MigrationTask | "not_found" | "conflict" {
    const task = state.migrations.find((m) => m.id === id);
    if (!task) {
      return "not_found";
    }
    if (task.status !== "failed" && task.status !== "cancelled") {
      return "conflict";
    }
    task.status = "running";
    task.startedAt = task.startedAt ?? nowIso();
    task.updatedAt = nowIso();
    delete task.errorMessage;
    return task;
  },

  cancelMigration(id: number): MigrationTask | "not_found" | "conflict" {
    const task = state.migrations.find((m) => m.id === id);
    if (!task) {
      return "not_found";
    }
    if (task.status !== "planned" && task.status !== "running") {
      return "conflict";
    }
    task.status = "cancelled";
    task.finishedAt = nowIso();
    task.updatedAt = nowIso();
    task.errorMessage = "用户取消";
    return task;
  },

  migrationReport(id: number): MigrationReport | null {
    const task = state.migrations.find((m) => m.id === id);
    if (!task) {
      return null;
    }
    const failed = task.status === "failed";
    const completed = task.status === "completed";
    return {
      taskId: task.id,
      status: task.status,
      sourceType: task.sourceType,
      conflictPolicy: task.conflictPolicy,
      startedAt: task.startedAt,
      finishedAt: task.finishedAt,
      totals: {
        copied: completed ? 2 : failed ? 1 : 0,
        skipped: 0,
        failed: failed ? 1 : 0,
        ...(task.status === "running" ? { found: 2, processed: 1, total: 2, percent: 50 } : {}),
      },
      ...(failed
        ? {
            failures: [
              {
                repo: "maven-releases",
                path: "com/example/app/1.0.0/app-1.0.0.jar",
                error: "制品校验失败",
              },
            ],
          }
        : {}),
      cutover: {
        checklist: [
          "将 CI / 客户端 registry 指向本 JianArtifact 实例",
          "将源 Nexus 置为只读（或断开写入）",
          "执行 finalize 增量补齐切换窗口新增制品",
        ],
        delta: null,
      },
      raw: {},
    };
  },

  finalizeMigration(id: number): MigrationTask | "not_found" | "conflict" {
    const task = state.migrations.find((m) => m.id === id);
    if (!task) {
      return "not_found";
    }
    if (task.status !== "completed") {
      return "conflict";
    }
    task.updatedAt = nowIso();
    return task;
  },

  /** discover：同步假计划并落库 planned。 */
  discoverMigration(input: {
    sourceType: MigrationTask["sourceType"];
    sourceConfig?: MigrationSourceConfig;
    sourceAuth?: MigrationSourceAuth;
    credentialRef?: string;
    conflictPolicy?: MigrationTask["conflictPolicy"];
  }): { taskId: number; plan: MigrationPlan } {
    const plan: MigrationPlan = {
      repositories: [
        { name: "maven-releases", format: "maven", type: "hosted", estimatedAssets: 2 },
        { name: "npm-hosted", format: "npm", type: "hosted", estimatedAssets: 1 },
      ],
      warnings: ["docker 仓库已忽略"],
      stats: { repositoryCount: 2, estimatedAssets: 3 },
      estimated: true,
    };
    const task = this.createMigration({
      sourceType: input.sourceType,
      sourceConfig: input.sourceConfig,
      sourceAuth: input.sourceAuth,
      credentialRef: input.credentialRef,
      conflictPolicy: input.conflictPolicy,
      plan,
    });
    return { taskId: task.id, plan };
  },
};

function safeMigrationSourceConfig(input: unknown): MigrationSourceConfig | undefined {
  if (!input || typeof input !== "object") {
    return undefined;
  }
  const config = input as Record<string, unknown>;
  if (typeof config.url === "string") {
    return { url: config.url };
  }
  if (typeof config.sourceRef === "string") {
    return { sourceRef: config.sourceRef };
  }
  if (typeof config.path === "string") {
    return { path: config.path };
  }
  return undefined;
}

function migrationSourceAuthType(input: unknown): MigrationSourceAuthType | undefined {
  if (!input || typeof input !== "object") {
    return undefined;
  }
  const type = (input as { type?: unknown }).type;
  return type === "anonymous" || type === "basic" || type === "bearer" ? type : undefined;
}

/** buildUsage 依仓库 format/type 与对外基址组装接入片段（与后端 domain 层一致）。
 *  片段顺序、分组（group）与工具（tool）必须与 `apps/server/internal/domain/usage.go` 对齐——
 *  使用说明按分组折叠、在组内用下拉切换工具，mock 与后端不一致会让契约测试与界面断言都失真。 */
function usageSegment(name: string) {
  return encodeURIComponent(name).replace(
    /[!'()*]/g,
    (c) => "%" + c.charCodeAt(0).toString(16).toUpperCase(),
  );
}
function usageId(name: string) {
  return /^[a-zA-Z0-9_.-]+$/.test(name) && !name.startsWith("jian-encoded-")
    ? name
    : "jian-encoded-" +
        Array.from(new TextEncoder().encode(name), (b) => b.toString(16).padStart(2, "0")).join("");
}

function buildUsage(repo: Repository, base: string): UsageSnippet[] {
  const writable = repo.type === "hosted";
  const repoURL = `${base}/repository/${usageSegment(repo.name)}`;
  if (repo.format === "maven") {
    const snippets: UsageSnippet[] = [
      {
        title: "认证（~/.m2/settings.xml）",
        description: "在 <servers> 中配置凭据。",
        code: `<server>\n  <id>${usageId(repo.name)}</id>\n  <username>YOUR_USER</username>\n  <password>YOUR_TOKEN</password>\n</server>`,
        group: "auth",
        tool: "maven",
      },
      // gradle.properties 与 DSL 无关：Groovy / Kotlin 两种 DSL 各给一份相同凭据片段，
      // 让任一 Gradle 变体的视图自包含（与后端 usage.go 一致）。
      {
        title: "认证（~/.gradle/gradle.properties）",
        description: "为 Gradle 配置同一组凭据，避免把口令写进构建脚本。",
        code: `repoUser=<user>\nrepoPassword=<token>`,
        group: "auth",
        tool: "gradle",
      },
      {
        title: "认证（~/.gradle/gradle.properties）",
        description: "为 Gradle 配置同一组凭据，避免把口令写进构建脚本。",
        code: `repoUser=<user>\nrepoPassword=<token>`,
        group: "auth",
        tool: "gradle-kts",
      },
      {
        title: "解析依赖（pom.xml）",
        description: "在 <repositories> 中声明该仓库。",
        code: `<repository>\n  <id>${usageId(repo.name)}</id>\n  <url>${repoURL}</url>\n</repository>`,
        group: "resolve",
        tool: "maven",
      },
      {
        title: "解析依赖（Gradle）",
        description: "在 build.gradle 的 repositories 块中添加仓库（Groovy DSL）。",
        code: `// build.gradle\nrepositories {\n    maven {\n        url = uri("${repoURL}")\n        credentials {\n            username = "<user>"\n            password = "<token>"\n        }\n    }\n}`,
        group: "resolve",
        tool: "gradle",
      },
      {
        title: "解析依赖（Gradle Kotlin DSL）",
        description: "在 build.gradle.kts 的 repositories 块中添加仓库（Kotlin DSL）。",
        code: `// build.gradle.kts\nrepositories {\n    maven {\n        url = uri("${repoURL}")\n        credentials {\n            username = "<user>"\n            password = "<token>"\n        }\n    }\n}`,
        group: "resolve",
        tool: "gradle-kts",
      },
      {
        title: "解析依赖（sbt）",
        description: "在 ~/.sbt/repositories 中声明该仓库。",
        code: `[repositories]\n  ${usageId(repo.name)}: ${repoURL}`,
        group: "resolve",
        tool: "sbt",
      },
      {
        title: "解析依赖（一行式 mvn 参数）",
        description: "不改 pom.xml，仅本次命令指定仓库。",
        code: `mvn dependency:get -Dartifact=GROUP_ID:ARTIFACT_ID:VERSION -DremoteRepositories=${usageId(repo.name)}::default::${repoURL}`,
        group: "resolve",
        tool: "maven",
      },
      {
        title: "解析依赖（Ivy）",
        description: "在 ivy.xml 的 resolvers 中声明该仓库。",
        code: `<!-- ivy.xml -->\n<resolvers>\n  <ibiblio name="${usageId(repo.name)}" m2compatible="true" root="${repoURL}/"/>\n</resolvers>`,
        group: "resolve",
        tool: "ivy",
      },
      {
        title: "解析依赖（Ant）",
        description: "Ant 无依赖解析模型，需用 get 任务手动按 URL 取件。",
        code: `<!-- build.xml -->\n<get src="${repoURL}/path/to/artifact" dest="lib/artifact.jar"/>`,
        group: "resolve",
        tool: "ant",
      },
    ];
    if (writable) {
      snippets.push({
        title: "发布制品（pom.xml + mvn deploy）",
        description: "在 <distributionManagement> 声明部署目标（仅 hosted 可写）。",
        code: `<distributionManagement>\n  <repository>\n    <id>${usageId(repo.name)}</id>\n    <url>${repoURL}</url>\n  </repository>\n</distributionManagement>`,
        group: "publish",
        tool: "maven",
      });
      snippets.push({
        title: "发布制品（Gradle）",
        description: "在 build.gradle 的 publishing 块中配置部署仓库（Groovy DSL）。",
        code: `// build.gradle\npublishing {\n    repositories {\n        maven {\n            url = uri("${repoURL}")\n            credentials {\n                username = "<user>"\n                password = "<token>"\n            }\n        }\n    }\n}`,
        group: "publish",
        tool: "gradle",
      });
      snippets.push({
        title: "发布制品（Gradle Kotlin DSL）",
        description: "在 build.gradle.kts 的 publishing 块中配置部署仓库（Kotlin DSL）。",
        code: `// build.gradle.kts\npublishing {\n    repositories {\n        maven {\n            url = uri("${repoURL}")\n            credentials {\n                username = "<user>"\n                password = "<token>"\n            }\n        }\n    }\n}`,
        group: "publish",
        tool: "gradle-kts",
      });
      snippets.push({
        title: "发布制品（一行式 mvn deploy）",
        description: "无需改动 pom.xml 即可部署。",
        code: `mvn deploy -DaltDeploymentRepository=${usageId(repo.name)}::default::${repoURL}`,
        group: "publish",
        tool: "maven",
      });
    }
    return snippets;
  }
  if (repo.format === "npm") {
    const registryURL = `${base}/npm/${usageSegment(repo.name)}/`;
    const snippets: UsageSnippet[] = [
      {
        title: "配置 registry",
        description: "将该仓库设为 npm registry。",
        code: `npm config set registry ${registryURL}`,
        group: "auth",
        tool: "npm",
      },
      {
        title: "认证（.npmrc）",
        description: "在 .npmrc 中配置访问令牌。",
        code: `registry=${registryURL}\n//<host>/:_authToken=<token>`,
        group: "auth",
        tool: "npm",
      },
      {
        title: "安装依赖（npm）",
        description: "从该 registry 安装包。",
        code: `npm install <package> --registry ${registryURL}`,
        group: "resolve",
        tool: "npm",
      },
      {
        title: "安装依赖（pnpm）",
        description: "pnpm 通过 .npmrc 读取该 registry。",
        code: `pnpm config set registry ${registryURL}\npnpm add <package>`,
        group: "resolve",
        tool: "pnpm",
      },
      {
        title: "安装依赖（Yarn）",
        description: "Yarn 1.x 用 config set；2+ 写入 .yarnrc.yml。",
        code: `yarn config set registry ${registryURL}`,
        group: "resolve",
        tool: "yarn",
      },
      {
        title: "安装依赖（bun）",
        description: "bun 读取 .npmrc / bunfig.toml，registry 沿用既有配置。",
        code: `bun add <package>`,
        group: "resolve",
        tool: "bun",
      },
    ];
    if (writable) {
      snippets.push({
        title: "发布包（npm publish）",
        description: "发布到该仓库（仅 hosted 可写）。",
        code: `npm publish --registry ${registryURL}`,
        group: "publish",
        tool: "npm",
      });
      snippets.push({
        title: "发布作用域包（publishConfig）",
        description: "在 package.json 固定发布目标（仅 hosted 可写）。",
        code: `"publishConfig": {\n  "registry": "${registryURL}"\n}`,
        group: "publish",
        tool: "npm",
      });
    }
    return snippets;
  }
  const snippets: UsageSnippet[] = [
    {
      title: "下载制品（curl）",
      description: "以 API Token 作口令（公开仓库可匿名读）。",
      code: `curl -u <user>:<token> -O ${repoURL}/path/to/artifact`,
      group: "resolve",
      tool: "curl",
    },
    {
      title: "下载制品（curl + Bearer Token）",
      description: "以 Bearer Token 直接读取（公开仓库可匿名读）。",
      code: `curl -H "Authorization: Bearer <token>" -O ${repoURL}/path/to/artifact`,
      group: "resolve",
      tool: "curl",
    },
    {
      title: "下载制品（wget）",
      description: "wget 等价写法。",
      code: `wget --user=<user> --password=<token> ${repoURL}/path/to/artifact`,
      group: "resolve",
      tool: "wget",
    },
  ];
  if (writable) {
    snippets.push({
      title: "上传制品（curl）",
      description: "PUT 上传到指定路径（仅 hosted 可写）。",
      code: `curl -u <user>:<token> --upload-file ./artifact ${repoURL}/path/to/artifact`,
      group: "publish",
      tool: "curl",
    });
    snippets.push({
      title: "上传制品（curl + Bearer Token）",
      description: "以 Bearer Token 上传（仅 hosted 可写）。",
      code: `curl -X PUT -H "Authorization: Bearer <token>" --upload-file ./artifact ${repoURL}/path/to/artifact`,
      group: "publish",
      tool: "curl",
    });
  }
  return snippets;
}

// —— 档位物化：模块加载即按当前档位对账，并订阅档位变更 ——
// 必须发生在「第一条请求之前」而不是「列表请求里」：深链直接进仓库详情页时，
// 第一个打到后端的请求可能是 `/usage` 或 `/tree`（按名查询），等列表请求触发就会竞态
// 404。档位不变时 reconcile 直接返回，零开销。
reconcileVolumeRepositories(mockVolumeFactor());
subscribeMockConsole(() => {
  reconcileVolumeRepositories(mockVolumeFactor());
});

/**
 * 数值字段的"传了就用、没传就沿用"取值。
 *
 * 刻意不用 `body.x || current.x`：运行期策略多项的 0 是**合法语义**
 * （禁用作业 / 不清理 / 不限制 / 关闭缓存），真值判断会把 0 吞成旧值。
 */
export function num(value: unknown, fallback: number): number {
  return typeof value === "number" && Number.isFinite(value) ? value : fallback;
}

/** 设置变更历史的一条记录（与后端 SettingHistoryEntry 同形）。 */
export interface MockSettingHistoryEntry {
  ts: string;
  actor: string;
  oldValue: string;
  newValue: string;
}

/**
 * 设置变更历史的 mock 数据（键是 setting 表键名）。
 *
 * 给出一两条样例，让历史面板在开发态就有内容可看；
 * 重点是**不能为空**——空数组只能验到"暂无记录"这一种分支。
 */
export const mockSettingHistory: Record<string, MockSettingHistoryEntry[]> = {
  blob_gc_interval: [
    { ts: "2026-10-30T09:12:00Z", actor: "admin", oldValue: "43200", newValue: "86400" },
    { ts: "2026-10-28T15:03:00Z", actor: "admin", oldValue: "", newValue: "43200" },
  ],
  trash_retention_days: [
    { ts: "2026-10-29T02:40:00Z", actor: "admin", oldValue: "30", newValue: "7" },
  ],
};
