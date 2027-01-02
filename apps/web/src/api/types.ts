// API 领域类型：复用 devmock 生成的 schema.gen.ts（与 api/openapi.yaml 同源），
// 仅做类型级 import（构建期擦除，不把 devmock 运行时打进生产包）。
import type { components } from "@jianartifact/devmock/schema";

type Schemas = components["schemas"];

export type StatusInfo = Schemas["StatusInfo"];
export type EnabledFormats = Schemas["EnabledFormats"];
export type User = Schemas["User"];
export type UserList = Schemas["UserList"];
export type Token = Schemas["Token"];
export type TokenList = Schemas["TokenList"];
export type TokenCreated = Schemas["TokenCreated"];
export type CreateTokenRequest = Schemas["CreateTokenRequest"];
export type Repository = Schemas["Repository"];
export type RepositoryList = Schemas["RepositoryList"];
export type PinnedRepositoriesResponse = Schemas["PinnedRepositoriesResponse"];
export type PublicRepositoryList = Schemas["PublicRepositoryList"];
export type ConnectionStatus = Schemas["ConnectionStatus"];
export type ConnectionStatusValue = ConnectionStatus["status"];
export type AclEntry = Schemas["AclEntry"];
export type AclList = Schemas["AclList"];
// 用户组：授权主体之一，类型直接取自契约，避免手抄偏差。
export type UserGroup = Schemas["UserGroup"];
export type UserGroupList = Schemas["UserGroupList"];
export type UserGroupMember = Schemas["UserGroupMember"];
export type UserGroupMemberList = Schemas["UserGroupMemberList"];
export type CreateUserGroupRequest = Schemas["CreateUserGroupRequest"];
export type UpdateUserGroupRequest = Schemas["UpdateUserGroupRequest"];
export type AddUserGroupMemberRequest = Schemas["AddUserGroupMemberRequest"];
export type LoginResponse = Schemas["LoginResponse"] & {
  /** 登录去向：authenticated 直落会话；mfa_required 进挑战流程。
      claim_required 为历史兼容枚举——放宽后登录不再签发该裁决，
      认领票恢复改由 MFA 挑战步的手动入口进入。 */
  next?: "authenticated" | "mfa_required" | "claim_required";
  challengeToken?: string;
  challengeId?: string;
  enrollmentUri?: string;
};
/** 因子登记挑战：受控认领/恢复重绑返回，登记 URI 只展示一次。 */
export interface MfaEnrollChallenge {
  challengeId: string;
  challengeToken: string;
  enrollmentUri: string;
  expiresAt: string;
}

/** 因子确认后下发的一次性恢复码批次。 */
export interface MfaRecoveryCodes {
  recoveryCodes: string[];
}

