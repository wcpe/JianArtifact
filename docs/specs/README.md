# 功能规格（specs）

规格是功能开发期的详细工作稿：集中记录“要什么、怎么做、任务、验收”。它不替代 PRD、ARCHITECTURE、API 或 ADR，也不把未实现目标伪装成当前代码。

> **命名约定**：文件名只写语义主题（`<主题短横线>.md`），不带版本号。版本归属写在文件内的状态行、PRD 与 CHANGELOG——同一规格的「开发窗口」与「实际交付版本」可能不同（已有实例：`web-configurable-runtime-settings` 的内容随 v0.13.0 交付），带版本号的文件名会失真且随版本窗口滚动不断过期。下表小节标题中的版本号仅表示交付窗口分组，与文件名无关。

## 1. 文档分层

| 层级     | 文件                                               | 责任                                 |
| -------- | -------------------------------------------------- | ------------------------------------ |
| 需求登记 | [`../PRD.md`](../PRD.md)                           | 一条 FR、优先级、状态和版本归属      |
| 当前架构 | [`../ARCHITECTURE.md`](../ARCHITECTURE.md)         | 当前实现的模块、数据和依赖边界       |
| API 真源 | [`../../api/openapi.yaml`](../../api/openapi.yaml) | 管理 API 的字段、路径和生成输入      |
| 架构决策 | [`../adr/README.md`](../adr/README.md)             | 为什么采用或否决某种长期方案         |
| 功能规格 | 本目录                                             | 某个 FR 的开发目标、设计、任务和验收 |

## M4 安全与供应链（2027-01-02 已审核）

依次实施以下条目，共用 [ADR-0037](../adr/0037-security-and-supply-chain-policy.md)。

| 需求  | 规格                                                               | 主题                          | 状态                 |
| ----- | ------------------------------------------------------------------ | ----------------------------- | -------------------- |
| FR-49 | [request-budgets.md](request-budgets.md)                           | 多维限流、连接与慢请求防护    | 开发完成，待用户验收 |
| FR-50 | [application-protection.md](application-protection.md)             | IP 名单、异常检测与应用层防护 | 开发完成，待用户验收 |
| FR-51 | [vulnerability-mirror.md](vulnerability-mirror.md)                 | 本地漏洞库镜像与五种坐标匹配  | 开发完成，待用户验收 |
| FR-52 | [container-layer-inspection.md](container-layer-inspection.md)     | Docker 与 OCI 镜像层静态扫描  | 开发完成，待用户验收 |
| FR-75 | [artifact-curation.md](artifact-curation.md)                       | 制品内容治理策略链            | 开发完成，待用户验收 |
| FR-76 | [hash-pinning.md](hash-pinning.md)                                 | 制品摘要固定与代理首次隔离    | 开发完成，待用户验收 |
| FR-77 | [upstream-cosign-verification.md](upstream-cosign-verification.md) | 上游镜像与制品的 cosign 验签  | 开发完成，待用户验收 |

## 2. 0.13.0 规格（已发布）

`0.13.0` 已发布。该窗口交付代理回源正确性、上游韧性、维护控制台、运行期策略配置、Maven 清理诊断、SPA 回退收窄、agent 查询、升级向导与 MFA 自助能力。

| FR                                         | 规格                                                                           | 主题                                                               | 状态           |
| ------------------------------------------ | ------------------------------------------------------------------------------ | ------------------------------------------------------------------ | -------------- |
| FR-154                                     | [`group-two-phase-budget.md`](group-two-phase-budget.md)                       | group 回源预算解耦（两阶段）                                       | 已交付@v0.13.0 |
| FR-155                                     | [`upstream-slow-not-unreachable.md`](upstream-slow-not-unreachable.md)         | 断路器不复用「回源慢」作不可达判据                                 | 已交付@v0.13.0 |
| FR-156                                     | [`proxy-timeout-tuning-config.md`](proxy-timeout-tuning-config.md)             | group 成员超时与负缓存 TTL 配置化                                  | 已交付@v0.13.0 |
| FR-157                                     | [`proxy-resolve-observability.md`](proxy-resolve-observability.md)             | 代理解析结果可观测                                                 | 已交付@v0.13.0 |
| FR-158                                     | [`upstream-failure-classification.md`](upstream-failure-classification.md)     | 回源失败原因五分类                                                 | 已交付@v0.13.0 |
| FR-159                                     | [`upstream-health-history.md`](upstream-health-history.md)                     | 上游健康历史                                                       | 已交付@v0.13.0 |
| FR-160 / FR-161 / FR-162 / FR-163 / FR-164 | [`maintenance-cleanup-console.md`](maintenance-cleanup-console.md)             | 维护与清理控制台（存储体检 / 任务队列 / 定向清理 / 页面 / 回收站） | 已交付@v0.13.0 |
| FR-173 / FR-174                            | [`web-configurable-runtime-settings.md`](web-configurable-runtime-settings.md) | 运行期策略配置 Web 化 / 退役配置清理                               | 已交付@v0.13.0 |
| FR-175 / FR-176 / FR-177                   | [`maven-version-trash.md`](maven-version-trash.md)                             | Maven 版本级清理、跨仓同坐标诊断与包名搜索                         | 已交付@v0.13.0 |
| FR-178 / FR-179                            | [`agent-friendly-query.md`](agent-friendly-query.md)                           | SPA 回退白名单 / 面向 AI agent 的远程查询 CLI                      | 已交付@v0.13.0 |
| FR-180                                     | [`upgrade-wizard-mfa-selfservice.md`](upgrade-wizard-mfa-selfservice.md)       | 平滑升级向导与 MFA Web 自助闭环                                    | 已交付@v0.13.0 |

