# 架构设计：JianArtifact

> 本文是当前代码的架构真源（HOW）。它区分已落地实现和发布状态：当前发布版本为 `0.13.0`（安全治理一条线——可信审计、凭据生命周期、强认证与事故处置、内容准入、风险调查与安全通知——叠加维护清理控制台、运行期策略 Web 化、升级向导与 MFA 自助闭环、mihomo 出站代理观测与部署期授权、跨机搬迁节点本地配置保留；上一个正式版本 `0.12.0` 交付用户组与六档权限动作、周期化自动备份与恢复演练、上游断路器补强；真源是根目录 `VERSION`）。**实时复制通道已随 FR-138 整体退役**，当前形态是单实例独立部署 + 一致性备份包搬迁。

## 1. 定位与边界

JianArtifact 是自托管、单二进制交付的多格式制品仓库，提供：

- Raw、Maven、npm、Docker/OCI、Cargo、PyPI、Go modules、NuGet 等制品托管、代理和聚合；
- 管理端、原生协议端点、用户/仓库/ACL 和 API Token；
- Nexus OSS 在线 REST、离线目录和离线包迁移。离线扫描、索引和实际读取使用同一[目录授权机制](adr/0039-offline-migration-root.md)。
- SQLite 元数据、默认本地或可选 S3 blob、单实例部署，以及以一致性备份包为单位的备份与搬迁。

它不是 CI/CD 平台、代码托管平台、制品构建器或公共 SaaS。

## 2. 当前运行形态

每个实例都是一个独立的 Go 进程或容器，前端静态资源由 Go embed 内嵌。实例本地持有自己的 SQLite 和 blob 目录，不共享数据库、文件卷或进程内状态。

```text
原生客户端 / CI / 管理员
          │
          ▼
HTTP(S) 入口（可选 CDN / 反向代理）
          │
          ▼
JianArtifact 单进程
   ├── 管理 REST + 内嵌 Web
   ├── Raw/Maven/npm/OCI/Cargo/PyPI/Go/NuGet 协议
   ├── SQLite 元数据
   └── 内容寻址 blob（默认文件系统，可选 S3）
```

一个实例就是一个完整的数据边界：所有业务写入都落在本地 SQLite 与 blob 目录，不存在节点角色、复制通道或跨实例共享状态。实例之间的数据流动只有一种形式——**一致性备份包的导出与导入**（见 §6），不做实时复制。

## 3. 模块与依赖方向

后端位于 `apps/server/internal/`，依赖单向向下：

```text
api（HTTP handler / 中间件）
  → protocol（Raw/Maven/npm/OCI/Cargo/PyPI/Go/NuGet）
  → domain（仓库、制品、原子操作与 blob 回收、备份与搬迁、迁移、观测）
  → repository / storage / migration / auth / upstream
  → persistence（SQLite） + blobstore（文件系统或 S3） + archive（备份包格式，纯叶子层）

config 为横切配置层；web 是 go:embed 的前端静态资源。
```

`api` 和 `protocol` 不直接访问 SQLite；鉴权和 ACL 在后端完成，前端只负责展示和交互。前端依赖方向为 `packages/ui` → `apps/web` / `apps/wiki`，不得反向依赖应用。

技术栈固定为 Go、Gin、sqlx、纯 Go SQLite、React、TypeScript、Vite、Mantine 和 i18next；API 设计真源为 `api/openapi.yaml`。

### 3.1 前端范式（0.9.0 收敛）