// —— 会话内 MFA 管理（设置页/高危操作升舱）——
// 与登录挑战流不同：这四个形状直接取自契约组件，不再手写对齐。
/** 主动登记挑战：POST /auth/mfa/enroll 的响应（登记 URI 仅展示一次）。 */
export type MfaEnrollResponse = Schemas["MfaEnrollResponse"];
/** 升舱挑战：POST /auth/mfa/step-up 的响应，不含登记 URI。 */
export type MfaStepUpChallenge = Schemas["MfaStepUpChallenge"];
/** 升舱兑现结果：会话近期强认证水位。 */
export type MfaVerifiedResponse = Schemas["MfaVerifiedResponse"];
/** 账号因子状态：enrolled / 待确认 / 剩余恢复码 / 是否属管理员建议启用范围（自愿，不做登录强制）。 */
export type MfaStatusResponse = Schemas["MfaStatusResponse"];
/** 管理员代签认领票的请求体（签发原因必填，随票持久化进审计留痕）。 */
export type MfaClaimTicketIssueRequest = Schemas["MfaClaimTicketIssueRequest"];
/** 代签认领票签发结果：票明文仅此一次返回，丢失须重新签发。 */
export type MfaClaimTicketIssued = Schemas["MfaClaimTicketIssued"];
export type AssetSummary = Schemas["AssetSummary"];
export type AssetList = Schemas["AssetList"];
export type BatchDeleteAssetsRequest = Schemas["BatchDeleteAssetsRequest"];
export type BatchDeleteAssetFailure = Schemas["BatchDeleteAssetFailure"];
export type BatchDeleteAssetsResponse = Schemas["BatchDeleteAssetsResponse"];
export type PublishPoliciesBatchRequest = Schemas["PublishPoliciesBatchRequest"];
export type PublishPolicyBatchResult = Schemas["PublishPolicyBatchResult"];
export type PublishPoliciesBatchResponse = Schemas["PublishPoliciesBatchResponse"];
export type UsageSnippet = Schemas["UsageSnippet"];
export type UsageInfo = Schemas["UsageInfo"];
export type MigrationTask = Schemas["MigrationTask"];
export type MigrationTaskList = Schemas["MigrationTaskList"];
// 节点备份与搬迁
export type BackupPackage = Schemas["BackupPackage"];
export type BackupPackageList = Schemas["BackupPackageList"];
export type BackupPackageMode = Schemas["BackupPackage"]["mode"];
export type BackupPackageStatus = Schemas["BackupPackage"]["status"];
export type BackupPackageOrigin = Schemas["BackupPackage"]["origin"];
export type BackupCounts = Schemas["BackupCounts"];
export type BackupLink = Schemas["BackupLink"];
export type BackupVerification = Schemas["BackupVerification"];
// 待重启生效的恢复状态：让界面能解释"为什么现在导入不了"（见 endpoints.getBackupRestoreStatus）。
export type BackupRestoreStatus = Schemas["BackupRestoreStatus"];
// 恢复演练与可查报告：与 /verify 的即时校验结论不同，这里读的是落库的历史报告。
export type BackupVerificationReport = Schemas["BackupVerificationReport"];
export type BackupVerificationList = Schemas["BackupVerificationList"];
export type BackupVerificationLevel = Schemas["BackupVerificationReport"]["level"];
export type BackupDrillCheck = Schemas["BackupDrillCheck"];
export type DrillBackupRequest = Schemas["DrillBackupRequest"];
export type BackupDrillAccepted = Schemas["BackupDrillAccepted"];
// 写入冻结窗口与从 URL 导入备份包
export type WriteFreezeState = Schemas["WriteFreezeState"];
export type FreezeWritesRequest = Schemas["FreezeWritesRequest"];
// 一键重启：supported=false 是正常业务结果（HTTP 200），
// 此时 command 给出可复制手动执行的手工等效命令——不是错误分支。
export type MaintenanceRestartResult = Schemas["MaintenanceRestartResult"];
export type BackupImport = Schemas["BackupImport"];
export type BackupImportList = Schemas["BackupImportList"];
export type BackupImportStatus = Schemas["BackupImportStatus"];
export type BackupImportOrigin = Schemas["BackupImportOrigin"];
export type CreateBackupImportRequest = Schemas["CreateBackupImportRequest"];
// 分片上传会话（第三通道）：init 返回服务端决定的 chunkSize，前端据此切分。
export type BackupUploadSession = Schemas["BackupUploadSession"];
export type BackupUploadStatus = Schemas["BackupUploadStatus"];
export type CreateBackupUploadRequest = Schemas["CreateBackupUploadRequest"];
export type CompleteBackupUploadRequest = Schemas["CompleteBackupUploadRequest"];
// 未管理备份包：服务器 backups/ 下有包体但登记表无记录的包。
// valid=false 的条目无法导入；renamed=true 表示文件名与包内标识不一致（导入以包内为准）。
export type UnmanagedBackup = Schemas["UnmanagedBackup"];
export type UnmanagedBackupList = Schemas["UnmanagedBackupList"];
export type AdoptBackupsRequest = Schemas["AdoptBackupsRequest"];
export type AdoptedBackup = Schemas["AdoptedBackup"];
export type AdoptBackupsResult = Schemas["AdoptBackupsResult"];
// 包内容预览：恢复前先看清包里有什么（仓库/账号/制品样例）。
// 账号概要**不含**口令哈希等敏感字段。
export type BackupPreview = Schemas["BackupPreview"];
export type BackupPreviewManifest = Schemas["BackupPreviewManifest"];
export type MigrationPlan = Schemas["MigrationPlan"];
export type MigrationReport = Schemas["MigrationReport"];
export type MigrationDiscoverResponse = Schemas["MigrationDiscoverResponse"];
export type MigrationSourceType = Schemas["MigrationSourceType"];
export type MigrationConflictPolicy = Schemas["MigrationConflictPolicy"];
export type MigrationTaskStatus = Schemas["MigrationTaskStatus"];
export type MigrationSourceAuth = Schemas["MigrationSourceAuth"];
export type MigrationSourceAuthType = Schemas["MigrationSourceAuthType"];
export type RemoteNexusRepositoryRequest = Schemas["RemoteNexusRepositoryRequest"];
export type RemoteNexusRepository = Schemas["RemoteNexusRepository"];
export type RemoteNexusRepositoryList = Schemas["RemoteNexusRepositoryList"];
export type AuditCategory = Schemas["AuditCategory"];
export type AuditResult = Schemas["AuditResult"];
export type AuditAttentionResult = Schemas["AuditAttentionResult"];
export type AuditSeverity = Schemas["AuditSeverity"];
export type AuditAttentionState = Schemas["AuditAttentionState"];
export type AuditTarget = Schemas["AuditTarget"];
export type AuditActorSnapshot = Schemas["AuditActorSnapshot"];
export type AuditAcknowledgement = Schemas["AuditAcknowledgement"];
export type AuditEventAttention = Schemas["AuditEventAttention"];
export type AuditEvent = Schemas["AuditEvent"];
export type AuditEventSafeDetails = Schemas["AuditEventSafeDetails"];
export type AuditEventDetail = Schemas["AuditEventDetail"];
export type AuditCategoryCount = Schemas["AuditCategoryCount"];
export type AuditTrendPoint = Schemas["AuditTrendPoint"];
export type AuditObservabilitySummary = Schemas["AuditObservabilitySummary"];
export type AuditEventPage = Schemas["AuditEventPage"];
export type AuditAttentionPreview = Schemas["AuditAttentionPreview"];
export type AuditAttention = Schemas["AuditAttention"];
export type AuditAttentionPage = Schemas["AuditAttentionPage"];
export type AuditAttentionDetail = Schemas["AuditAttentionDetail"];
export type AcknowledgeAuditAttentionRequest = Schemas["AcknowledgeAuditAttentionRequest"];
export type AcknowledgeAuditAttentionResponse = Schemas["AcknowledgeAuditAttentionResponse"];
export type AuditAttentionNotificationList = Schemas["AuditAttentionNotificationList"];
export type AuditNotificationStatus = Schemas["AuditNotificationStatus"];
export type OperationsDashboard = Schemas["OperationsDashboard"];
export type OperationsAlert = Schemas["OperationsAlert"];
export type HostMonitoring = Schemas["HostMonitoring"];
export type HostMetricGroup = Schemas["HostMetricGroup"];
export type HostMetricPoint = Schemas["HostMetricPoint"];

