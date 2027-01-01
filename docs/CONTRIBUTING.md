# 演进与维护指南

> 本文规定文档如何随代码演进、ADR 如何迭代、新需求如何落地。**目标：防止文档腐朽、变味、漂移。**

## 1. 黄金法则：文档即代码（docs-as-code）

- 文档与代码在**同一仓库、同一次变更（PR）**里一起改。
- **完成定义（DoD）**：一个变更没有把受影响的文档改到一致，就**不算完成**。
- **单一真源**：同一事实只在一处权威描述，别复制散落到多处各说各话；要复用就引用。

## 2. 文档地图（谁管什么 · 何时更新 · 入库否）

| 文档                      | 管什么                                                                | 何时更新                     | 入库       |
| ------------------------- | --------------------------------------------------------------------- | ---------------------------- | ---------- |
| `docs/README.md`          | 文档入口、真源分层、当前版本口径和阅读路径                            | 文档结构或真源分层变化时     | ✓          |
| `docs/PRD.md`             | 需求（WHAT/WHY）：目标、角色、功能需求、验收                          | 需求增删改时                 | ✓ 活文档   |
| `docs/specs/<feature>.md` | 功能开发期的工作规格（需求/设计/任务/验收），命中 spec-checklist 才写 | 开发该功能时                 | ✓ 留作记录 |
| `docs/ARCHITECTURE.md`    | 系统设计（HOW）：模块、数据模型、机制、部署                           | 结构/机制/依赖变化时         | ✓          |
| `docs/adr/*`              | 重大决策的"为什么"                                                    | 做出/推翻架构决策时（见 §3） | ✓          |
| `docs/API.md`             | 对外接口契约                                                          | 接口变更时                   | ✓          |
| `CHANGELOG.md`            | 变更史                                                                | 每个用户可见变更             | ✓          |
| `README.md`               | 入口与导航                                                            | 总览变化时                   | ✓          |
| `.tmp/实施计划.md`        | 里程碑、勾选、探索笔记                                                | 随便改，做完即弃             | ✗ 易朽     |

**判据：活文档（长期维护、是真源）入库；易朽稿（做完即弃）留 `.tmp/`。**

## 3. ADR 生命周期（不可变 + 取代）

- ADR 一旦"已接受"就**不可变**：**不编辑**旧 ADR 的决策正文。它是**决策史，永久保留、只增不删、编号永不复用**。
- 决策变了 → 写一条**新 ADR 取代旧的**：
  - 新 ADR 在背景里写"取代 ADR-NNNN"。
  - 旧 ADR 只把**状态行**改为"已被 ADR-MMMM 取代"并加链接（**不动正文**）。
- 状态：`提议中 → 已接受 → 已弃用 / 已被取代`。
- **何时写 ADR**：引入新技术、采用或推翻一个架构模式、做有长期影响且有争议的取舍。小决定不用写。

### 3.1 ADR 实操（维护期）

- **编号**：= 现有最大编号 + 1，永不复用、不补洞（现有最大看 `docs/adr/` 目录，别硬记某个数）。
- **写不写**：日常加功能若落在既有决策内，不写；只有上面"何时写"的情形才写。
- **取代长什么样**：当一个新需求推翻了某条既有架构决策（例如某条决策当初为了精简而排除了某项技术，现在因新场景必须引入），按以下步骤处理：
  1. 新建一条新 ADR（取下一个空号），背景写"取代 ADR-NNNN"。
  2. 把被取代的旧 ADR 状态行从"已接受"改为"已被该新 ADR 取代" + 链接，**正文一字不动**。
  3. 同步改受影响的 `.claude/rules/*`（如撤掉对应的不变量红线）、`ARCHITECTURE.md`、相关技能。

  旧决策"当初为什么"完整留存，新决策"为什么改"也有据——这就是 ADR 防漂移的价值。

