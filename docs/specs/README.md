# 功能规格（specs）

规格是功能开发期的详细工作稿：集中记录“要什么、怎么做、任务、验收”。它不替代 PRD、ARCHITECTURE、API 或 ADR，也不把未实现目标伪装成当前代码。

## 1. 文档分层

| 层级     | 文件                                               | 责任                                 |
| -------- | -------------------------------------------------- | ------------------------------------ |
| 需求登记 | [`../PRD.md`](../PRD.md)                           | 一条 FR、优先级、状态和版本归属      |
| 当前架构 | [`../ARCHITECTURE.md`](../ARCHITECTURE.md)         | 当前实现的模块、数据和依赖边界       |
| API 真源 | [`../../api/openapi.yaml`](../../api/openapi.yaml) | 管理 API 的字段、路径和生成输入      |
| 架构决策 | [`../adr/README.md`](../adr/README.md)             | 为什么采用或否决某种长期方案         |
| 功能规格 | 本目录                                             | 某个 FR 的开发目标、设计、任务和验收 |

## 2. 0.14.0 规格（开发完成，待用户验收）

`0.14.0` 窗口内的 FR 分散在多个并行 PR；本表只登记已经落到本分支的条目，其余条目由各自 PR 补登。

| FR              | 规格                                                               | 主题                                          | 状态                 |
| --------------- | ------------------------------------------------------------------ | --------------------------------------------- | -------------------- |
| FR-178 / FR-179 | [`0.14.0-agent-friendly-query.md`](0.14.0-agent-friendly-query.md) | SPA 回退白名单 / 面向 AI agent 的远程查询 CLI | 开发完成，待用户验收 |

## 2.1 0.13.0 规格（开发完成，待用户验收）

`0.13.0` 是**代理回源正确性与上游韧性**窗口：修正「慢被当成不存在」的语义缺陷，并把此前硬编码的超时预算与负缓存 TTL 开放为配置。起因是一次线上现象——group 仓库下某坐标的 POM 全部 200、同坐标的 jar 全部 404，且只与制品体积相关。

| FR                                         | 规格                                                                                     | 主题                                                               | 状态                 |
| ------------------------------------------ | ---------------------------------------------------------------------------------------- | ------------------------------------------------------------------ | -------------------- |
| FR-154                                     | [`0.13.0-group-two-phase-budget.md`](0.13.0-group-two-phase-budget.md)                   | group 回源预算解耦（两阶段）                                       | 开发完成，待用户验收 |
| FR-155                                     | [`0.13.0-upstream-slow-not-unreachable.md`](0.13.0-upstream-slow-not-unreachable.md)     | 断路器不复用「回源慢」作不可达判据                                 | 开发完成，待用户验收 |
| FR-156                                     | [`0.13.0-proxy-timeout-tuning-config.md`](0.13.0-proxy-timeout-tuning-config.md)         | group 成员超时与负缓存 TTL 配置化                                  | 开发完成，待用户验收 |
| FR-157                                     | [`0.13.0-proxy-resolve-observability.md`](0.13.0-proxy-resolve-observability.md)         | 代理解析结果可观测                                                 | 开发完成，待用户验收 |
| FR-158                                     | [`0.13.0-upstream-failure-classification.md`](0.13.0-upstream-failure-classification.md) | 回源失败原因五分类                                                 | 开发完成，待用户验收 |
| FR-159                                     | [`0.13.0-upstream-health-history.md`](0.13.0-upstream-health-history.md)                 | 上游健康历史                                                       | 开发完成，待用户验收 |
| FR-160 / FR-161 / FR-162 / FR-163 / FR-164 | [`0.13.0-maintenance-cleanup-console.md`](0.13.0-maintenance-cleanup-console.md)         | 维护与清理控制台（存储体检 / 任务队列 / 定向清理 / 页面 / 回收站） | 开发完成，待用户验收 |
| FR-175 / FR-176                            | [`0.14.0-maven-version-trash.md`](0.14.0-maven-version-trash.md)                         | Maven 版本级清理与资产回收站 / 跨仓同坐标诊断                      | 开发完成，待用户验收 |