export type UserRole = User["role"];
export type UserStatus = User["status"];
export type RepoFormat = Repository["format"];
export type RepoType = Repository["type"];
export type RepoVisibility = Repository["visibility"];
export type AclAction = AclEntry["action"];
/** ACL 主体类型；缺省按 user 解释（沿用三档时代的请求体）。 */
export type AclSubjectType = NonNullable<AclEntry["subjectType"]>;

/** 统一资产操作 API 的请求目标。 */
export type AssetOperationTargetType =
  "raw_path" | "maven_version" | "maven_artifact" | "npm_package" | "npm_version" | "asset_path";

export interface AssetOperationTarget {
  type: AssetOperationTargetType;
  path: string;
}

export type DeletePreview = Schemas["DeletePreview"];
export interface AssetOperationInput {
  revision?: string;
  action: "delete" | "move" | "rename";
  targets: AssetOperationTarget[];
  destinationPath?: string;
  newPath?: string;
  /** 管理员审计原因；未提供时由管理端调用封装填入默认原因。 */
  overrideReason?: string;
}

export interface AssetOperationResponse {
  operationId: string;
  affected: number;
}

// 制品下载计量与分析（含后续扩展）
export type DownloadClientRanking = Schemas["DownloadClientRanking"];
/** 下载趋势桶粒度（服务端按窗口跨度自适应）。 */
export type ObservabilityBucket = Schemas["ObservabilityBucket"];
/** 分组下载趋势响应：points 为稀疏「桶 × 组」时序，totals 为全窗口按组降序（饼图数据源）。 */
export type DownloadGroupedTrendResponse = Schemas["DownloadGroupedTrendResponse"];
/** 分组下载时序单点（稀疏，缺失桶由前端补 0）。 */
export type DownloadGroupedTrendPoint = Schemas["DownloadGroupedTrendPoint"];
/** 单组全窗口累计（饼图扇区）。 */
export type DownloadGroupTotal = Schemas["DownloadGroupTotal"];
/** 仓库下载趋势响应：trend 已补零连续，totalDownloadCount 为全时段累计。 */
export type RepositoryDownloadTrendResponse = Schemas["RepositoryDownloadTrendResponse"];
/** 仓库下载趋势单点（补零后连续桶）。 */
export type DownloadTrendPoint = Schemas["DownloadTrendPoint"];
// 包内容与当前系统的差异对比。
// metadataOnly 恒为 true：只比元数据（路径/大小/哈希），不比对文件内容。
export type DiffCounts = Schemas["DiffCounts"];
export type BackupDiff = Schemas["BackupDiff"];
export type BackupDiffDetailItem = Schemas["BackupDiffDetailItem"];
export type BackupDiffDetailPage = Schemas["BackupDiffDetailPage"];