> 同窗口另含一条**不单列 FR 的缺陷修正**（FIX-1）：group 读路径把不可判定失败折叠成 404 —— 现按 `ResolveFailure` 分流为 `Confirmed→404` / `含超时→504` / `其余不可判定→502`。该条属 FR-110 已交付实现的归真，只记 CHANGELOG 与 PRD 括注，理由见 [`group-two-phase-budget.md`](group-two-phase-budget.md) §2.3。

## 2.1 main 合入的后续条目（下一窗口尚未开启）

以下能力均已合入 `main`。用户于 2027-01-01 确认 FR-39 补强及 FR-181–FR-183 验收通过。FR-184、FR-185 仍待用户验收。下一开发窗口尚未开启。

| FR            | 规格                                                                                     | 主题                             | 状态                       |
| ------------- | ---------------------------------------------------------------------------------------- | -------------------------------- | -------------------------- |
| FR-39（补强） | [`protocol-latency-and-in-flight-metrics.md`](protocol-latency-and-in-flight-metrics.md) | 协议请求延迟直方图与在途并发     | 开发完成，验收通过，待发版 |
| FR-181        | [`core-path-benchmarks.md`](core-path-benchmarks.md)                                     | 核心路径 Go Benchmark 套件       | 开发完成，验收通过，待发版 |
| FR-182        | [`http-load-harness.md`](http-load-harness.md)                                           | 真实服务 HTTP 压测 harness       | 开发完成，验收通过，待发版 |
| FR-183        | [`agent-friendly-landing.md`](agent-friendly-landing.md)                                 | 根路径内容协商着陆页与 /llms.txt | 开发完成，验收通过，待发版 |
| FR-184        | [`public-portal.md`](public-portal.md)                                                   | 公开制品门户与管理入口分离       | 开发完成，待用户验收       |
| FR-185        | [`package-catalog.md`](package-catalog.md)                                               | 结构化索引与包分页               | 开发完成，待用户验收       |

### 后台可靠性修复（已合入主线，待用户验收）

- FR-186 [管理网页文件传输](web-artifact-transfer.md)、[删除复核](admin-reliability.md) 与 [统一制品操作](asset-operations-api.md)。
- FR-187 [任务与可靠性](admin-reliability.md)、[仓库浏览与使用说明](browse-usage.md) 和 [风险调查](security-investigation.md)。

### M3 存储与运维（2027-01-01 用户确认验收通过）

| 需求  | 规格                                                                     | 内容                        | 状态                       |
| ----- | ------------------------------------------------------------------------ | --------------------------- | -------------------------- |
| FR-37 | [optional-s3-blob-storage.md](optional-s3-blob-storage.md)               | 可选 S3 兼容制品存储        | 开发完成，验收通过，待发版 |
| FR-45 | [offline-mirror.md](offline-mirror.md)                                   | 离线镜像预取与同步          | 开发完成，验收通过，待发版 |
| FR-46 | [storage-migration-and-integrity.md](storage-migration-and-integrity.md) | 存储迁移与离线完整性校验    | 开发完成，验收通过，待发版 |
| FR-47 | [kubernetes-deployment.md](kubernetes-deployment.md)                     | Helm 与 Kubernetes 部署补强 | 开发完成，验收通过，待发版 |
| FR-48 | [windows-native-release-smoke.md](windows-native-release-smoke.md)       | Windows 发布资产原生验收    | 开发完成，验收通过，待发版 |

## 2.2 0.12.0 规格（已发布）

`0.12.0` 收尾 M3 剩余条目并改造搜索体验（`VERSION=0.12.0`，已随附注 tag `v0.12.0` 发布）。下表 FR 状态为发版时的定稿。

| FR              | 规格                                                                                 | 主题                          | 状态           |
| --------------- | ------------------------------------------------------------------------------------ | ----------------------------- | -------------- |
| FR-36           | [`user-groups-and-fine-grained-actions.md`](user-groups-and-fine-grained-actions.md) | 用户组与更细粒度权限动作      | 已交付@v0.12.0 |
| FR-40           | [`auto-backup-and-drill.md`](auto-backup-and-drill.md)                               | 周期化自动备份与恢复演练      | 已交付@v0.12.0 |
| FR-43           | [`upstream-circuit-breaker.md`](upstream-circuit-breaker.md)                         | 上游断路器补强                | 已交付@v0.12.0 |
| FR-149 / FR-153 | [`search-index-and-performance.md`](search-index-and-performance.md)                 | 搜索索引与查询性能 / 搜索建议 | 已交付@v0.12.0 |
| FR-150 / FR-151 | [`search-package-aggregation.md`](search-package-aggregation.md)                     | 包级聚合与分层排序 / 主从双栏 | 已交付@v0.12.0 |