> 同窗口另含一条**不单列 FR 的缺陷修正**（FIX-1）：group 读路径把不可判定失败折叠成 404 —— 现按 `ResolveFailure` 分流为 `Confirmed→404` / `含超时→504` / `其余不可判定→502`。该条属 FR-110 已交付实现的归真，只记 CHANGELOG 与 PRD 括注，理由见 [`0.13.0-group-two-phase-budget.md`](0.13.0-group-two-phase-budget.md) §2.3。

## 2.0 0.14.0 规格（开发中）

`0.14.0` 是**配置可用性**窗口：把「只能改环境变量 + 重启」的运行期策略搬上设置页。

| FR            | 规格                                                                                                   | 主题                            | 状态                 |
| ------------- | ------------------------------------------------------------------------------------------------------ | ------------------------------- | -------------------- |
| FR-173        | [`0.14.0-web-configurable-runtime-settings.md`](0.14.0-web-configurable-runtime-settings.md)           | 运行期策略配置 Web 化（13 项）  | 开发中，待用户验收   |
| FR-174        | [`0.14.0-web-configurable-runtime-settings.md`](0.14.0-web-configurable-runtime-settings.md)           | 退役配置清理（`sync_*`）        | 开发中，待用户验收   |
| FR-180        | [`0.14.0-upgrade-wizard-mfa-selfservice.md`](0.14.0-upgrade-wizard-mfa-selfservice.md)                 | 平滑升级向导与 MFA Web 自助闭环 | 开发中               |
| FR-182        | [`0.14.0-http-load-harness.md`](0.14.0-http-load-harness.md)                                           | 真实服务 HTTP 压测 harness      | 开发完成，待用户验收 |
| FR-39（补强） | [`0.14.0-protocol-latency-and-in-flight-metrics.md`](0.14.0-protocol-latency-and-in-flight-metrics.md) | 协议请求延迟直方图与在途并发    | 开发完成，待用户验收 |
| FR-181        | [`0.14.0-core-path-benchmarks.md`](0.14.0-core-path-benchmarks.md)                                     | 核心路径 Go Benchmark 套件      | 开发完成，待用户验收 |

> 本窗口只搬「运行期策略」。**启动期固定项**（监听地址 / 数据目录 / TLS / 启用格式 / 连接池）与**凭据密钥**刻意不进 UI——前者改完必须重启或会让实例起不来，后者进 UI 就多一个泄露面。

## 2.1 0.12.0 规格（已发布）

`0.12.0` 收尾 M3 剩余条目并改造搜索体验（`VERSION=0.12.0`，已随附注 tag `v0.12.0` 发布）。下表 FR 状态为发版时的定稿。

| FR              | 规格                                                                                               | 主题                          | 状态           |
| --------------- | -------------------------------------------------------------------------------------------------- | ----------------------------- | -------------- |
| FR-36           | [`0.12.0-user-groups-and-fine-grained-actions.md`](0.12.0-user-groups-and-fine-grained-actions.md) | 用户组与更细粒度权限动作      | 已交付@v0.12.0 |
| FR-40           | [`0.12.0-auto-backup-and-drill.md`](0.12.0-auto-backup-and-drill.md)                               | 周期化自动备份与恢复演练      | 已交付@v0.12.0 |
| FR-43           | [`0.12.0-upstream-circuit-breaker.md`](0.12.0-upstream-circuit-breaker.md)                         | 上游断路器补强                | 已交付@v0.12.0 |
| FR-149 / FR-153 | [`search-index-and-performance.md`](search-index-and-performance.md)                               | 搜索索引与查询性能 / 搜索建议 | 已交付@v0.12.0 |
| FR-150 / FR-151 | [`search-package-aggregation.md`](search-package-aggregation.md)                                   | 包级聚合与分层排序 / 主从双栏 | 已交付@v0.12.0 |