**规模与导航（别慌通读）**：ADR 有意稀少——成熟项目一辈子也就几十到一两百条，不会上万；写得很快是"把日常决策误当架构决策"的滥用信号（日常变更靠 PRD 状态列 + CHANGELOG，不靠 ADR）。理解系统看 `ARCHITECTURE.md`（永远是现状综合），ADR 只在查"当初为什么"时按需翻；被取代的归档不打扰，**当前架构 = 未被取代的活跃集**，不必也别想通读所有 ADR。

## 4. 变更工作流（新需求 / 新功能如何落地）

```
1. 改 PRD（docs/PRD.md）         增/改需求，标 P1/P2/P3
2. 影响架构？→ 写新 ADR          引入/推翻架构决策时（必要时取代旧 ADR）
3. 改 ARCHITECTURE.md            反映新模块 / 数据模型 / 机制 / 依赖
4. 改 API.md                    接口契约变更
5. 实现 + 测试                  过验证门（后端 `task lint/test/vet/vuln`、前端 `turbo lint/typecheck/test/build` 均全绿）
6. 记 CHANGELOG（未发布段）       用户可见变更，引用具体模块/能力
7. 发版                         bump 版本号、定稿 CHANGELOG 本版本段
```

> 一次只做一件事；破坏性变更必须在 CHANGELOG + 相关文档写清迁移。

## 5. 防漂移检查清单（每次变更自检）

- [ ] 代码改了，PRD / ARCHITECTURE / API 是否还一致？
- [ ] 新增或推翻了架构决策，是否有对应 ADR（且旧 ADR 已标记取代）？
- [ ] 破坏性变更，CHANGELOG 与迁移说明是否写了？
- [ ] 文档里的版本号 / 坐标 / 路径 / 端点是否过时？
- [ ] 同一事实是否只有一个真源？

## 6. 定期复检

- 每个里程碑 / 发版前，过一遍 §2 文档地图，确认无漂移。
- 发现"代码这样、文档那样" → **当 bug 修**，不积压。

## 7. 与 AI 协作

本仓库常与 AI 代理协作。文档同步要求已固化为 `.claude/rules/doc-sync.md`，未来任何会话改代码都会被要求同步文档，避免跨会话漂移。

## 8. 分支模型与发布渠道

采用 GitHub Flow（适合小团队 + 持续发布）：

- **`main`**：始终可发布、受保护；改动经 PR 合入（PR 模板含防漂移自检）。main 每次推送由 CI 发**快照**（`latest` 预发布，见对应版本 ADR 与 `sdd-publish-snapshot` 技能）。
- **`feature/*`、`fix/*`、`refactor/*`**：短生命周期分支，做完发 PR 回 main。
- **稳定发布**：在 main 打 `vX.Y.Z` tag（`sdd-release-version` 技能），CI 据 tag 出正式 Release。
- **`hotfix/*`**：从出问题的发布 tag 切分支紧急修，出补丁版后**回流 main**（`sdd-hotfix` 技能）。
- **回滚**优先 `git revert`，不重写已 push 历史（`sdd-rollback-change` 技能）。

版本号唯一来源是根 `VERSION` 文件，构建把它注入后端二进制与前端制品，恒一致。

### 8.1 提交历史治理（摘要）

提交历史治理以 [`../.claude/rules/git-commit.md`](../.claude/rules/git-commit.md) 为唯一依据；本文只保留频繁提交、逻辑提交与主线整理的协作摘要，不复制具体操作细则。

