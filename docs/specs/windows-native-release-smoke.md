# 功能规格：Windows 发布资产原生验收

> 状态：开发完成，验收通过，待发版（2027-01-01 用户确认）　·　关联 PRD：FR-48　·　分支：feat/m3-storage-operations

## 1. 背景与目标

M3（P2）。对已有 Windows amd64 发布资产补充真实 Windows 主机运行证据。

## 2. 需求

核验发布校验和，在 Windows 以临时数据目录运行发布的 exe，验证真实 HTTP 服务和关闭清理。保留可重复的发布验证。

## 3. 设计

复用 release-assets 与 Go acceptance 冒烟测试，在 Windows runner 使用实际打包资产，记录版本、摘要和测试结果。

## 4. 任务拆分

- [x] 校验原生二进制与测试入口
- [x] 接入发布工作流
- [x] 记录验收证据与复验说明

## 5. 验收标准

- 校验失败阻断执行。Windows 上实际启动、探针、内嵌前端、协议读写及退出清理成功。
- Windows 原生执行配合 dev 站只读联通验证，分别记录平台和版本。
- 实机结果由用户确认后更新验收状态。

### 开发验证记录

2027-01-01，使用 GitHub `latest` 的 `jianartifact-0.13.0-latest.e3f7c7b-windows-amd64.exe`，37,747,712 字节。下载后与 GitHub 资产摘要及同次发布的 SHA256SUMS 核对，SHA-256 为 `7189a5e3dd31a4f5b8494bd59844aebd886c73da12c1c5fc40ba6e33d92b10db`。

Windows amd64 原生执行 `TestReleaseAssetVerification` 与 `TestSmoke`，校验异常拒绝执行，正确资产通过 help、空库启动、就绪、SPA、认证、Raw、Maven、npm 和临时进程回收。另从 Windows 对 dev 站执行 `task server:spotcheck`，SPA、就绪、匿名探针和公开仓库均返回 200。该站运行 Linux，未向站点上传 Windows 二进制。

## 6. 风险 / 待定

dev 主机为 Linux，原生验收需额外使用本机 Windows。无须注册常驻系统服务或发布新版本。