## 2.1 0.11.0 规格（已发布）

`0.11.0` 是 M3 认证与运维窗口（`VERSION=0.11.0`，已随附注 tag `v0.11.0` 发布）。

| FR       | 规格                                                                             | 主题                       | 状态           |
| -------- | -------------------------------------------------------------------------------- | -------------------------- | -------------- |
| FR-44    | [`0.11.0-job-scheduler.md`](0.11.0-job-scheduler.md)                             | 定时任务调度器             | 已交付@v0.11.0 |
| FR-39    | [`0.11.0-prometheus-metrics.md`](0.11.0-prometheus-metrics.md)                   | Prometheus 指标导出        | 已交付@v0.11.0 |
| FR-34/35 | [`0.11.0-external-identity-providers.md`](0.11.0-external-identity-providers.md) | 外部身份源（OIDC/LDAP）    | 已交付@v0.11.0 |
| FR-41    | [`0.11.0-storage-governance.md`](0.11.0-storage-governance.md)                   | 存储治理（配额/清理/保留） | 已交付@v0.11.0 |

## 3. 0.9.0 规格（已发布）

`0.9.0` 是控制台体验收敛线（`VERSION=0.9.0`，已发布）。该窗口只对「需要 spec 的净新能力」立规格；增强既有 FR 的收敛项直接登记在 `docs/PRD.md` §4.4.1。

| FR     | 规格                                                             | 主题               | 状态          |
| ------ | ---------------------------------------------------------------- | ------------------ | ------------- |
| FR-139 | [`0.8.1-i18n-language-policy.md`](0.8.1-i18n-language-policy.md) | 界面语言策略与切换 | 已交付@v0.9.0 |

## 4. 0.8.0 规格（已发布）

`0.8.0` 已发布（`VERSION=0.8.0`）。下表是 0.8.0 窗口的主规格，全部随 v0.8.0 交付或退役；正文保留为验收证据。

| FR     | 规格                                                                                                               | 主题                                     | 状态   |
| ------ | ------------------------------------------------------------------------------------------------------------------ | ---------------------------------------- | ------ |
| FR-105 | [`0.8.0-atomic-asset-replication.md`](0.8.0-atomic-asset-replication.md)                                           | 原子 operation、blob 与级联中继完整性    | 已交付 |
| FR-115 | [`0.8.0-primary-standby-replication.md`](0.8.0-primary-standby-replication.md)                                     | 主备级联树、父子边和受控恢复             | 已退役 |
| FR-119 | [`0.8.0-cluster-observability.md`](0.8.0-cluster-observability.md)、[`primary-sync-view.md`](primary-sync-view.md) | 集群页面、直接邻接同步监控与同步观测增强 | 已退役 |
| FR-121 | [`0.8.0-primary-standby-pull-credentials.md`](0.8.0-primary-standby-pull-credentials.md)                           | 父子边逐跳拉取凭据                       | 已退役 |
| FR-53  | [`0.8.0-operations-dashboard.md`](0.8.0-operations-dashboard.md)                                                   | 业务运营仪表盘                           | 已交付 |
| FR-120 | [`0.8.0-host-monitoring.md`](0.8.0-host-monitoring.md)                                                             | 仅当前实例主机监控                       | 已交付 |
| FR-122 | [`0.8.0-admin-observability-mock-matrix.md`](0.8.0-admin-observability-mock-matrix.md)                             | 管理控制台 DevMock 验收矩阵              | 已交付 |
| FR-132 | [`0.8.0-node-backup-and-relocation.md`](0.8.0-node-backup-and-relocation.md)                                       | 节点备份包、冻结窗口与三通道导入         | 已交付 |
| FR-117 | [`notification-center.md`](notification-center.md)                                                                 | 消息中心（已于 v0.8.0 整体退役）         | 已退役 |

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