// —— 上游健康历史——
/** 采样来源：request（真实回源请求）/ probe（后台定时探测）。两者是独立序列，不可合并平均。 */
export type UpstreamHealthSourceValue = Schemas["UpstreamHealthSource"];
/** 一个分钟桶的聚合采样点。 */
export type UpstreamHealthPoint = Schemas["UpstreamHealthPoint"];
/** 整窗汇总：connectivity 在 samples=0 时为 null（「尚无采样」不等于 100%）。 */
export type UpstreamHealthSummary = Schemas["UpstreamHealthSummary"];
/** 时间序列 + 按来源分组的汇总。 */
export type UpstreamHealthSeries = Schemas["UpstreamHealthSeries"];
/** 最近采样明细（分钟桶摘要，非逐请求日志）。 */
export type UpstreamHealthRecent = Schemas["UpstreamHealthRecent"];

// —— 全局出站代理池与 Mihomo 协议 ——
export type OutboundProxyKind = Schemas["OutboundProxyKind"];
export type OutboundProxy = Schemas["OutboundProxy"];
export type OutboundProxyList = Schemas["OutboundProxyList"];
export type CreateOutboundProxyRequest = Schemas["CreateOutboundProxyRequest"];
export type UpdateOutboundProxyRequest = Schemas["UpdateOutboundProxyRequest"];
export type TestOutboundProxyRequest = Schemas["TestOutboundProxyRequest"];
export type TestOutboundProxyResult = Schemas["TestOutboundProxyResult"];

// 受管 Mihomo 观测（非契约端点，形状由服务端 handler 直接定义）
// available=false 时 reason 说明原因（该类型不支持 / 没有运行实例），
// 前端应展示 reason 而不是把流量显示成 0。
export interface OutboundProxyStats {
  proxyId: number;
  available: boolean;
  reason?: string;
  uploadBytes: number;
  downloadBytes: number;
  activeConnections: number;
}

export interface MihomoTrafficPoint {
  bucket: string;
  uploadBytes: number;
  downloadBytes: number;
}

export interface OutboundProxyTraffic {
  proxyId: number;
  from: string;
  to: string;
  points: MihomoTrafficPoint[];
  totalUpload: number;
  totalDownload: number;
}
