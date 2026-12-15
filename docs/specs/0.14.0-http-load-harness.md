# 功能规格：真实服务 HTTP 压测 harness 与基线报告

> 状态：开发完成，待用户验收　·　关联 PRD：FR-150　·　分支：feat/http-load-harness　·　依赖：FR-39 补强（延迟与在途并发指标）

## 1. 背景与目标

仓库没有任何压测设施：NFR-03（并发稳定、single-flight 回源至多一次）与 NFR-04（P95 延迟、缓存命中率基线）没有可复现的测量手段。目标：用 **k6** 驱动、覆盖 Raw 主干（hosted / proxy / group 共用 `AssetService`）的 HTTP 压测 harness，一条命令复跑并产出完整基线报告。

**重要设计修正（相对 PRD 登记稿）**：生产回源客户端（`upstream.NewClient`）按 SSRF 策略**拒绝回环 / 私网地址**，因此「真实二进制 + 本地桩上游」的 proxy 场景在发布二进制上不可能成立，且**不为此放宽生产安全策略**。故 harness 改为：**dev-only 命令**在进程内装配完整协议栈（注入测试专用的 permissive 上游客户端 `upstream.NewTestClient` 与进程内桩上游），k6 对其发起真实 HTTP 负载。hosted-only 场景可选额外对发布二进制复跑（可选，非验收必需）。PRD FR-150 行文案将随之修正。

## 2. 需求（要什么）

- 场景（首批，Raw 主干代表；不冒充全八格式覆盖）：
  1. hosted 小文件：并发混合读写；
  2. hosted 大文件：流式上传 / 下载（验证内存与文件大小解耦）；
  3. proxy：冷回源（首次）与热命中（二次）对比；
  4. 同键并发首拉：single-flight 合并（可证回源至多一次）；
  5. group：聚合读（成员含 hosted + proxy；`cache_result=unknown` 是既有口径，非缺陷）；
  6. 压测期间抓取 `/metrics` 快照（在途并发峰值、延迟分布）——引用 FR-39 补强。
- 装置：dev-only harness 命令（进程内完整协议栈 + 进程内桩上游 + 进程内播种）+ k6 脚本 + 一键复跑包装脚本。
- 报告字段：场景、并发度、`GOMAXPROCS`、Go 版本、制品大小、冷 / 热、warm-up 是否剔除、p50/p95/p99、吞吐（ops/s 与 MB/s）、错误率、峰值内存、回源次数（验证单飞合并）、压测期间服务端指标快照。
- 范围内：上述场景、harness、k6 脚本、报告与 runbook。
- 不做（范围外）：全八格式覆盖、质量门禁接入、监控平台 / 看板 / 告警、业务性能优化、把数值写进 PRD / ROADMAP（冻结留给 FR-65）。

## 3. 设计（怎么做）

- **组件**：
  - `apps/server/cmd/loadharness/`（dev-only，不进发布产物）：装配协议栈（复用既有导出构造器与 `internal/httpserver` 的路由挂载），注入 `upstream.NewTestClient`（**测试专用旁路**，代码注释与文档均标注「仅本地压测，不得用于生产部署」），并起进程内桩上游（确定性字节，支持 GET / HEAD 与固定大小）；启动后打印监听地址并常驻。
  - `scripts/load/scenarios/*.js`：k6 场景（每场景一个文件，`lib.js` 共享助手：地址 / 令牌 / 路径约定 / 阈值）。
  - `scripts/load/run.ps1` + `scripts/load/run.sh`：一键复跑（启动 harness → 等端口就绪 → 跑 k6 → 抓 `/metrics` 前后快照 → 写报告 → 收尾清理，退出码可信）。
  - 报告输出到 `dist/load-reports/`（构建产物目录，不入库）。
- **播种**：harness 进程内直接播种（仓库、ACL、令牌、预制制品），不经管理 API——压测不度量建仓流程，直接播种更确定。
- **测量区间**：k6 侧消费完整响应体（大文件场景记录字节数）；预热轮次显式剔除并在报告中说明。
- **与质量门分离**：harness 与 k6 不进入 `scripts/check.*`；k6 版本在 runbook 记录（钉一个主版本）。

## 4. 任务拆分

- [x] 本规格（审核通过后进入实现）
- [x] harness 命令：进程内装配 + 桩上游 + 播种 + 指标快照（`apps/server/cmd/loadharness`，dev-only）
- [x] k6 脚本：五个加载场景（hosted 混合读写 / 大文件流式 / proxy 冷热 / 同键单飞 / group 聚合）+ 共享助手；压测期间 `/metrics` 快照由包装脚本采样
- [x] 一键复跑包装（PowerShell + shell）与报告写出（`dist/load-reports/`，不入库）
- [x] 基线复跑：五个场景实跑并产出报告作为本轮基线证据
- [x] 文档同步：`docs/OPERATIONS.md`（安装 k6、跑法、报告口径）、`CHANGELOG.md` 未发布段、`docs/specs/README.md`、`docs/PRD.md` FR-150 文案修正与状态
- [x] 质量门：`scripts/check.ps1` 全绿（确认不影响既有测试）
- [ ] PR 评审 → squash 合入 main（待用户批准）

## 5. 验收标准

- 每个场景**一条命令**可复跑：环境自清理（临时数据目录 / 端口）、退出码可信；
- 报告字段齐全（见 §2 字段清单），准备 / 预热段不计入测量；
- 单飞场景可证「同键 N 并发仅 1 次回源」（回源计数）；
- 大文件场景可证内存与文件大小解耦（峰值内存记录）；
- 压测期间 `/metrics` 快照可读到在途并发峰值与延迟分布（依赖 FR-39 补强）；
- 报告作为本轮基线证据随 PR 提供；**数值不写入 PRD / ROADMAP**；
- 质量门 `scripts/check.ps1` 全绿。

## 6. 风险 / 待定

- harness 装配与生产接线存在漂移风险（无法复用 `cmd/jianartifact` 的非导出装配）：规格要求 harness 复用既有导出构造器，并在注释中标注「与生产接线保持一致」；hosted-only 场景可选对发布二进制复跑以补充证据。
- k6 为外部工具：runbook 钉版本；未安装时包装脚本给出明确中文提示。
- 共享机器抖动：报告记录环境维度，不承诺跨机数字。