## 2.3 0.11.0 规格（已发布）

`0.11.0` 是 M3 认证与运维窗口（`VERSION=0.11.0`，已随附注 tag `v0.11.0` 发布）。

| FR       | 规格                                                               | 主题                       | 状态           |
| -------- | ------------------------------------------------------------------ | -------------------------- | -------------- |
| FR-44    | [`job-scheduler.md`](job-scheduler.md)                             | 定时任务调度器             | 已交付@v0.11.0 |
| FR-39    | [`prometheus-metrics.md`](prometheus-metrics.md)                   | Prometheus 指标导出        | 已交付@v0.11.0 |
| FR-34/35 | [`external-identity-providers.md`](external-identity-providers.md) | 外部身份源（OIDC/LDAP）    | 已交付@v0.11.0 |
| FR-41    | [`storage-governance.md`](storage-governance.md)                   | 存储治理（配额/清理/保留） | 已交付@v0.11.0 |

## 3. 0.9.0 规格（已发布）

`0.9.0` 是控制台体验收敛线（`VERSION=0.9.0`，已发布）。该窗口只对「需要 spec 的净新能力」立规格；增强既有 FR 的收敛项直接登记在 `docs/PRD.md` §4.4.1。

| FR     | 规格                                                 | 主题               | 状态          |
| ------ | ---------------------------------------------------- | ------------------ | ------------- |
| FR-139 | [`i18n-language-policy.md`](i18n-language-policy.md) | 界面语言策略与切换 | 已交付@v0.9.0 |

## 4. 0.8.0 规格（已发布）

`0.8.0` 已发布（`VERSION=0.8.0`）。下表是 0.8.0 窗口的主规格，全部随 v0.8.0 交付或退役；正文保留为验收证据。

| FR     | 规格                                                                                                   | 主题                                     | 状态   |
| ------ | ------------------------------------------------------------------------------------------------------ | ---------------------------------------- | ------ |
| FR-105 | [`atomic-asset-replication.md`](atomic-asset-replication.md)                                           | 原子 operation、blob 与级联中继完整性    | 已交付 |
| FR-115 | [`primary-standby-replication.md`](primary-standby-replication.md)                                     | 主备级联树、父子边和受控恢复             | 已退役 |
| FR-119 | [`cluster-observability.md`](cluster-observability.md)、[`primary-sync-view.md`](primary-sync-view.md) | 集群页面、直接邻接同步监控与同步观测增强 | 已退役 |
| FR-121 | [`primary-standby-pull-credentials.md`](primary-standby-pull-credentials.md)                           | 父子边逐跳拉取凭据                       | 已退役 |
| FR-53  | [`operations-dashboard.md`](operations-dashboard.md)                                                   | 业务运营仪表盘                           | 已交付 |
| FR-120 | [`host-monitoring.md`](host-monitoring.md)                                                             | 仅当前实例主机监控                       | 已交付 |
| FR-122 | [`admin-observability-mock-matrix.md`](admin-observability-mock-matrix.md)                             | 管理控制台 DevMock 验收矩阵              | 已交付 |
| FR-132 | [`node-backup-and-relocation.md`](node-backup-and-relocation.md)                                       | 节点备份包、冻结窗口与三通道导入         | 已交付 |
| FR-117 | [`notification-center.md`](notification-center.md)                                                     | 消息中心（已于 v0.8.0 整体退役）         | 已退役 |

标为「已退役」的规格只保留为历史证据：其描述的角色、凭据、水位、拓扑与集群页面在当前代码中已不存在（见 FR-138 与 [`../adr/0027`](../adr/0027-package-based-node-backup-and-relocation.md)），不得作为部署或接口依据。

其它 `0.8.0-*` 文件分别对应格式、迁移、部署安全、生命周期和控制台子能力；以文件头的 FR、状态和目标版本为准。

## 5. 历史规格

`0.1.0`–`0.7.1` 的规格保留用于验收证据和决策追溯。尤其是 `0.7.0-replication-*` 中的双向对等、全互联和共享令牌是历史模型；其后的级联树模型（FR-115/105/121/119）亦已随 FR-138 整体退役，当前搬迁以一致性备份包为单位，任何旧复制规格都不能照旧部署。

## 6. 编写规则

- 命中新数据模型、外部接口、跨模块、并发/事务/状态机或架构决策时，必须先写规格。
- 规格状态必须诚实：`开发中`、`开发完成，待用户验收`、`开发完成，验收通过，待发版` 或历史交付状态。
- 规格引用 ADR，不复制 ADR 的决策正文；架构改变必须同步 ARCHITECTURE 和相关 ADR。
- API 先改 `api/openapi.yaml`，再生成代码和 devmock；规格不能成为第二份字段真源。
- 验收要区分自动化、集成、真实服务、浏览器/客户端和真机证据；`BUILD SUCCESSFUL` 不等于功能验收。

模板见 [`_template.md`](_template.md)。