- **页面骨架**：固定视口高度由 `app/PageShell` 唯一提供（`100dvh − 页眉偏移 − 2×padding`），页面不再自造 `vh` / `dvh` / `max-width`；内容区宽度取 `theme/density.contentMaxWidth`。仓库列表、仓库详情、ACL、搜索、设置、迁移与备份页均在该外壳内，页内只负责组织内容区滚动。
- **页面权限**：浏览器根路径、`/search`、`/repositories`、`/repositories/:name` 和 `/p/:name` 由公开门户承载。门户的仓库、搜索和树请求明确省略管理凭据，按匿名访问开关和可读集合展示。进入 `/admin` 时以该路径为 BrowserRouter 的 basename，管理页面在登录后才挂载原 AppLayout，用户账户与令牌管理仍对普通用户开放，管理员专属路由保留 RequireAdmin。旧管理深链在挂载前补上前缀并保留参数及认证片段。服务端校验仍是授权依据。
- **管理端文件读写**。管理 API 的仓库 content 路径接受已登录网页会话。原生制品协议继续使用协议凭据。Raw 上传复用发布准入与审计，下载在授权后按仓库 ID 读取本地已登记制品并强制为附件。删除预览与执行共用规划器，提交前核对影响清单，整仓删除在事务内阻止计划外级联。见 [网页传输](specs/web-artifact-transfer.md)。
- **后台任务**。任务中心按来源读取现有任务与报告接口，不创建第二套作业队列。审计记录受理动作与服务端标识，完成状态以各任务来源为准。调查和任务分区独立显示失败与受限状态。
- **公开门户**：使用服务端包页与成员页，按来源拆分坐标，独立展示文件。仓库目录按前缀懒加载，深链还原父目录。首页静态输入框将用户输入交接给 React，生产入口并行预取匿名状态和公开仓库响应，应用消费一次后释放。快捷搜索独立于当前页面，依赖清单与有限的历史位置仅存内存。切回页面、查询异常或无结果时复核公开范围，前台页面每 30 秒复核一次。范围变化时卸载旧视图和清单。
- **制品检索**：`asset` 仍是资产真源。`asset_package` 以资产 ID 关联仓库、类型、坐标和版本，`asset_package_head` 保存每仓每包的文件数、版本数与最后更新时间。迁移 0081 仅创建结构并重置水位，版本投影与 FTS5 共用后台分批回填。读用同一 SQLite 快照，候选集经权限与表达式过滤，服务端排序后只装配当前页。见 [结构化索引决策](adr/0035-package-catalog.md)。
- **仓库列表与响应式规则**：仓库列表先按服务端返回的完整集合执行置顶前置、名称筛选、排序/分组与分页；分组只作用于当前页，避免改变置顶和分页语义。窄屏隐藏低价值列，把类型、可见性、制品数与体积并入主标识副文本；仓库详情的文件树与文件详情由左右分栏改为上下堆叠，树按内容自适应并在选中文件后收起，宽屏保留可拖拽分割条。
- **KPI 口径**：`components/ops/OpsKit` 的 `OpsKpiBand` 是唯一 KPI 组件（含 `variant="strip"` 紧凑横带与 `actions` 插槽），不在页面内自造指标卡。
- **加载与错误**：`AsyncBoundary` 承担首载骨架与失败重试；`RouteErrorBoundary` 按路由路径重建，避免一次 chunk 加载失败污染后续页面；导航项在 hover / 聚焦时预取目标页 chunk。
- **刷新**：刷新入口唯一（页眉），页面通过全局刷新事件订阅，不各自放刷新按钮。
- **时间口径**：后端一律存 UTC（SQLite `datetime('now')` 为 naive `YYYY-MM-DD HH:MM:SS`，Go `time.Time` 为 RFC3339）。前端展示统一走 `lib/timeFormat`（`parseUtc` / `formatUtcToLocal[Date]`）按**浏览器本地时区**渲染；唯一例外是服务端渲染的 HTML 目录索引页（见 §3.2）。
- **语言与格式**：语言策略收敛在 `i18n/language.ts`（解析优先级：用户显式选择 > 浏览器语言 > 路由默认；公开页跟浏览器语言，管理页与 `/setup` 默认中文），`i18n/useLanguage` 负责同步 i18next 与 `<html lang>`；`i18n/current.ts` 的 `currentLocaleTag()` / `localizedFormatter()` 是 `toLocaleString`、`Intl.*` 与 Mantine 日期组件 locale 的**唯一取值来源**，禁止再写死 `zh-CN`。文案资源 `zh.ts` / `en.ts` 必须同命名空间同键集，由 `en.ts` 的 `satisfies Resources` 与 `I18nKeys.test.ts` 双层守卫。
- **开发态**：`packages/devmock` 提供全部控制台路由的正常 / 空 / 加载 / 失败状态契约，生产构建不含 Mock；开发态控制台（档位矩阵、观测抖动、拖拽与重置）只在开发态挂载。
- **敏感操作升舱拦截（step-up，FR-180）**：敏感写操作经 `withStepUp` 包装后才发出——捕获 `recent_mfa_required` 错误码时弹全局 `StepUpModal`（与 `LoginModalProvider` 同构：任一时刻全局一个实例、重复触发合并为同一挑战），用户输 OTP 完成 `/step-up` + `/step-up/verify` 后**自动重试原调用一次且只一次**，无需重做表单；取消则原错误照常抛出。它刻意**不是**全局 fetch 拦截器：拦截只对显式接线的调用点生效，避免未登记因子的用户在不相关端点上被弹窗轰炸。第一批接线点为用户管理全部变更操作、安全案件认领/结案与管理员代签认领票。未登记因子的账号撞挑战时后端返回统一挑战错误（不为未登记账号单开分支），前端引导去 `/account` 自助登记。升舱水位、窗口与失败语义见 [`specs/security-two-factor-authentication.md`](specs/security-two-factor-authentication.md)。
- **`/account` 账号安全页（FR-180）**：非管理员可用的账号安全页（参照 `/tokens` 先例）——`enroll` 仅需会话、不要求升舱（登记本来就是给无因子账号的，要求 TOTP step-up 构成循环依赖）。MFA 状态卡片 + Modal 内嵌 Stepper 的 TOTP 三步登记向导（otpauth URI 纯文本展示、首枚 OTP 确认、恢复码逐行一次展示）；LoginModal 的 enroll/codes 两步抽成 `components/mfa/` 共享组件，登录流与自助登记共用一份实现。登记成功即轮换会话（账号代次递增使旧会话失效），文案如实告知须重新登录。路由已登记 §5 的 SPA 回退白名单，直接访问 / 刷新不 404。
- **升级向导（FR-180，纯前端）**：登录成功后比对 `getStatus().version` 与 localStorage 基线 `jianartifact.lastSeenVersion`；**首次运行只记基线绝不打扰**（否则全体存量用户被当成刚升级），版本变化置 `jianartifact.upgrade.pending`。pending 期间弹可关闭 Modal + 页顶持久 Banner，呈现静态内嵌的编号行动清单（不用 Stepper，各项独立可乱序；文案走 i18n，结构化数据只存 id / 严重度 / 确认类型 / 深跳路径）；确认方式分两档——TOTP 项实时联动 `getMfaStatus().enrolled`，另保留「我已了解，暂不启用」手动确认出口（登记自愿，不强制阻断向导收尾），其余为阅读后手动确认（存 `jianartifact.upgrade.ack.<itemId>`），仅管理员适用项对非管理员显示「不适用」可确认跳过。全部确认后 Banner 消失、pending 清除、基线更新。刻意不做后端 changelog 机制、确认状态不上后端（多设备各确认各的），见 [`specs/upgrade-wizard-mfa-selfservice.md`](specs/upgrade-wizard-mfa-selfservice.md)。

### 3.2 HTML 目录索引页的时区例外

`apps/server/internal/protocol/browse.go` 渲染的目录索引页是**零依赖静态页面**（无外链资源、无框架）。但浏览器时区只有前端拿得到，因此该页是唯一一处刻意的例外：时间以 `<time datetime="…Z">` 承载**恒为 UTC** 的机器可读值，页内一段内联原生脚本按 `datetime` 改写展示文案与表头（`data-local` 提供本地时区文案），同时同步目录行的「最近更新」。脚本禁用或失效时页面回退为服务端渲染的 UTC 文本并把表头标回 `(UTC)`，信息不丢失；机器可读值与 API 返回、ETag 校验始终同口径。除这段脚本外不引入任何依赖。

