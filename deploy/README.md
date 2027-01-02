# 部署编排（deploy/）

本目录提供 JianArtifact 的部署编排。完整流程、环境变量清单与升级/回滚判定见 [`../docs/OPERATIONS.md`](../docs/OPERATIONS.md)；决策背景见 [`../docs/adr/0007-deployment-orchestration.md`](../docs/adr/0007-deployment-orchestration.md)。

> 当前为 0.1.0 骨架：编排可演练，服务能力随 M1 迭代落地。

## 内容

| 文件 / 目录          | 用途                                                                             |
| -------------------- | -------------------------------------------------------------------------------- |
| `Dockerfile`         | 多阶段构建：前端 dist → Go embed 静态编译 → distroless 最小运行镜像（非 root）   |
| `docker-compose.yml` | 单机 Compose 部署（命名卷、`env_file`、健康检查、`restart: unless-stopped`）     |
| `.env.example`       | 环境变量模板；复制为 `.env` 填值。**`.env` 不入库**                              |
| `deploy.sh`          | 远程部署 / 回滚脚本（Compose 主路径 + 可选 rootless systemd 二进制路径）         |
| `helm/`              | Helm Chart（Deployment/Service/PVC/ConfigMap/Secret/Ingress，单实例 + Recreate） |
| `k8s/`               | 等价的手写 K8s 清单（无 Helm 环境直接 `kubectl apply`）                          |
| `systemd/`           | rootless systemd 用户单元模板                                                    |

## 主路径（Docker Compose）

```bash
cp deploy/.env.example deploy/.env    # 填入 JIAN_JWT_SECRET 等真实值
bash deploy/deploy.sh deploy          # 构建镜像并启动，探活 /readyz
```

远程部署：设置 `DEPLOY_HOST=user@host` 后执行同一命令。

## 远程 SSH 二进制部署（真机验收）

```bash
# 1. 生成本地密钥（私钥在 deploy/ssh/，已 gitignore）
bash deploy/remote-ssh.sh setup-key
# 2. 把打印的公钥追加到目标机 ~/.ssh/authorized_keys
# 3. 配置 deploy/.env：
#    DEPLOY_HOST=root@你的IP
#    DEPLOY_PORT=22
# 4. 部署
bash deploy/remote-ssh.sh deploy
# 5. 探活
bash deploy/remote-ssh.sh health
```

详见 `deploy/remote-ssh.sh` 头部注释。

## Helm 与 Kubernetes

单个数据目录只允许单副本，部署采用 Recreate 和 ReadWriteOnce。默认镜像为 `ghcr.io/wcpe/jianartifact`，标签取 Chart 的 appVersion。开窗时同步修改 `VERSION`、Chart.yaml 的 version 和 appVersion 以及独立清单镜像，运行 `task gate:deployment` 核对版本和模板。未发布构建须指定实际可用的标签。

```bash
helm lint deploy/helm --strict
helm template jianartifact deploy/helm
helm install jianartifact deploy/helm --namespace jianartifact --create-namespace --wait --timeout 12m
kubectl -n jianartifact rollout status deployment/jianartifact
kubectl -n jianartifact port-forward service/jianartifact 8080:8080
```

通过本机 `http://127.0.0.1:8080/readyz` 核对就绪。在开放入口前完成管理员初始化。默认启用 raw、maven、npm，修改 `enabled-formats` 调整格式。默认监听地址为 `0.0.0.0:8080`。启动和存活检查访问 `/healthz`，就绪检查访问 `/readyz`。启动探针默认容许十分钟迁移。

- `existing-secret` 指向同一命名空间的环境变量 Secret。现有密钥变更后需重启 Pod。S3 连接与凭据清单见[运维手册](../docs/OPERATIONS.md)。保持本地卷，卷内保存 SQLite、恢复材料及暂存数据。
- `persistence.existing-claim` 可引用已有 PVC，卷须允许 UID/GID 65532 写入。关闭持久化只用于可丢弃实例。卸载前备份，Chart 创建的 PVC 可能随卸载删除。
- 内置 HTTPS 通过 `tls.enabled=true` 和 `tls.secret-name` 挂载已有 TLS Secret，服务端口默认 8443。HTTP 仍供集群内探针使用，限制其网络访问。也可通过 Ingress 终止 TLS。
- 独立清单位于 `deploy/k8s/jianartifact.yaml`，在指定测试命名空间使用 `kubectl apply -f` 部署。启用 TLS 时按清单注释同步配置证书、挂载和端口。使用外部 Secret 时移除清单中对应的空 Secret。
- 官方 Linux 镜像默认使用非 root 的 seccomp 子进程扫描归档及镜像层，无需挂载宿主 systemd 总线。运行时需要允许进程进一步收紧自身的系统调用限制。继续使用默认容器安全配置，禁止特权模式。升级后应上传正常和损坏的归档，核对读取结果及摘要。隔离条件不足时仍拒绝发布，见[运维手册](../docs/OPERATIONS.md)。

## CI 镜像与发布物

发布工作流分别在 Windows amd64 和 Linux arm64 runner 下载同一次构建的资产。两项原生冒烟均通过后才创建 GitHub Release。手动复验时把对应平台的二进制与同一次发布的 `SHA256SUMS` 放在同一目录，在仓库根目录执行以下命令，把占位符替换为绝对路径。

```text
go test -count=1 -v -timeout=8m ./apps/server/acceptance -run "^TestSmoke$" -args -binary "<本机发布二进制>" -checksums "<校验清单>"
```

测试先比对文件名和 SHA-256，再执行帮助命令，使用临时数据目录和回环随机端口拉起服务，结束时清理进程及目录。部署后的只读检查另设 `BASE` 后执行 `task server:spotcheck`，保持管理测试账号变量为空。

**生产部署请固定 `ghcr.io/<owner>/jianartifact:X.Y.Z`。** 升级工作流后，`:latest` 跟随 `main` 的最新成功构建，可能包含尚未发布的变更。此前依赖 `:latest` 获取稳定版的环境应在切换前固定版本或镜像摘要。

| 入口                                        | 触发与源码                                       | Git 标签与 GitHub Release                      | GHCR 镜像标签 |
| ------------------------------------------- | ------------------------------------------------ | ---------------------------------------------- | ------------- |
| [Release](../.github/workflows/release.yml) | 手动输入 `X.Y.Z`，构建已有的 `vX.Y.Z` 标签       | `vX.Y.Z` 正式版                                | `X.Y.Z`       |
| [Snapshot](../.github/workflows/dev.yml)    | 手动输入版本，选择分支、标签或提交，可填 PR 编号 | `snapshot-<版本>` 或 `pr-<编号>-<版本>` 预发布 | 同 Git 标签   |
| [Latest](../.github/workflows/latest.yml)   | `main` 推送自动触发                              | `latest` 滚动预发布                            | `latest`      |

每个 Release 提供 5 个平台的二进制和 `SHA256SUMS`。GitHub 的 `/releases/latest` 指向正式版，主线预览请看 `/releases/tag/latest`。操作步骤见[运维手册](../docs/OPERATIONS.md#71-质量门与发布)。

详见 [`docs/OPERATIONS.md` §1.6](../docs/OPERATIONS.md)。

## 安全约束

- 密钥（`JIAN_JWT_SECRET`、上游凭据、管理员自举口令）经环境变量 / Secret 注入，**严禁硬编码、严禁入库**。
- 部署脚本失败以非零退出并给中文错误；重复执行幂等；凭据不进日志。
- 详见 [`../SECURITY.md`](../SECURITY.md)。