- 开发分支应频繁提交安全检查点，不得长期堆积未提交变更；`fixup!`、`squash!` 只可作为合并前会被整理掉的临时标记。
- 合并前审查全部提交，清理 WIP、临时标记、拼写问题和跟随修复；过大或多意图提交按逻辑拆分。
- 最终逻辑提交必须单一意图、不混类型、可独立理解、可独立回滚、可构建，并通过影响范围内的测试与质量验证门；边界不按文件、时间、阶段或版本机械划分。
- `main` / `master` 只保留逻辑提交，合并优先采用保留这些提交的 rebase / fast-forward 等方式。一个需求允许由多个逻辑提交组成；小型单意图 PR 可以是一条提交，多意图 PR 必须保留多条提交。
- 禁止把整个版本或大型多意图 PR squash 成一个提交，也禁止整版本大提交。
- 版本由多个逻辑提交组成；发版另建只含版本号、CHANGELOG 和发布元数据的 `chore(release): 发布 X.Y.Z`，并创建 `vX.Y.Z` tag。
- 公开、已推送、已被协作者依赖或已被正式版本标签引用的历史不得 rebase、squash、amend 或 force push；问题用新 `fix`，撤销用 `git revert`，只有未共享本地分支可以整理。
- 严禁 force push `main` / `master`；不得跳过 hooks。提交信息继续遵循 Conventional Commits、英文小写 type/scope、简体中文标题正文且禁止 AI 尾注。

### 8.2 纯文档 PR 与 CI

如果 PR 只改根目录的 `README.md`、`CHANGELOG.md`、`SECURITY.md`、`docs/` 下的 Markdown，或 `docs/images/` 下的文档配图，CI、CodeQL 和依赖漏洞扫描不会因该 PR 启动。不需要在提交说明里加跳过标记。

只要 PR 还改了其他文件（如代码、配置、锁文件、脚本或工作流），这三项检查就会照常运行。定时扫描、手动扫描、主线推送检查和发布流程不受影响。