## 4. 数据真源与主要模型

- **元数据真源**：纯 Go `modernc.org/sqlite`，WAL、外键和 busy timeout；迁移位于 `apps/server/internal/persistence/migrations/`。
- **内容真源**：本地文件系统或显式选择的 S3 兼容桶前缀，任一时刻只有一个活动后端。按 [ADR-0036](adr/0036-optional-s3-blob-storage.md) 由 blobstore 统一负责寻址、去重、备份读取、恢复写入与回收。私有候选和临时回滚文件只在本地。S3 删除安排在隔离记录及已校验的完整快照落盘后，提交失败或启动恢复可重新上传。`asset` 只保存路径、哈希、大小、类型和时间；blob 校验通过、元数据事务提交后才对外可见。
- **身份与权限**：`user`、`api_token`、`revoked_token`、`acl`；口令和令牌只保存哈希/摘要，不保存明文。
- **仓库与制品**：`repository`、`asset`、格式元数据和发布策略；仓库配置中的私有上游只保存受限逻辑引用，实际凭据运行时读取。
- **仓库别名**：`repository_alias`（`alias` 主键 → `repository_id`，随仓库 `ON DELETE CASCADE`）让一个仓库拥有多个等价入口名。别名与主名**共享命名空间、全局唯一**；按名解析（`RepoRepo.GetByName`）先查主名、未命中再经别名解析，**返回的始终是主名仓库**，故协议路由与管理端 API 全域都能用别名等价访问。重命名在同一事务内改主名并把旧名登记为别名（旧名不断链）；历史审计与下载计量保留旧名不回填，下载统计在查询层按「主名 ∪ 别名」聚合。语义边界见 [`adr/0028`](adr/0028-repository-alias-and-rename.md)。
- **置顶仓库**：`pinned_repository`（迁移 0043）把仓库置顶从纯前端 `localStorage` 改为服务端持久化，使置顶跨设备一致并在公开页生效。`user_id IS NULL` 的行是**全局置顶**（管理员维护，匿名读取时使用），非 NULL 行是某登录用户的私有置顶；登录用户没有个人置顶时不自动回退全局集合。`repository_id` 与 `user_id` 均随主表 `ON DELETE CASCADE`，按 ID 关联使**仓库重命名不影响置顶**（名字在读取时实时解析）。写入为覆盖式（事务内先删后插），故 SQLite 主键唯一性**不覆盖 NULL** 的缺口由 partial unique index `idx_pinned_repo_global`（`repository_id WHERE user_id IS NULL`）兜底。
- **迁移**：`migration_task` 保存状态、计划、检查点、报告和加密来源凭据；任务重启不自动续跑，按运维流程显式恢复。
- **备份与搬迁**：`backup_package` 只登记包的元数据与规模，包体是 `${JIAN_DATA_DIR}/backups/` 下的 tar.gz（`manifest.json` + `VACUUM INTO` 快照 + `blobs.index` + 内容寻址 blob）。搬迁的传输单位是包而非实时复制流，包内不含任何密钥或节点本地配置（见 `docs/adr/0027`）。每个包生成时额外写**侧车索引** `${JIAN_DATA_DIR}/backups/<packageId>.index`（与包内 `blobs.index` 同格式，每行 `<sha256> <size>`）：全量包的侧车 = 该包完整 blob 集合，**差包的侧车 = 应用后的完整并集**（因此差包可再派生差包）。作用：算基线 blob 集合若靠流式扫描整个基线归档是 O(基线大小)，侧车把它降到 O(索引大小)。差包 manifest 含可选 `expected` 字段（`{count,totalBytes,indexSha256}`，全量包不写 → `omitempty` 向后兼容），表达"应用后应有的完整集合摘要"，导入端据其与本地 ∪ 差集比对判断基线是否就位。
- **导入记录**：`backup_import` 记录每次「从 URL 拉取 / CLI 直传 / 分片上传备份包并导入」的尝试，异步执行、跨重启可查；状态机 `queued → fetching → staging → pending_restart → done`，失败为 `failed` 并带 `error_code`。它只登记进度与结果，真正的数据库替换由启动期 `ApplyPendingRestore` 在 `persistence.Open` 之前完成（先做 `pre-restore-<ts>/` 回滚备份、再原子替换）。
- **分片上传会话**：`backup_upload` 记录一次 Web 分片上传会话（`upload_id`/`file_name`/`total_bytes`/`chunk_size`/`status`/`sha256`/`operator`/`created_at`/`updated_at`/`expires_at`），状态机 `initialized → receiving → completed`，随时可 `aborted`；`backup_upload_chunk` 记录每个已落盘分片（`upload_id`+`chunk_index` 主键、`size`、`sha256`），与 `backup_upload` 外键级联删除。`uploadedChunks` 以磁盘上真实存在的分片为准（续传不依赖库记录是否完好）；`abort` 只删磁盘目录、库记录保留为 `aborted` 供审计，由启动期 `ReconcileExpired` 按 `expires_at` 清理过期会话。
- **原子操作与 operation outbox（退役时保留复用）**：`asset_mutation` 与 `replication_operation_outbox` 仍是原子制品操作的唯一真源——业务写入在同一事务内追加完整 operation envelope，供引用计数、可恢复隔离回收与审计使用。FR-138 退役复制时逐项确认了共享代码归属，该机制依 ADR-0014 / ADR-0019 / ADR-0024 继续保留。
- **复制期表的历史保留**：`repl_change`、`replication_relay_record`、`replication_relay_frontier`、`replication_operation_receipt`、`repl_sync_log`、`replication_apply_log`、`replication_pull_credential`、`replication_sync_event` 等表默认**保留不 DROP**（迁移 0010–0033 原样保留），当前代码不再写入其中的接收 / 中继 / 凭据 / 同步历史语义；`asset_mutation.origin='received'` 等入站身份字段仅为历史数据兼容而保留。
- **当前观测**：`audit_log`、运维告警与风险确认表只表达当前实例自身事实（审计中心、主机监控、业务仪表盘），不参与任何跨实例传播。
- **主机监控数据模型**：`host_metric_minute`（每分钟一行，主键 `bucket_start`）保存 CPU / 内存 / 磁盘 / 网络 / 进程 / 就绪样本；迁移 0042 追加可空列 `network_receive_bytes_total` / `network_transmit_bytes_total`（该时刻**全部非回环网卡的聚合累计字节**，自网卡启动以来；历史行保持 NULL、不回填）。逐网卡明细另存 `host_network_interface_minute`（主键 `(bucket_start, interface)`，含该网卡累计总量与**按该网卡**算得的速率，速率列可空），并按 `(interface, bucket_start)` 建索引。

