# 功能规格：核心路径 Go Benchmark 套件与运行入口

> 状态：开发完成，待用户验收　·　关联 PRD：FR-181　·　分支：feat/core-path-benchmarks

## 1. 背景与目标

仓库当前只有功能测试（`go test -race`），**没有任何 `func Benchmark*`**：NFR-02（大文件流式、内存与文件大小解耦）、NFR-03（并发拉取 single-flight 合并）与 NFR-04（延迟基线）都缺可复现的耗时与分配数据，性能结论只能靠人工观察。

目标：建立**最小代表集**的核心路径基准套件与统一运行入口，产出可重复、可对比的 `go test -bench` 结果，为后续性能回归（FR-65 稳定化期冻结数值）提供测量手段。**本轮不冻结任何性能数值、不做业务性能优化。**

## 2. 需求（要什么）

- 基准集（按「真正可执行边界」取最小代表集）：
  1. 制品解析：缓存命中、冷回源、同键并发首拉（single-flight 合并，8 / 16 并发）；
  2. SQLite 元数据：写入与按路径读取（代表表：`repository` / `asset`）；
  3. blob 流式：`Put` / `Open`（中等与较大体积，验证不整体入内存）；
  4. 鉴权 / ACL：仓库读判定；
  5. （可选）`internal/metrics` 渲染与累加开销。
- 运行入口：`task bench`（apps/server）+ `make bench`（根，委托 task）；支持 `-bench` 名称过滤与 `-count`。
- 对比口径：`benchstat`，经 `go run golang.org/x/perf/cmd/benchstat@<固定版本>` 调用，**不进 go.mod**（先例：`oapi-codegen` 的 `go run @版本`）。
- 范围内：基准代码、运行入口、结果对比口径与 runbook。
- 不做（范围外）：性能数值冻结、业务性能优化、跨机器对比承诺、把基准纳入质量门禁、新增 CI 作业。

## 3. 设计（怎么做）

- 基准文件放在被测包内（`*_test.go` 的 `func Benchmark*`），复用既有测试夹具：
  - `internal/domain`：`benchAssetService`（临时 SQLite + `b.TempDir()` blob + 回源客户端）；
  - 可控上游：`httptest.NewServer`（本地回环，经**测试专用**的 `upstream.NewTestClient` 旁路，不改生产安全策略）；
  - `internal/repository` / `internal/blobstore` / 鉴权路径：各自包的既有测试夹具。
- **测量区间纪律**：建库、建仓、播种、冷回源预热等准备段一律在 `b.ResetTimer()` 之前；存储类基准消费完整响应体（`io.Copy(io.Discard, ...)`）后再停表。
- **口径固定**：`-benchmem`；基准不以 `-race` 运行（与质量门分离）；runbook 记录需固定 / 记录的维度（Go 版本、`GOMAXPROCS`、数据目录介质、warm-up 规则）。
- 入口实现：`apps/server/Taskfile.yml` 增 `bench` 任务（仅跑 `./internal/...`，无须先构建前端）；根 `Makefile` 增 `bench` 目标（委托 `task bench`）。

## 4. 任务拆分

- [x] 本规格（审核通过后进入实现）
- [x] 基准代码：domain 解析 / repository / blobstore / 鉴权（先跑通最小集）
- [x] 入口：`task bench` + `make bench`；benchstat 调用口径写进 runbook
- [x] 文档同步：runbook（`docs/CONTRIBUTING.md` 或 `docs/OPERATIONS.md`）、`CHANGELOG.md` 未发布段、`docs/specs/README.md`、`docs/PRD.md` FR-181 登记
- [x] 质量门：`scripts/check.ps1` 全绿（基准不入门禁，仅确认不影响既有测试）
- [ ] PR 评审 → squash 合入 main（待用户批准）

## 5. 验收标准

- 基准可运行：`task bench` 输出各基准的 ns/op 与 allocs/op（`-benchmem`）；`-bench` 名称过滤可单独跑；
- 测量区间正确：准备段不计入计时（结构上 `b.ResetTimer()` 之后才进入被测调用）；
- 可对比：同机 `-count=10` 两次运行的结果可经 benchstat 对比（过程证据，不作门禁）；
- runbook 写清固定口径与已知限制（介质、抖动、不承诺跨机数字）；
- 质量门 `scripts/check.ps1` 全绿。

## 6. 风险 / 待定

- 共享开发机 / CI runner 抖动大：故**不进质量门禁**，仅手动复跑；
- blob 基准受磁盘介质影响：runbook 要求记录介质（临时目录 vs 独立盘）；
- 基准会随代码演进腐化：runbook 要求随被测接口变化同步更新（无自动守卫）。