发纯文档 PR 前仍要核对差异，检查格式和链接。跳过工作流不等于通过检查；如果分支规则要求被跳过的检查，GitHub 会让该检查保持等待。详见 [GitHub 工作流路径过滤说明](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/trigger-a-workflow#using-filters-to-target-specific-paths-for-pull-request-or-push-events)。

## 9. 文档如何长期演进（本次会话之后）

这些文档不是一次性产物，而是随项目活下去。每篇的演进方式不同：

| 文档                   | 演进方式                                                                                                              |
| ---------------------- | --------------------------------------------------------------------------------------------------------------------- |
| `docs/PRD.md`          | **增量 + 状态流转**：加需求即加一行 FR（`计划`→`开发中`→`已交付@vX.Y.Z`），已交付的保留并标版本、不删——它是活的路线图 |
| `docs/ARCHITECTURE.md` | **原地更新**：始终反映当前系统真貌；结构 / 机制变了就改它                                                             |
| `docs/adr/*`           | **只追加 + 取代**：决策变了写新 ADR 取代旧的，旧的不删（§3）                                                          |
| `docs/API.md`          | **原地更新**：始终是当前契约                                                                                          |
| `CHANGELOG.md`         | **累积 + 发版分段**：变更先进未发布段，发版时切成 `## X.Y.Z` 段                                                       |

**文档冷热分层**（哪些常动、哪些少动，心里有数就不会该改的没改、不该动的乱动）：

| 冷热                           | 文档                                                                                                                                                  | 多久动一次                            |
| ------------------------------ | ----------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------- |
| 🔥 高频（几乎每次迭代）        | `CHANGELOG.md`                                                                                                                                        | 每个用户可见变更                      |
| 🔥 高频                        | `docs/PRD.md`                                                                                                                                         | 每个新需求 / 交付（加行 / 改状态）    |
| 🌡 中频（有相应变化才动）       | `docs/ARCHITECTURE.md`、`docs/API.md`                                                                                                                 | 结构 / 机制 / 接口变更时              |
| 🌡 中频                         | `docs/OPERATIONS.md`                                                                                                                                  | 部署 / 运维方式变化时                 |
| 🌡 中频                         | `docs/specs/<feature>.md`                                                                                                                             | 功能开发期；交付后基本不动            |
| ❄ 低频                         | `docs/adr/*`、`README.md`、`SECURITY.md`                                                                                                              | 架构决策时追加 / 总览或安全模型变化时 |
| 🧊 近乎不变（改它=动项目根基） | `.claude/rules/*`（尤其 `architecture-invariants`）、全局 `sdd-*` 技能（改它影响所有 SDD 项目）、`.editorconfig`、`.gitignore`、`VERSION`（仅发版动） | 极少；改不变量 / 红线要慎重并配 ADR   |

把"改不变量 / 红线"当大事——它们近乎不变，真要改先走 ADR，别随手动。

**会话之间如何接续**：这套靠 `.claude/rules/`（红线，项目内）+ 全局 `sdd-*` 技能（流程）**自我维持**——任何新会话进入仓库会自动加载规则，按 `sdd-develop-feature` / `sdd-fix-bug` / `sdd-refactor-code` / `sdd-rollback-change` / `sdd-release-version` 等技能干活，每一步被 `doc-sync` 要求同步文档。所以"本次会话结束"不影响延续：下个会话读 PRD / ARCHITECTURE / ADR 接上下文，照技能与规则继续推进，文档随之演进、不漂移。

## 10. 维护迭代周期（稳态操作手册）

第一期交付后进入稳态迭代。**每个工作项的标准循环**：

1. **识别工作项**，选对应技能（路由见下表）。
2. **开分支**：`feature/*` / `fix/*` / `refactor/*` / `hotfix/*`（§8）。
3. **按技能走**：读相关 PRD / ARCHITECTURE / ADR → 测试先行 → 实现（守不变量、简单优先）→ 过验证门 → `doc-sync` 同步文档。
4. **发 PR**：填防漂移自检模板 → 评审 → 合入 `main`。
5. **main 自动出快照**（CI / `sdd-publish-snapshot`），可随时让人试用。
6. **攒够一批 → 发版**（`sdd-release-version`：CHANGELOG 分段、定 SemVer、bump `VERSION`、打 `vX.Y.Z` → CI 出正式 Release）。
7. **生产事故** → `sdd-hotfix` 旁路：从发布 tag 切分支最小修 → 出补丁版 → 回流 `main`。

→ 回到 1。

**工作项 → 技能 路由**：

| 来了什么                                                            | 用哪个技能                       |
| ------------------------------------------------------------------- | -------------------------------- |
| 新需求 / 新能力                                                     | `sdd-develop-feature`            |
| bug / 报错 / 行为不对                                               | `sdd-fix-bug`                    |
| 代码太乱 / 拆分 / 消除重复                                          | `sdd-refactor-code`              |
| 撤掉某功能 / 回退                                                   | `sdd-rollback-change`            |
| 升级第三方依赖                                                      | `sdd-bump-dependencies`          |
| 纯文档工作（写 ADR / 改架构说明 / 修文档漂移 / 整理文档）           | `sdd-update-docs`                |
| 出快照 / 给人试用                                                   | `sdd-publish-snapshot`           |
| 正式发版                                                            | `sdd-release-version`            |
| 生产紧急修                                                          | `sdd-hotfix`                     |
| 外部 / 计划外提交进来（队友直推、CI、合并、逆向后新提交）需对齐文档 | `sdd-reconcile-external-commits` |
| sdd-skills 更新了治理模板，要同步进本项目                           | `sdd-sync-governance`            |

**一句话**：稳态下你几乎不用从头想流程——认准工作项类型、调对应技能，它会带着你读文档、测试先行、同步文档、按分支与版本规矩走完。规则与技能就是把这套循环固化下来、跨会话不走样。

### 10.1 一次变更各动哪些（速查）

加很多 feat / fix，你"维护"的其实就那几样——**期数几乎不动**。

| 来了什么               | 要动                                                                                                                                                                                                                     | 不用动                             |
| ---------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | ---------------------------------- |
| **feat 新功能**        | PRD §4 加一行 FR（贴**已有**期 + 状态 `计划`）· 命中 spec-checklist 任一条则写 `docs/specs/<f>.md`（见 [`specs/README.md`](specs/README.md)）· 结构变更动 `ARCHITECTURE` · 接口变更动 `API` · `CHANGELOG` +1 行 · 加测试 | 期数 · `VERSION`（发版才动）       |
| **fix 修 bug**         | `CHANGELOG` +1 行 · 复现 + 回归测试                                                                                                                                                                                      | PRD · 期数 · `VERSION` · ADR · API |
| **refactor 重构**      | 结构变才动 `ARCHITECTURE` · 测试前后同样全绿                                                                                                                                                                             | PRD · 期数 · API · 行为            |
| **rollback 回滚**      | FR 状态回退 · 取代相关 ADR · `CHANGELOG` +1（移除）                                                                                                                                                                      | 期数                               |
| **依赖升级**           | 锁文件 · 有感知影响才记 `CHANGELOG` · 全测试绿                                                                                                                                                                           | PRD · 期数 · ADR                   |
| **架构决策**           | **ADR +1 条（或取代旧的，编号 = 现有最大 +1）** · 更新 `ARCHITECTURE`                                                                                                                                                    | 期数（除非顺带开新阶段）           |
| **发版 release**       | **`VERSION` 改（按提交定 SemVer）** · `CHANGELOG` 未发布段 → `## X.Y.Z` · 交付的 FR 翻 `已交付@vX.Y.Z` · 打 tag                                                                                                          | 期数                               |
| **发快照**             | 构建发预发布 / 快照（产物标 `-SNAPSHOT+<sha>`）                                                                                                                                                                          | `VERSION` · `CHANGELOG` · 期数     |
| **开新大阶段（罕见）** | PRD §7 加一行主题 + 启用新期号                                                                                                                                                                                           | —— 这是**唯一**动期数的时候        |

**谁常动 / 谁不动**：

- 🔥 高频：`CHANGELOG`（几乎每次）、PRD FR 表（每个 feat 加行 / 发版翻状态）、`VERSION`（每次发版）。
- ❄ 低频：ADR（只在架构决策时 +1 或取代）。
- 🧊 几乎不动：**期数**（只在开新大阶段，罕见）、`.claude/rules`（项目内）/ 全局 `sdd-*` 技能（动它 = 动根基，要配 ADR）。

> 所以"很多 feat + fix 怎么维护期数"——**根本不维护期数**：fix 只进 `CHANGELOG`；feat 进 FR 表（贴个已有期标签）；期数还是那几个，纹丝不动。

## 11. 性能基准（bench）

> FR-181 的 runbook。基准只回答"这条核心路径现在多快、分配多少"，**与质量门分离**：不作门禁、不冻结数值、不做跨机承诺。

### 11.1 怎么跑

```bash
cd apps/server
task bench                                     # 全部基准（go test -run '^$' -bench . -benchmem ./internal/...）
task bench -- -bench 'StoreOpen' -count=10     # 按名过滤 + 多轮采样（`--` 之后的参数原样透传）
cd ../.. && make bench                         # 根目录等价入口（委托 task bench）
```

- `-run '^$'` 只跑基准、不跑用例；`-benchmem` 固定开启，报告 `ns/op` 与 `allocs/op`，流式基准另有 `MB/s`（由 `b.SetBytes` 给出）。
- 基准**不加 `-race`**：竞态插桩会把耗时与分配放大数倍、结果失去可比性；并发正确性由 `task test`（带 `-race`）覆盖。
- 单轮全套约 1 分钟（`-benchtime=1s` 默认，轮次自适应）；要对比两个版本时用 `-count=10` 采样（见 §11.4 对样本数的要求），耗时按倍数增长。

### 11.2 覆盖范围

| 基准                                                                                       | 包                    | 覆盖的核心路径                                                 |
| ------------------------------------------------------------------------------------------ | --------------------- | -------------------------------------------------------------- |
| `BenchmarkResolveProxyCacheHit`                                                            | `internal/domain`     | 代理缓存命中（查库 + 打开本地 blob + 读完内容）                |
| `BenchmarkResolveProxyColdFetch`                                                           | `internal/domain`     | 冷回源全链路（上游取字节 → 流式落 blob → 写元数据 → 本地读回） |
| `BenchmarkResolveProxySingleFlight/并发8`、`/并发16`                                       | `internal/domain`     | 同键并发首拉的 single-flight 合并（每轮应只回源 1 次）         |
| `BenchmarkCanAccessRead/private_acl_granted`、`/public_anonymous`                          | `internal/domain`     | 仓库读判定（ACL 命中 / public 直通）                           |
| `BenchmarkRepoRepoCreate`、`BenchmarkRepoRepoGetByName`                                    | `internal/repository` | `repository` 表写入与按名读取                                  |
| `BenchmarkAssetRepoUpsert`、`BenchmarkAssetRepoGetByPath`                                  | `internal/repository` | `asset` 表写入与按路径读取                                     |
| `BenchmarkStorePut/1MiB`、`/64MiB`                                                         | `internal/blobstore`  | blob 流式写入（临时文件 + 三路哈希 + 内容寻址）                |
| `BenchmarkStoreOpen/1MiB`、`/64MiB`                                                        | `internal/blobstore`  | blob 流式读取（含完整消费内容）                                |
| `BenchmarkRegistryProtocolRequest`、`ObserveProtocolDuration`、`ExpositionWritePrometheus` | `internal/metrics`    | 指标累加与 `/metrics` 渲染                                     |

### 11.3 测量纪律（改基准时必守）

- 建库、建仓、注入 ACL、播种、冷回源预热一律放在 `b.ResetTimer()` **之前**；需要在轮次之间重复的准备用 `b.StopTimer()` / `b.StartTimer()` 夹住。
- 读路径必须**完整消费**内容（`io.Copy(io.Discard, ...)` 后 `Close`）再结束计时，否则漏掉真实的流式开销。
- 写入类基准每轮用新主键 / 新路径（否则退化成"更新同一行"）；但内容保持固定，避免每轮留下大体积副本。
- 并发类基准用**事件驱动的闸门**而不是固定休眠来制造并发窗口：休眠落在计时区间内会直接污染测量。
- 基准里不做恒真断言；把收敛性检查放在计时区间之外，作为基准有效性的守卫：single-flight 在所有请求确认本地未命中后才放行上游，每轮恰好回源 1 次；热命中仅预热时回源、冷回源每轮真回源 1 次（防某次改动后无声退化成缓存命中）、渲染基准输出非空。守卫不成立即 `b.Fatalf`，不允许基准在无声中换掉口径。

### 11.4 对比口径（benchstat）

对比工具经 `go run` 按**钉死版本**调用，不进 `go.mod`：

```bash
cd apps/server
mkdir -p ../../.tmp
go test -run '^$' -bench . -benchmem -count=10 ./internal/... > ../../.tmp/bench-before.txt
# 切到另一版本（或改完代码）后重跑同样一条，输出到 ../../.tmp/bench-after.txt
go run golang.org/x/perf/cmd/benchstat@v0.0.0-20261009192801-be2c69fb417e ../../.tmp/bench-before.txt ../../.tmp/bench-after.txt
```

- 包路径与入口（`task bench`）保持一致用 `./internal/...`，覆盖全部基准，避免编译依赖前端 `dist` 的 `web` 包与主命令。
- 报告数字时**一并记录**：Go 版本、`GOMAXPROCS`（结果行尾的 `-32` 即它，**不是** `GOARCH`/位数）、CPU 型号、数据目录落在什么介质、是否首次运行（首轮明显偏慢属正常）。
- benchstat 只回答"两次运行是否有差异"，样本太少（`-count` 过低）时抖动会吞掉真实差异；差异不显著时请照实写"无显著差异"。
- **样本数下限**：benchstat 的置信区间需要**每个基准至少 6 个样本**；`-count=5` 时它会把区间打成 `± ∞` 并附一句 `need >= 6 samples for confidence interval at level 0.95`，p 值虽然照给但在 n=5 时只能落到最粗的档位（实测最小 p=0.008），不足以判断真实差异。故对比口径固定 `-count=10`。

### 11.5 已知限制（不要据此下结论）

- **不进质量门禁**：共享开发机 / CI runner 抖动大，基准只用于人工复跑与回归对照，不进 `make check`，也不阻塞合并。
- **介质影响**：blob 与 SQLite 基准都写 `b.TempDir()`（基准侧没有 `t.TempDir()`），数字强依赖该目录所在磁盘（机械盘 / SATA SSD / NVMe 差异巨大），换机即失效。
- **不承诺跨机数字**：跨机对比无意义；数值只有在同机、同 Go 版本、同介质下自比才有效。
- **跨包并行**：`go test` 默认并行运行多个包的测试二进制，跨包会互相争抢 CPU 与磁盘；要精确复跑单个包时只指定该包（或加 `-p 1`）。
- **会随代码演进腐化**：基准无自动守卫，被测量的接口变了要同步更新基准；冷回源 / 并发首拉类基准每轮新增元数据行，固定内容的 blob 按摘要去重。

## 安全回归

- `make security-test` 使用 Go Task 调用 `go test`，通过 Go testing、httptest、独立 SQLite 和临时文件验证故障与回滚。进入 `apps/server` 运行 `task test:security -- -race` 加入竞态检查。非 root Linux 的 systemd 用户实例上设置 `JIAN_TEST_SYSTEMD=1` 才会运行部署隔离探针，未启用时该用例跳过。
- 前端组件与接口模拟继续使用 Vitest 和 MSW。Windows 限制为 4 个 worker，测试超时时间保持不变。安全通知用例只注入模拟投递函数，禁止从部署环境读取 SMTP 或 QQ 凭据。
- `make check` 委托根目录的 `task check`。Windows 上规范检查和 k6 使用 Git for Windows 自带的 Bash，无需 WSL。k6 独立运行，示例为 `make load-test LOAD_ARGS="--scenario proxy-singleflight"`。

## 质量门与实例验收

根目录使用 Go Task 3.52.0、Node.js 22、项目锁定的 pnpm 及后端 go.mod 指定的 Go 工具链。完整质量门还需要 Git、Bash、支持竞态测试的 C 编译器、golangci-lint v1.64.8 和 govulncheck v1.8.0。Windows 可直接用 Task，Makefile 仅转发兼容命令。

| 任务                        | 范围                                                                                   |
| --------------------------- | -------------------------------------------------------------------------------------- |
| `task check`                | 依次执行下列质量门，任一步失败即停止                                                   |
| `task gate:standards`       | 需求编号规范                                                                           |
| `task gate:frontend`        | 锁文件安装、格式、Turbo 静态与类型检查、Vitest / MSW / 契约、串行构建隔离、慢用例观测  |
| `task gate:deployment`      | Helm 3 严格 lint、模板渲染与独立 Kubernetes 清单版本检查（CI 必跑）                    |
| `task gate:build-dist`      | Turbo 构建并用 Go 发布工具同步内嵌产物                                                 |
| `task gate:go-static`       | 校验内嵌资源、gofmt、vet、lint、静态构建、govulncheck、真实二进制冒烟                  |
| `task gate:go-test SHARD=1` | 竞态检测和覆盖率。1–3 分别为 api、repository 和 domain 包，4 从 go list 自动收纳其余包 |

分片可先运行 `task gate:build-dist`，也支持仅有 `apps/web/dist` 的本地构建，或把 CI 的 `web-dist` 下载到 `apps/server/web/dist`。根目录的 `task check` 也接受环境变量 `JIAN_GATE_SCOPE`，取值为 `all`、`frontend`、`build-dist`、`go-static`、`go-test-1` 至 `go-test-4`。本地和 CI 的覆盖率文件均为 `.tmp/go-coverage-<分片>.out`。

`task smoke` 先构建，随后在临时数据目录和随机回环端口启动真实二进制。已有构建可用 `task server:smoke`。用例执行自举、改密、ACL、令牌、Raw、Maven、npm、匿名和管理员抽查，以及登出失效。协议测试使用合成字节。追加 `-- -include-proxy` 可验证 npm 公网代理和组合仓库。需要复用已启动实例时运行 `task smoke:existing`，`SMOKE_BASE` 默认指向 `http://127.0.0.1:8099`。该任务会写账号和制品，只能用于专用空实例。