## 5. 已落地的通用机制

- **流式处理**：上传、下载、回源和 blob 复制使用流，不把大文件整体读入内存。
- **内容校验**：blob 按哈希校验后落盘；原子制品操作通过统一协调器维护引用、隔离回收和失败恢复。业务完成事务提交后，回滚快照仅作可重试清理，不再反向撤销已发布的 outbox / 审计；启动期恢复只处理本实例自身未完成的业务变更。
- **私有候选接收**由 `AdmissionService.Prepare` 处理。它在同一 SQLite 事务中先核实发布权，再检查单仓库和全实例的条数配额，用带独立操作号的 `receiving` 记录预留一个名额。单仓库与全实例条数上限是节点本地设置（默认 `4096` / `32768` 条，可在设置页「发布准入配额」调整，保存后下一次接收立即生效；环境变量只在设置表缺键时作为首次播种初值）。最后一个名额可用，条数已满则不登记。上传流写入同卷私有目录后，封存事务按实际大小检查字节配额，记录清单、摘要、大小和事件。登记后接收失败时，服务尽力立即将本次仍在接收的候选转为 `rejected`。残留文件不能证明接收成功，暂时无法读取也不能判定文件损坏。候选没有公开下载地址，不影响同摘要的合法已发布内容。
- **候选回收**将重启前遗留的 `receiving` 转为 `rejected`。本次启动后登记的 `receiving` 只有在超时且接收已不活跃时才由回收器转为 `rejected`。`staged` 和 `awaiting_review` 按登记期限转为 `expired`。终态记录保留且不再占用私有暂存配额。重开同一数据库和私有卷后，原发起人仍可凭原操作号查询。
- **终态私有字节清理**独立于配额释放——行离开三态时条数与字节配额即已归还，清扫只决定磁盘何时真正释放。回收器分批（每轮至多 256 份）选取 `bytes_swept = 0` 的终态候选：`published` 行的私有副本与活动存储重复（须确认回执资产号），`rejected` / `expired` 行的内容已无任何推进方，扫描事实与登记历史保留在行内，字节必须归还——否则攻击者反复投递被拒内容就能把磁盘只进不出地填满。摘要命中活跃保全的行本轮跳过，保全释放后下一轮自然入选。回收器在事务外删除私有字节，确认文件已移除后才将 `bytes_swept` 置为 `1`；删除失败不标记，后续轮次幂等重试。迁移 `0079` 将此前已发布记录的 `bytes_swept` 设为 `NULL`，保留现有副本供离线核对。
- **安全事件与旧审计并存**：请求入口生成本地请求标识，根据受信代理策略解析来源。登录审计区分凭据拒绝、已知身份源故障和原因未知；这些事实不改变客户端的认证错误外观。拒绝观察走有界队列，持久检查点和缺口窗口标记哪些时段有证据；不能从空列表推断期间没有拒绝。旧审计保留历史及确认，不从旧正文或凭据预览回填新事件。见[可信审计规格](specs/security-trusted-audit.md)。
- **原生 Raw/Maven 单件 PUT 与 Maven 网页上传**的审计完成事务一并提交资产、发布成功审计和候选的 `published` 状态，将候选关联到实际资产号，并按实际字节结算已预留的发布额度；网页上传的主文件候选与整批资产同事务提交，失败整批回滚。同步请求确定未发布时，服务尽力立即结束本次候选并释放预留。提交结果不明时先按原操作号核实，仍无法确认就保留预留及恢复材料，不补发成功事件。清理移动快照前在同一进程的资产写锁内重查意图状态，启动恢复裁决后才释放未结算的预留。
- **安全事件查询**：在生成的四条管理路由上先核实当前交互管理员，再解析筛选、校验游标或查询事件。列表按发生时间筛选、按持久入库顺序分页；签名游标绑定会话、节点、启动与留存代次，续页不延长首次签发的 15 分钟。原始投影可读和所查时段采集完整是两种状态。公共探针只从内存附带采集组件状态，`jianartifact_security_audit_collection_state` 只使用四个固定的 `state` 值；均不为审计状态新增数据库查询。详见[管理接口](API.md#设置与审计)。
- **改密记账**：既有账号的 HTTP 改密及本机管理员重设的改密子步骤共用同一条 SQLite 写路径。口令在事务外验证并计算哈希；事务内复核操作者资格、旧哈希和账号代次。只有真实变化才更新口令、升代、登记回执并追加安全事件；结果不明只回查原回执，不重试提交。这一库内账号代次也用于撤销此前签发的会话与 API Token，不代替灾备恢复时的库外安全时代。
- **账号级撤销**：停用账号、将全局角色从管理员降为普通用户、禁止网页登录，任一收窄在变更事务内推进账号代次；一次请求命中多项只升一次。重新启用或提升角色不降低代次。新会话须有匹配的持久记录，机器凭据须同时满足未被单项吊销及当前账号代次；普通重启不改变判据。仓库和用户组 ACL 继续实时判定，不靠全员失效来刷新权限。
- **协议鉴权**：管理会话使用 JWT；机器/协议访问使用 API Token 或对应协议凭据；ACL 由后端统一判断。
- **代理回源**：proxy 按需回源并缓存；出站 URL、DNS、重定向和凭据头按安全策略校验，防止内网访问、DNS 重绑定和凭据外泄。
- **出站代理池（FR-42）**：proxy 仓库可绑定一个全局出站代理（`http` / `socks5(h)` / 受管 `mihomo`），使该仓库的回源经指定出口。绑定随请求上下文穿透全部回源路径（通用制品、OCI、上游探活、Cargo、PyPI、NuGet）。**经代理不代表目标可信**：代理分支仍做与直连同级的校验（内网保留域名、字面 IP 一律拒绝），并对域名做一次「尽力而为」的本地解析——解析结果指向内网则拒绝，全部落在 Clash Fake-IP 段 `198.18.0.0/15` 则放行，**解析失败放行**（经代理时真实解析在代理侧，`socks5`/`socks5h` 在本实现中等价；把「本地解析不到」当不安全会让所有 Fake-IP 与内网无外网 DNS 的部署直接不可用）。受管 mihomo 子进程只监听 `127.0.0.1:<随机端口>`、`allow-lan: false`、随机认证凭据，环境变量按最小集注入（**`-v` 能力探测同样走最小集**，否则第三方二进制的 `/proc/<pid>/environ` 会带出 JWT / 代理主密钥 / 上游凭据），工作目录（含明文节点配置）随实例销毁并在启动期清扫残留。**就绪判定用真实认证握手**：端口是 `net.Listen` 拿后立即 `Close` 再交给子进程 bind 的，中间存在 TOCTOU 窗口——裸 TCP 探测分不清「是我的 mihomo」与「是抢占同端口的陌生进程」，会把回源流量（目标 URL + 随机口令）发给后者。故端口探测后追加一次 RFC 1929 认证握手（口令是每次启动新生成的 16 字节随机串，陌生进程不可能预知），握手失败视为端口被抢占并自动换端口重试，最多 3 次。**绑定合法性在保存阶段判定**：`Exists` 同时要求代理存在且 `enabled`，绑一个已停用的代理直接 `400`，而不是等运行时回源才 502；因此前端只在用户真的改动下拉时才提交 `outboundProxyId`——否则「原绑定事后被停用」的仓库连改描述都会被这一校验锁死。列表与单条的 `outboundProxyName` 是只读展示字段，由 `NameMap` / `NameByID` 批量补全，查询失败时降级为只回 id 并记日志。
  - **二进制路径解析**：`mihomoBin` 设置项 → 环境变量 `JIAN_MIHOMO_BIN` → 数据目录 `data/bin/mihomo` → 系统 `PATH`。设置项只在保存那一刻改变解析结果，因此变更后必须显式失效能力缓存（30 秒 TTL），否则界面继续按旧路径报告；已运行实例不重启，在下次回源或代理配置变更换了路径时按新路径重建。
  - **流量观测分两层**：采样层 `MihomoTrafficSampler` 定时读取受管实例的累计值、把**差值**折算进分钟桶写入 `mihomo_traffic_minute`（落盘有独立间隔，采样可频繁而写库稀疏）；展示层再按区间聚合出趋势与实时速率。**采样的输入必须是「累计值」而非「速率」**：mihomo 只提供自进程启动以来的累计字节，速率是我们两次采样求差得到的，重启造成的负差值按「该间隔增量未知」记 0 并重建基线。桶按 `(proxy_id, bucket_start)` 唯一，`bucket_start` 为分钟对齐的 Unix 秒，查询用左闭右开区间。**取数必须在锁外**：`Stats` 是回环上的 HTTP 调用（单代理最长 3 秒），持锁执行会把落盘与关停一起拖住；锁内只做纯内存的增量折算。**关停顺序**：采样器的 `Stop()` 必须排在 `db.Close()` 之前，它在退出时会做最后一次刷盘，与关库并发就会丢掉最后一个桶。
  - **该表有意不设外键**：流量历史是观测事实，不因代理配置被删除而消失（删了代理仍应能解释「昨晚那波带宽是谁吃的」），回收完全交给保留期（`storage_cleanup` 30 天），因此它也不能随代理级联删除。
- **快速 404 与负缓存**：未知仓库、禁用格式和无法确认的协议路径在路由层直接返回 404，不进入 blob 或上游访问。proxy/group 读先查本地缓存；明确确认制品不存在时按仓库 ID 与路径写入默认 60 秒负缓存，命中后直接返回 404。上游 5xx、超时、offline 或 auto-block 导致的不可判定失败不写负缓存；成功写入、回源缓存成功或删除后立即失效对应负缓存。
  - **毒缓存防护（Maven）**：写入前检查同坐标 `.pom` 是否已本地缓存且 `packaging` 非 `pom`，命中则不写——`pom` 能拿到而同坐标 `jar` 404 是 Maven 生态最典型的瞬时态（分两次发布、镜像毒缓存），锁死会让构建直接死锁。查找范围包含父 group（POM 常被别的成员先拉走），SNAPSHOT 时间戳文件名单独处理。
  - **级联失效**：负缓存键是 `(仓库, 路径)`，group 与成员是两套独立的键。成员写入、删除、配置变更、上线与连接重测都会级联清掉所有直接及嵌套父 group 的同路径条目；建父边时同时收主名与别名。负缓存为空时该路径 O(1) 早退，使「常态零成本」与「有毒时正确失效」并存。
  - **TTL 口径**：仓库级 `negativeCacheTtlSeconds`（`0` 关闭 / `1–3600` 自定义 / 缺省继承）**只能更短或关闭，不能更长，也不能把全局 `0` 重新打开**；group 层取所有可回源成员覆盖值与全局的更短者。客户端 `no-cache` / `Pragma: no-cache` 强刷仅在已认证主体上透传（该头零成本可构造，而制品读路径没有独立限流）。
- **Maven 请求级仓库快照**：协议分派阶段按主名或别名解析一次仓库，并把返回的主仓库对象挂入请求上下文；Maven 的鉴权、SNAPSHOT 解析、校验和现算与普通制品读取复用该快照，后续不因重命名或别名再次按字符串查库。group 的 `maven-metadata.xml` 另按成员配置顺序解析一次成员快照，并行读取后按配置顺序合并，保证单次请求内仓库配置与成员顺序稳定。
- **快速 404 与负缓存**：未知仓库、禁用格式和无法确认的协议路径在路由层直接返回 404，不进入 blob 或上游访问。proxy/group 读先查本地缓存；明确确认制品不存在时按仓库 ID 与路径写入默认 60 秒负缓存，命中后直接返回 404。上游 5xx、超时、offline 或 auto-block 导致的不可判定失败不写负缓存；成功写入、回源缓存成功或删除后立即失效对应负缓存。
- **缓存命中判定（proxy）**：判定点下沉到各 proxy 解析路径「先查本地、未命中再回源」的分叉处，由其产出 `CacheOutcome`（`hit` / `miss` / 未知），经请求上下文记录器回传给协议层；协议层仅当请求命中 **proxy 类型**仓库且来源可判定时才写入 `jianartifact.protocol.cache_result`，由协议指标中间件汇总为缓存命中率。hosted/group 一律保持未知——group 的首个命中成员无法在解析层可靠判定，宁可未知也不猜；判定未覆盖的路径也不写值，避免出现错的命中率。
- **SPA 回退白名单（FR-178）**：`mountStatic` 的 `NoRoute` 不再对任意路径回退 `index.html`，仅 `spaRoutePrefixes` 首段白名单内的前端路由回退，其余一律 404 + JSON；协议前缀拒绝保留作双保险，静态资源查找先于白名单判定。
- **根路径内容协商着陆页与 /llms.txt（FR-183）**：`mountStatic` 的 `NoRoute` 根分支（`name == ""`）由「无条件 `serveIndex`」改为按 `Accept` 协商——显式 `text/html` / `application/xhtml+xml` 仍是 SPA index，显式 `application/json` 返回 JSON 着陆页，其余（`*/*`、`text/plain`、缺失）返回 `text/plain` 着陆页，三者均带 `Vary: Accept`、`Cache-Control: no-cache` 与 `Link` 头；`/llms.txt` 走 `NoRoute` 的显式分支（在协议前缀拒绝之后、静态资源查找之前）输出 Markdown。数据经 `PublicRepositorySnapshot()` 取公开仓库快照与匿名开关（`httpserver` 以小型接口做类型断言接线，未实现时不 500 也不回退 HTML），渲染为 `internal/httpserver/landing.go` 的三个纯函数；匿名开关关闭时不列任何仓库名，查询失败仍 200 并降级为提示。
- **远程查询 CLI（FR-179）**：`jianartifact query` 是同一二进制内的远程客户端（`repos`/`ls`/`find`/`get`/`usage` 为只读查询；`api` 为通用兜底、可经 `-X` 调用写端点），不新增发布物；连接设置按「命令行 > 环境变量 > `~/.config/jianartifact/config.json` > 默认」合并。凭据边界：配置文件令牌只对该文件登记的服务端有效，`--server` 切换实例时不得沿用；带令牌时拒绝非回环明文 HTTP。响应先校验 `Content-Type`（收到 `text/html` 立即非零退出）再看状态码；空体、非 JSON 与超限响应的输出契约见 [`specs/agent-friendly-query.md`](specs/agent-friendly-query.md)。
- **格式启停**：`JIAN_ENABLED_FORMATS` 在启动时决定协议路由和格式后台任务；未启用格式返回 404。
- **部署探活**：`/healthz` 表示存活，`/readyz` 检查 SQLite 和 blob 目录是否就绪。
- **主机监控采集（逐网卡）**：本机 CPU / 内存 / 磁盘 / 进程 / 就绪每分钟采样一次、保留 30 天；网络由平台层**逐网卡**读取（Linux 读 `/proc/net/dev`、Windows 用 `GetIfTable2Ex`，均跳过回环），解析、过滤与求和下沉为**无平台标签的纯函数**以便跨平台单测。服务层按**同名网卡**与上一份样本配对算逐网卡速率——网卡新增（无同名上一份样本）或计数回退时速率留 `NULL`、不伪造 0——并同时落库「全部非回环网卡」的聚合值；查询可选 `interface` 参数（省略即全网卡聚合），选定后速率与累计总量都取该网卡，避免聚合量与单网卡混读。
- **定时任务调度（FR-44）**：维护类周期作业统一经 `internal/scheduler` 注册与运行（名称 + 间隔 + 执行函数），语义固化：启动不立即执行、间隔 ≤ 0 即禁用、单作业失败或 panic 隔离且不影响其他作业、同一作业不自我重叠；作业运行状态（执行 / 失败次数、最近执行与错误、是否在运行）经 `Status()` 进程内可读，供 FR-39 指标导出。当前已纳入孤立 blob 定时清理（`JIAN_BLOB_GC_INTERVAL`，`0` 禁用）；运营聚合、下载统计与主机采样的内部循环保持各自驱动，迁移须整体等价（见 [`specs/job-scheduler.md`](specs/job-scheduler.md)）。
- **指标导出（FR-39）**：`/metrics` 以 Prometheus 文本暴露格式输出**多类进程内**指标，当前族清单：制品协议请求计数（方法 / 状态码 / 缓存结果，复用协议指标钩子）、协议请求延迟直方图与在途并发（本次补强，见下）、定时任务作业状态（取自 FR-44 调度器快照）、进程运行时（协程 / 堆 / 累计 GC）、发布拒绝计数（FR-41）、上游断路器阻止事件与阻止态仓库数（FR-43）、解析失败计数与负缓存条目数；取值全部来自进程自身的计数器、仪表与运行时读数（阻止态仓库数取自状态机快照回调，同样不出进程），**抓取路径不查询数据库、不访问网络**，标签基数受控（未知方法与异常状态码归 `other`，路径 / 仓库名 / 用户不做标签）。端点匿名可见但**不输出版本等指纹信息**（与 `/healthz`、`/readyz`、`/api/v1/status` 脱敏口径一致），声明在 `api/openapi.yaml` 并由 devmock 同步；渲染为手写文本暴露格式，未引入指标 SDK（见 [`specs/prometheus-metrics.md`](specs/prometheus-metrics.md)）。**本次补强**追加 `jianartifact_protocol_request_duration_seconds{method,status}` 直方图（端到端口径：`auditctx` 计时起点 → 协议中间件内响应写出完成，桶边界为常量，标签不含 `cache_result`）与 `jianartifact_protocol_requests_in_flight` 无标签 gauge（在既有协议中间件内 `c.Next()` 前后成对增减，不新增中间件），既有族与标签零变化（见 [`specs/protocol-latency-and-in-flight-metrics.md`](specs/protocol-latency-and-in-flight-metrics.md)）。
- **外部身份源（FR-34/35）**：OIDC 与 LDAP 只作为**新增登录来源**（见 [ADR-0029](adr/0029-external-identity-providers.md)）——协议侧校验通过后由 `domain.AuthService` 这**单一签发点**签发与本地登录同构的 JWT，下游 ACL / 审计 / 冻结窗口不感知来源差异。用户按 `external_subject`（OIDC `sub` / LDAP DN）绑定 → 用户名绑定 → 建号（角色固定 `user`、不设本地口令），**管理员账号与内置主体不参与自动绑定**；OIDC 客户端密钥与 LDAP 服务账号口令等凭据只从环境变量解析，未配置 issuer / URL 时整组不启用（OIDC 端点 404、登录不回退目录），身份源不可达不影响本地管理员登录。LDAP 支持「服务账号检索 → 用户本人 bind」与「DN 模板直接 bind」两种模式，**空口令在连接目录之前即拒绝**（匿名绑定在空口令下会成功），用户名进过滤器前转义，证书严格校验且不提供跳过开关。

## 6. 备份、搬迁与写入冻结

实例间的数据搬运只有**节点备份包**一条通道，没有节点角色、水位、凭据或拓扑：

- **备份包**：自包含归档 `${JIAN_DATA_DIR}/backups/jianartifact-backup-<packageId>.tar.gz`，内含 `manifest.json`、`VACUUM INTO` 一致性快照、`blobs.index` 与内容寻址 blob；另有侧车索引 `${JIAN_DATA_DIR}/backups/<packageId>.index` 用于 O(索引) 求差。包内只含数据不含密钥（见 §4 与 [`adr/0027`](adr/0027-package-based-node-backup-and-relocation.md)）。
- **双模式生成**：热备份不停服（`VACUUM INTO` 走独立连接，不占用业务主连接池）；冻结窗口模式先停写再取快照。
- **无登录下载**：`GET /api/v1/backups/{id}/download` 接受由启动密钥派生的 HMAC 签名令牌，新机器无需登录即可按 Range 断点续传拉包。
- **导入**：CLI 直传 / URL 拉取（含 SSRF 防护）/ Web 分片上传三通道，统一走「校验 → 合并 blob → 暂存 db → 写 `restore.pending`」，数据库替换只能由启动期 `ApplyPendingRestore` 在 `persistence.Open` 之前完成（先留 `pre-restore-<ts>/` 回滚点）。
- **写入冻结窗口（FR-135）**：写栅栏是运行时可冻结的有界窗口。所有写服务（仓库、设置、制品、格式元数据、发布策略、用户、令牌、迁移、认证）共用同一个 `FreezeController` 实例；冻结期间 HTTP 层以 503 + `write_frozen` 拒绝业务与管理写入，仅放行读方法、登录、维护命名空间与备份导入/上传出口。只替换其中一部分写路径会让"停写"语义漏网，故必须统一走同一控制器。窗口**必须有界**（`until` 不超过 `now+24h`，`ttlSeconds` 缺省 7200），不提供无限期冻结。冻结状态持久化在**数据目录根的 `write-freeze.json`**（FR-135 加固）：每次冻结/解冻原子落盘（tmp+rename），启动回读——搬迁窗口中途重启不再静默放写；回读失败或文件损坏按「冻结且需手动解冻」的安全失败方向兜底。该文件是**本机运维状态**而非业务数据：restore 替换的是 db 与 blob，数据目录根不动，因此换库恢复后本机冻结状态仍然保留（这正是所要语义——恢复完成后仍需管理员显式解冻才放写）。落盘回读仅 serve 路径装配；离线 admin 子命令（reset/backfill/mfa-claim 等）是运维恢复手段，不加载冻结文件，避免「无有效管理员 + 冻结未解」的恢复死锁。**启动自愈是冻结闸门的显式例外**：迁移服务的 `RecoverInterruptedOnStartup`（原名 `FailInterruptedRunning`，改名以在命名上标明「仅启动期」，防止被请求路径误用）把上个进程遗留的 `running` 任务标成 `failed`、等人工 resume，它不过 `requireBusinessWrite`——它是启动期一次性自愈、不产生业务数据变更，若也受冻结约束，则「冻结 → 备份 → 重启 → 解冻」这条搬迁标准流程会在重启环节被自己锁死（服务起不来，systemd 无限重启）。冻结期间**用户发起**的迁移写（discover / start / resume / cancel）仍全部经过闸门，例外仅限该方法。
- **节点本地配置不随包迁移**：`public_url`、域名白名单、回源 Token、TLS 与各类密钥都按实例本地处理，导入后必须自行配置。

## 7. 0.8.0 发布边界与复制通道退役

0.8.0 已发布（`VERSION=0.8.0`）。本版的搬迁能力以备份包为单位，并已通过真机演练（热备份与深度校验、签名链接无登录下载与 Range、冻结窗口、三通道导入、重启原子替换）。

- **退役**：实时复制通道（0.7.0 对等复制、0.8.0 主备级联树、逐跳凭据）整体退役，功能面与页面/CLI/诊断读模型一并移除，见 FR-138 与 [`adr/0027`](adr/0027-package-based-node-backup-and-relocation.md)。
- **退役时保留复用**：原子 operation envelope 与 `asset_mutation` 事务边界、`BusinessWriteGate`（现由 `FreezeController` 承载冻结语义）、内容寻址 blob 合并逻辑继续保留——退役不得一刀切删除。
- **数据表**：复制期表默认保留不 DROP（见 §4）。
- **不做**：不做自动选主、自动换父、双主写入、跨分支合并或跨节点主机监控；不再提供任何复制端点、节点角色环境变量与配对流程。

历史实现与验收证据见 [`docs/specs/primary-standby-replication.md`](specs/primary-standby-replication.md)、[`docs/specs/cluster-observability.md`](specs/cluster-observability.md) 与 [`docs/adr/0023-*`](adr/0023-primary-standby-replication.md)（已随 ADR-0027 退役，仅供追溯）。

## 8. 接口与部署

- 管理 REST 的字段和路径以 `api/openapi.yaml` 为唯一真源；生成 Go 接口、前端 client 和 devmock 后再更新概览文档。
- 原生协议端点不进入 OpenAPI，由各格式规格定义，但复用后端鉴权、ACL、写门和生命周期协调器。
- 当前部署路径是单二进制、Docker/Compose、rootless systemd 或单实例 RWO Helm/Kubernetes；每个实例使用独立数据目录，实例间只通过备份包搬运数据。

## 9. 活跃决策与明确不做

活跃决策见 [`docs/adr/README.md`](adr/README.md)，重点包括 SQLite/blob（ADR-0002）、OpenAPI-first（ADR-0004）、单二进制（ADR-0005）、部署编排（ADR-0007）、v2 operation envelope（ADR-0020）、原子制品操作与回收（ADR-0014/0019/0024）以及**以一致性备份包取代实时复制的搬迁模型（ADR-0027，取代 ADR-0023 / ADR-0026 在搬迁用途上的定位）**。

当前不做：外部数据库作为默认后端、S3 作为默认 blob、消息队列、全局分布式协调、实时复制与节点角色、自动选主、自动换父、双主写入、跨节点主机监控和 CGO 依赖。改变这些边界必须先更新对应架构决策。

## 未发布安全增量

- 启动时先取得数据目录进程锁。外部恢复凭据位于 `recovery/`，与 SQLite 快照分离。源、目标通过离线挑战和 Ed25519 签名交接，校验当前安全表摘要、备份、恢复标识、目标和时代。替换前写入进度标记，替换后失效旧凭据，确认时复核水位并独占消费授权。隔离期只启动回环审核服务，不启动调度器。操作与失败边界见 [运维手册](OPERATIONS.md)。
- 准入流程继续先校验私有对象的大小与摘要。主进程读取文件头识别归档，受限子进程检查归档结构，父进程复核回传摘要。原生 Linux 默认使用 systemd 用户单元，官方容器使用[受限扫描子进程](adr/0038-container-scan-isolation.md)，Windows 由 AppContainer 和 Job Object 隔离。候选通过标准输入传入，子进程只返回摘要和受限规则标识。结构检查的限制和不支持的平台见运维手册。
- `security_delivery_recipient` 将外发记录关联到原管理员和账号代次。SQLite 触发器在用户状态、角色、代次、邮箱或 QQ 绑定变化时使相关目标失效。派发时按原身份重新核对，旧记录无绑定则停止投递，脱敏字段只供展示。

- 无可信源重建只允许在新目录创建独立库。旧包保留在隔离目录，本机一次性重建凭据与源端签名授权分开处理。库外状态与库内恢复标识不匹配时拒绝启动。
- 候选提升前复核引擎、规则、解析配置、租约代次、摘要和覆盖率。协议层把回执钩子传给资产最终事务。npm 多附件、Cargo 索引、NuGet 和 PyPI 格式元数据、OCI blob 和 manifest 以及迁移导入在资产可见前写回准入结果。人工放行只接受可用单资产流程完成的 Raw 或 Maven 候选。

## 节点安全策略

按 [ADR-0037](adr/0037-security-and-supply-chain-policy.md) 在启动时读取管理员提供的策略。HTTP 和 TLS 的监听器共享连接上限。来源解析后的请求按全局、来源及仓库领取令牌和并发名额，空闲正文读取使用逐次读期限。配置缺省时不引入新限制，原有认证和恢复闸继续适用。

- 来源名单使用 auditctx 中确认的地址。应用层边界检查覆盖已知与未知长度正文。达到异常阈值后通过原安全事件队列记录 request.anomaly，冷却和速率计数仅驻留内存。
- OSV 快照在独立的 SQLite 文件中按生态事务替换。查询按生态区分版本序，不把未知范围视为未命中。运维导入的资料须来自受信任来源。
- 镜像层由原有隔离框架启动的 layer-worker 流式检查。主进程校验实际字节与报告的摘要、长度和编码，报告仅保留固定分类。代理清单验证不将待查层直接写入缓存。
- 仓库策略以主名配置，在装配或首次使用时绑定仓库 ID。重命名时同步更新策略，避免下一次启动失去名称关联。内容治理预检整个写入批次，最终事务复核仓库身份。摘要策略使用 content_pin 和 pending_pin 两张表，核准待处理的摘要不会直接创建资产。读取时只向客户端交付同一份校验过的临时副本。
- 代理验签使用本机固定公钥和私有目录中的离线 Sigstore bundle，受控调用 cosign。普通制品验证实际内容，OCI 清单验证 simple-signing 载荷绑定的镜像来源与清单摘要，层及配置按可信清单中的摘要验证。外部命令在获取写锁之前执行。详见[运维手册](OPERATIONS.md#节点安全策略)。
