// Package main 是 JianArtifact 后端的入口。
//
// 0.1.0 工程基座：加载监听地址、装配 HTTP 服务（契约路由 + 健康 / 就绪端点 +
// 内嵌前端），以优雅关停运行。协议端点、管理 API、SQLite 元数据与 blob 存储、
// Nexus 迁移随 M1 后续版本（0.2.0+）迭代落地。
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/smtp"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/api"
	"github.com/wcpe/jianartifact/apps/server/internal/auditctx"
	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/config"
	"github.com/wcpe/jianartifact/apps/server/internal/contentscan"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/formats"
	"github.com/wcpe/jianartifact/apps/server/internal/guard"
	"github.com/wcpe/jianartifact/apps/server/internal/httpserver"
	"github.com/wcpe/jianartifact/apps/server/internal/mirror"
	"github.com/wcpe/jianartifact/apps/server/internal/protocol"
	"github.com/wcpe/jianartifact/apps/server/internal/recovery"
	"github.com/wcpe/jianartifact/apps/server/internal/scheduler"
	"github.com/wcpe/jianartifact/apps/server/web"
)

// version 由构建时注入（-ldflags "-X main.version=..."）；默认与 VERSION 文件一致。
var version = "0.13.0"

func main() {
	// 子命令分发器：run/serve（启动 HTTP 服务）/ status（在线探测或离线静态信息）/
	// admin reset（离线重置管理员）/ healthcheck（容器自探活）/ help（打印用法）。
	// 无子命令或未知命令均打印用法，避免误触发启动服务。
	args := os.Args[1:]
	if len(args) == 0 {
		usage(os.Stdout)
		return
	}
	switch args[0] {
	case "image":
		if err := imageCmd(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "镜像扫描失败：", err)
			os.Exit(1)
		}
	case "scan-worker", "layer-worker", "container-scan-worker", "container-layer-worker":
		if len(args) != 2 {
			os.Exit(2)
		}
		size, e := strconv.ParseInt(args[1], 10, 64)
		mode := args[0]
		if strings.HasPrefix(mode, "container-") {
			if contentscan.RestrictContainerWorker() != nil {
				os.Exit(1)
			}
			mode = strings.TrimPrefix(mode, "container-")
		}
		worker := contentscan.Worker
		if mode == "layer-worker" {
			worker = contentscan.LayerWorker
		}
		if e != nil || worker(os.Stdin, os.Stdout, size) != nil {
			os.Exit(1)
		}
	case "pin":
		if err := pinCmd(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "摘要操作失败：", err)
			os.Exit(1)
		}
	case "vuln":
		if err := advisoryCmd(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "漏洞镜像操作失败：", err)
			os.Exit(1)
		}
	case "evidence-name":
		if len(args) != 4 {
			fmt.Fprintln(os.Stderr, "用法：evidence-name <仓库> <规范路径> <摘要>")
			os.Exit(2)
		}
		fmt.Println(guard.EvidenceName(args[1], args[2], args[3]))
	case "policy":
		if len(args) != 3 || args[1] != "check" || args[2] == "" {
			fmt.Fprintln(os.Stderr, "用法：policy check <策略文件>")
			os.Exit(2)
		}
		if _, err := guard.Load(args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("策略校验通过")
	case "run", "serve":
		if err := run(); err != nil {
			fmt.Fprintln(os.Stderr, "启动失败：", err)
			os.Exit(1)
		}
	case "status":
		if err := statusCmd(); err != nil {
			fmt.Fprintln(os.Stderr, "status 子命令失败：", err)
			os.Exit(1)
		}
	case "admin":
		if err := adminCmd(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "admin 子命令失败：", err)
			os.Exit(1)
		}
	case "backup":
		if err := backupCmd(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "backup 子命令失败：", err)
			os.Exit(1)
		}
	case "healthcheck":
		if err := healthcheck(); err != nil {
			fmt.Fprintln(os.Stderr, "探活失败：", err)
			os.Exit(1)
		}
	case "storage", "integrity":
		if err := offlineStorage(args); err != nil {
			fmt.Fprintln(os.Stderr, "存储操作失败：", err)
			os.Exit(1)
		}
	case "mirror":
		if err := mirror.Run(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "镜像操作失败：", err)
			os.Exit(1)
		}
	case "query":
		// 远程查询：不碰本地数据目录，失败时按「用法错误 2 / 其它 1」区分退出码。
		if err := queryCmd(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "query 子命令失败：", err)
			os.Exit(queryExitCode(err))
		}
	case "help", "-h", "--help":
		usage(os.Stdout)
	default:
		fmt.Fprintf(os.Stderr, "未知命令：%s\n\n", args[0])
		usage(os.Stderr)
		os.Exit(2)
	}
}

// usage 打印子命令清单与用法说明。
func usage(w io.Writer) {
	_, _ = fmt.Fprintf(w, `JianArtifact %s — 制品仓库服务

用法：
  jianartifact <命令> [参数]

命令：
  run                启动 HTTP 服务（监听 JIAN_HTTP_ADDR，默认 :8080）
  status             打印运行时状态（服务在跑）或离线静态信息
  admin reset        重置 / 创建管理员账号与口令（离线直连 SQLite）
                     [--username <名>] [--password <口令>]
  admin recovery     停机转移凭证（init / challenge / seal / rebuild，seal 将永久封存当前源）
  admin backfill-checksums
                     回填历史资产缺失的 sha1/md5（从 blob 流式计算并写库）
                     [--batch <N>] [--all]
  admin backfill-times
                     从源 Nexus 拉取资产时间（blobCreated/lastModified）回填
                     created_at/updated_at，与源完全对齐
                     --url <源基址> [--repos <a,b>] [--cred <user:pass>] [--batch <N>]
  admin emit-asset-times
                     为全部资产重新登记带创建/更新时间的资产变更记录
  backup create      生成节点备份包（SQLite 一致性快照 + 内容寻址 blob）
                     [--mode hot|frozen] [--label <备注>] [--base <基线包标识>]
                     frozen 假定本地写入已停止；运行中请改用 Web 的冻结窗口
                     --base 以该基线包生成增量差包（只含新增 blob 与新 db）
  backup list        列出本机备份包 [--json]
  backup verify <包标识|归档路径>
                     校验备份包完整性 [--deep]（deep 逐 blob 比对内容摘要）
  backup drill <包标识>
                     恢复演练：隔离目录内真解包 + SQLite 一致性校验，
                     产出报告并落库 [--level shallow|deep]（默认 deep）
                     只读路径，不产生 restore.pending；未通过时以非零退出
  backup link <包标识>
                     签发带时效的下载链接，供新机器直接拉取
                     [--ttl 30m] [--base https://对外地址]
  backup delete <包标识>
                     删除备份包（被增量包引用的基线不可删）
  backup import <归档路径>
                     导入节点备份包（校验 → 暂存 → 重启替换，循环闭合搬迁）
                     [--overwrite] [--deep] [--yes]
                     目标非空需 --overwrite；--deep 逐 blob 比对内容摘要；
                     交互终端下目标非空会二次确认，--yes 跳过；无 TTY 时
                     --overwrite 即视为已确认。导入后需重启服务方可生效。
  healthcheck        对本地 /readyz 探活，供容器健康检查
  image scan <清单> <层目录>  在受限进程逐层扫描
  pin list|approve|enroll  停机核准或登记可信摘要
  vuln import|status|query  导入或查询离线漏洞库
  evidence-name <仓库> <规范路径> <摘要>  计算验签证据文件名
  policy check <策略文件>  离线校验节点安全策略
  storage migrate --from local|s3 --to s3|local [--apply]  停机迁移（默认预演）
  integrity verify [--backend local|s3]  离线全量校验
  mirror fetch|verify|sync  预取、离线验证及同步锁文件制品包（JIAN_TOKEN）
  query repos|ls|find|get|usage|api
                     远程查询远端实例（内容类型校验：收到前端页面立即非零退出）
                     详见 jianartifact query help
  help               显示本帮助

环境变量：
  JIAN_HTTP_ADDR     HTTP 监听地址:端口（默认 :8080）
  JIAN_DATA_DIR      数据根目录（默认 ./data；存放 SQLite 与 blob）
  JIAN_JWT_SECRET    JWT(HS256) 签名密钥（缺省时生成并持久化到数据目录）
  JIAN_PUBLIC_URL    对外基础 URL（下载链接与 usage 片段使用）
  JIAN_ENABLED_FORMATS
                     启用的协议格式，逗号分隔（缺省 raw,maven,npm）
  JIAN_UPSTREAM_TIMEOUT
                     proxy 回源整体超时（秒，默认 30）
  JIAN_BLOB_GC_INTERVAL
                     遗留 blob 清理间隔（秒，默认 86400；0 禁用）
  JIAN_BACKUP_AUTO_INTERVAL
                     自动备份作业间隔（秒，默认 0 即关闭；需显式开启）
  JIAN_BACKUP_KEEP_LAST
                     保留最近 N 份自动备份（默认 7；0 = 不按份数限制）
  JIAN_BACKUP_RETENTION_DAYS
                     自动备份保留天数（默认 30；0 = 不限天数）
  JIAN_MIGRATION_CREDENTIAL_KEY
                     在线迁移凭据 AES-256-GCM 密钥（Base64 32 字节）
  JIAN_TLS_ADDR      HTTPS 监听地址（为空则不启用 HTTPS）
  JIAN_TLS_CERT      TLS 证书 PEM 路径（配置 JIAN_TLS_ADDR 时必填）
  JIAN_TLS_KEY       TLS 私钥 PEM 路径（配置 JIAN_TLS_ADDR 时必填）
  JIAN_SERVER       query 子命令的远端实例基址（形如 https://host:port）
  JIAN_TOKEN        query 子命令的访问令牌（也可用 --token 覆盖）

示例：
  jianartifact run
  jianartifact admin reset --username admin
  jianartifact admin backfill-checksums --all
  jianartifact status
  jianartifact query repos
  jianartifact query ls maven-public/org/springframework
`, version)
}

// healthcheck 对本进程监听地址发起 GET /readyz，返回 200 视为就绪（退出 0），否则报错。
func healthcheck() error {
	_, port, err := net.SplitHostPort(listenAddr())
	if err != nil || port == "" {
		port = "8080"
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%s/readyz", port))
	if err != nil {
		return err
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/readyz 返回 %d", resp.StatusCode)
	}
	return nil
}

// listenAddr 返回 HTTP 监听地址（环境变量 JIAN_HTTP_ADDR，默认 :8080）。
func listenAddr() string {
	if addr := os.Getenv("JIAN_HTTP_ADDR"); addr != "" {
		return addr
	}
	return ":8080"
}

// blobWritableCheck 返回一个就绪自检：探测 blob 目录可写（写入并删除探针文件）。
func blobWritableCheck(blobDir string) httpserver.ReadinessCheck {
	return func() error {
		probe := filepath.Join(blobDir, ".readyz-probe")
		if err := os.WriteFile(probe, []byte("ok"), 0o600); err != nil {
			return fmt.Errorf("blob 目录不可写：%w", err)
		}
		_ = os.Remove(probe)
		return nil
	}
}

// newApplicationHandler 按启动期格式集合构造完整 HTTP 服务。
// 未启用格式不构造其专属 handler，也不注册其原生协议路由。
func newApplicationHandler(cfg *config.Config, svc *appServices, assets fs.FS) http.Handler {
	checks := []func() error{svc.db.Ping, blobWritableCheck(cfg.BlobDir), svc.blobs.Probe}
	// 允许访问的域名白名单（后台设置，节点本地；空列表不限制）。
	allowedHosts := func() []string { return svc.settingSvc.AllowedHostsList() }
	// 回源 Token 校验（后台「设置-安全防护」；节点本地，运行时生效）。
	originTokenGuard := func() (bool, string, string) { return svc.settingSvc.OriginTokenGuard() }
	authenticator := auth.NewAuthenticator(svc.jwt, svc.store, auth.WithAllowedHosts(allowedHosts))
	apiHandlers := svc.handlers(version, checks)

	// 各格式协议共享基础资产处理器；空格式列表时不创建任何协议处理对象。
	var rawHandler *protocol.RawHandler
	if cfg.EnabledFormats.Any() {
		rawHandler = protocol.NewRawHandler(svc.assetSvc, svc.repoSvc)
		rawHandler.SetPublishPolicy(svc.publishPolicySvc)
		rawHandler.SetQuotaGuard(svc.quotaSvc) // 仓库存储配额（预检早拒 + 提交点权威复检）
		rawHandler.SetAudit(apiHandlers.AuditLog)
		rawHandler.SetOperationAudit(apiHandlers.ProtocolAssetOperationAudit)
		rawHandler.SetSecurityAudit(svc.securityAudit)
		rawHandler.SetAdmission(svc.admission) // hosted Raw 写入走私有候选准入
		apiHandlers.SetWebTransfers(rawHandler, svc.assetDownloadSvc)
	}

	var dispatcher *protocol.Dispatcher
	var mavenHandler *protocol.MavenHandler
	if cfg.EnabledFormats.Has("raw") || cfg.EnabledFormats.Has("maven") {
		if cfg.EnabledFormats.Has("maven") {
			mavenHandler = protocol.NewMavenHandler(rawHandler)
		}
		dispatcher = protocol.NewDispatcher(svc.repoSvc, rawHandler, mavenHandler, cfg.EnabledFormats)
	}

	var npmHandler *protocol.NpmHandler
	if cfg.EnabledFormats.Has("npm") {
		npmHandler = protocol.NewNpmHandler(rawHandler, svc.store, svc.tokenSvc, svc.publicURL)
		npmHandler.SetPublicURLFn(func() string { return svc.settingSvc.PublicURL() })
		// npm 仓库经 /repository/ 通用路径时保持完整 npm 语义（发布 tarball、
		// 版本合并与 dist.tarball 重写），与 /npm/ 前缀一致。
		if dispatcher != nil {
			dispatcher.SetNpm(npmHandler)
		}
	}

	var ociHandler *protocol.OCIHandler
	if cfg.EnabledFormats.Has("docker") {
		ociHandler = protocol.NewOCIHandler(rawHandler, svc.ociSvc)
	}

	var cargoHandler *protocol.CargoHandler
	if cfg.EnabledFormats.Has("cargo") {
		cargoHandler = protocol.NewCargoHandler(rawHandler, svc.cargoSvc, cfg.PublicURL)
	}

	var pypiHandler *protocol.PypiHandler
	if cfg.EnabledFormats.Has("pypi") {
		pypiHandler = protocol.NewPypiHandler(rawHandler, svc.formatMetadataSvc, svc.publicURL)
	}

	var goProxyHandler *protocol.GoProxyHandler
	if cfg.EnabledFormats.Has("gomod") {
		goProxyHandler = protocol.NewGoProxyHandler(rawHandler)
	}

	var nugetHandler *protocol.NuGetHandler
	if cfg.EnabledFormats.Has("nuget") {
		nugetHandler = protocol.NewNuGetHandler(rawHandler, svc.formatMetadataSvc, svc.publicURL)
	}

	srv := httpserver.New(version,
		httpserver.WithSourcePolicy(cfg.SourcePolicy),
		httpserver.WithGuard(svc.guard),
		httpserver.WithIngressGate(&svc.ingressGate),
		httpserver.WithReadinessCheck(svc.db.Ping),
		httpserver.WithReadinessCheck(blobWritableCheck(cfg.BlobDir)),
		httpserver.WithReadinessCheck(svc.blobs.Probe),
		httpserver.WithWriteFreeze(svc.freeze.State),                              // 运行时写入冻结窗口（未冻结时中间件为空操作）
		httpserver.WithIncidentWriteLockGate(apiHandlers.IncidentWriteLockGate()), // 事故写锁入口裁决
		httpserver.WithHandlers(apiHandlers),
		httpserver.WithManagementSecurityAudit(apiHandlers.AuditLog),
		httpserver.WithSecurityAuditRead(authenticator.SecurityAuditPrincipal(api.RejectSecurityAuditPrincipal), func() api.HealthStatusAuditCollection {
			return api.SecurityAuditCollectionProbe(svc.securityAudit.Health())
		}),
		httpserver.WithAllowedHosts(allowedHosts),
		httpserver.WithOriginTokenGuard(originTokenGuard),
		httpserver.WithMiddleware(func(c *gin.Context) {
			// 候选详情独立区分凭据无效、通道不许与鉴权仓储不可用。
			if c.Request.Method == http.MethodGet && c.FullPath() == "/api/v1/security/admission/candidates/:operationId" {
				return
			}
			authenticator.Optional()(c)
		}),
		// 在既有协议中间件内成对维护在途并发，并记录端到端延迟观察值
		// （*metrics.Registry 结构化满足 httpserver.ProtocolObserver，无需适配器）。
		httpserver.WithProtocolObserver(svc.metricsReg),
		httpserver.WithProtocolMetric(func(c *gin.Context) {
			cacheResult, _ := c.Get(protocol.CacheResultContextKey)
			svc.dashboardSvc.RecordProtocol(domain.ProtocolMetric{CompletedAt: time.Now().UTC(), Method: c.Request.Method, Status: c.Writer.Status(), CacheResult: cacheResultString(cacheResult)})
			// Prometheus 指标——复用同一钩子累加协议请求计数（进程内，不写库）。
			svc.metricsReg.ProtocolRequest(c.Request.Method, c.Writer.Status(), cacheResultString(cacheResult))
			// 制品下载计量（只认 GET+200 的完整传输；该钩子只服务制品协议请求，
			// 路径解析与 UA 归类在服务内完成——原始 UA 串不落库）。
			svc.assetDownloadSvc.RecordDownload(c.Request.Method, c.Writer.Status(), c.Request.URL.Path, auditctx.ClientIP(c.Request.Context()), c.Request.UserAgent(), time.Now().UTC())
		}),
		httpserver.WithProtocolRoutes(func(r gin.IRouter) {
			protocolMW := authenticator.Protocol().Optional()
			cargoProtocolMW := authenticator.CargoProtocol().Optional()
			authMW := authenticator.Optional()
			if dispatcher != nil {
				protocol.RegisterRoutes(r, dispatcher, protocolMW)
			}
			if npmHandler != nil {
				protocol.RegisterNpmRoutes(r, npmHandler, protocolMW)
			}
			if ociHandler != nil {
				protocol.RegisterOCIRoutes(r, ociHandler, protocolMW)
			}
			if cargoHandler != nil {
				protocol.RegisterCargoRoutes(r, cargoHandler, cargoProtocolMW)
			}
			if pypiHandler != nil {
				protocol.RegisterPypiRoutes(r, pypiHandler, protocolMW)
			}
			if goProxyHandler != nil {
				protocol.RegisterGoProxyRoutes(r, goProxyHandler, protocolMW)
			}
			if nugetHandler != nil {
				protocol.RegisterNuGetRoutes(r, nugetHandler, protocolMW)
			}
			// 迁移辅助（主体由 Optional 注入，admin 在 handler 内校验）。
			r.POST("/api/v1/migrations/offline-index/scan", authMW, apiHandlers.StartOfflineDirIndex)
			r.GET("/api/v1/migrations/offline-index", authMW, apiHandlers.GetOfflineDirIndex)
			r.POST("/api/v1/migrations/offline-index/cancel", authMW, apiHandlers.CancelOfflineDirIndex)
			// 运维端点
			r.POST("/api/v1/repositories/:name/cleanup", authMW, apiHandlers.CleanupEmptyMavenArtifacts)
			// Maven 网页上传仅在 Maven 启用时注册。
			if mavenHandler != nil {
				r.POST("/api/v1/repositories/:name/maven-upload", authMW, mavenHandler.UploadForm)
			}
			// 目录懒加载 tree API
			r.GET("/api/v1/repositories/:name/tree", authMW, apiHandlers.ListRepositoryTree)
			// 仓库详情下载趋势与总下载（权限同 tree；非契约端点，结构收口在
			// openapi.yaml 的 RepositoryDownloadTrendResponse，路径按 tree 先例不入契约）
			r.GET("/api/v1/repositories/:name/download-trend", authMW, apiHandlers.GetRepositoryDownloadTrend)
			// 分组下载趋势 /api/v1/observability/downloads/trend 已收口进契约，
			// 由 RegisterHandlersWithOptions 注册（勿在此重复注册，避免 gin 路由冲突）。
			// 公开接口 /api/v1/public/repositories 同样已收口进契约（响应含全局置顶名），
			// 由 RegisterHandlersWithOptions 注册，不再经此处手写注册。
			// 全局搜索
			r.GET("/api/v1/search", authMW, apiHandlers.SearchAssets)
			// 搜索索引回填状态与全量重建（仅管理员，admin 校验在 handler 内）。
			// 与上一行同组同先例——**非契约端点**，不写入 api/openapi.yaml：它们只服务运维观测
			// 与故障修复，形状会随后续批次（查询改写、suggest）演进，不为易变的内部进度形状
			// 引入对外承诺。理由详见 internal/api/search_index_handlers.go 文件头。
			r.GET("/api/v1/search/index", authMW, apiHandlers.GetSearchIndexStatus)
			r.POST("/api/v1/search/index/rebuild", authMW, apiHandlers.RebuildSearchIndex)
			// 存储体检（只读，仅管理员）。同上为**非契约端点**：它服务运维手动排障，
			// 返回「此刻磁盘上可回收的东西有多少」，形状随清理能力演进，不属于协议客户端
			// 依赖的稳定面。**刻意只读**：仓库删除与 blob 回收不可逆，自动清理会把一次
			// 误判变成数据丢失，清理仍交给既有作业按明确间隔执行。
			r.GET("/api/v1/maintenance/storage-health", authMW, apiHandlers.GetStorageHealth)
			// 受管 mihomo 的出站代理观测（仅管理员，非契约端点，admin 校验在 handler 内）。
			// 两个端点只服务管理端展示：实时指标来自 mihomo 自身的管理 API，
			// 趋势来自本进程的分钟采样。形状随「还能读到什么」演进，故不入契约。
			r.GET("/api/v1/outbound-proxies/:id/stats", authMW, apiHandlers.GetOutboundProxyStats)
			r.GET("/api/v1/outbound-proxies/:id/traffic", authMW, apiHandlers.GetOutboundProxyTraffic)
			// 定向清理与清理任务队列（仅管理员，非契约端点）。
			// 执行端点只把目标**移入回收站**，不做物理删除——误点可恢复。
			r.POST("/api/v1/maintenance/cleanup/preview", authMW, apiHandlers.PreviewCleanup)
			r.POST("/api/v1/maintenance/cleanup", authMW, apiHandlers.ExecuteCleanup)
			r.GET("/api/v1/maintenance/clean-tasks", authMW, apiHandlers.ListCleanTasks)
			r.GET("/api/v1/maintenance/clean-tasks/:id", authMW, apiHandlers.GetCleanTask)
			// 回收站（仅管理员，非契约端点）：让定向清理可逆。
			// restore 是反向操作，不做二次防护；purge / purge-all 不可逆，防护在界面上。
			r.GET("/api/v1/maintenance/trash", authMW, apiHandlers.ListTrash)
			r.POST("/api/v1/maintenance/trash/restore", authMW, apiHandlers.RestoreTrash)
			r.POST("/api/v1/maintenance/trash/purge", authMW, apiHandlers.PurgeTrash)
			r.POST("/api/v1/maintenance/trash/purge-all", authMW, apiHandlers.PurgeAllTrash)
			// 搜索建议（搜索框下拉候选：包名 + 仓库名）。
			// 同上为**非契约端点**，不写入 api/openapi.yaml：它只服务前端搜索框，候选形状会随
			// 包坐标解析口径演进，不是协议客户端依赖的稳定面。权限（管理员搜全部 / 其余
			// public ∪ 被授 read）在领域层统一判定，可读集合为空时返回 200 + 空 items 而非 403。
			r.GET("/api/v1/search/suggest", authMW, apiHandlers.SuggestSearch)
			// 匿名访问全局开关（admin，主体由 Optional 注入，handler 内校验）
			r.GET("/api/v1/settings/anonymous-access", authMW, apiHandlers.GetAnonymousAccessSetting)
			r.PUT("/api/v1/settings/anonymous-access", authMW, apiHandlers.PutAnonymousAccessSetting)
			// 设置读写端点（admin，基础配置四项：匿名开关/对外 URL/回源超时/同步间隔）
			r.GET("/api/v1/settings", authMW, apiHandlers.GetSettings)
			r.GET("/api/v1/settings/history", authMW, apiHandlers.GetSettingHistory)
			r.PUT("/api/v1/settings", authMW, apiHandlers.PutSettings)
			// 开源协议清单（admin 专属；清单不再打进前端 bundle，见 internal/licenses）
			r.GET("/api/v1/licenses", authMW, apiHandlers.GetLicenses)
			// 复制退役：数据面 /api/v1/cluster/sync/* 与管理面 /api/v1/cluster* 均已摘除。
			// 审计日志（分页 + 筛选：actor/action/repo/from/to，仅管理员）
			r.GET("/api/v1/audit-logs", authMW, apiHandlers.GetAuditLogs)
		}),
		httpserver.WithProtocolPrefixes(formats.AllPrefixes()...),
	)
	return srv.Handler(assets)
}

func cacheResultString(value any) string {
	result, _ := value.(string)
	if result == "hit" || result == "miss" {
		return result
	}
	return ""
}

func run() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("加载配置：%w", err)
	}

	// 在打开数据库连接之前应用待生效的备份恢复（替换 db 文件时不能有打开的连接）。
	owner, err := recovery.New(cfg.DataDir).Acquire()
	if err != nil {
		return err
	}
	defer owner.Close()
	if applied, outcome, err := domain.ApplySealedRestore(cfg.DataDir, cfg.DBPath, cfg.BlobDir); err != nil {
		return fmt.Errorf("应用待生效的备份恢复：%w", err)
	} else if applied {
		fmt.Fprintf(os.Stderr, "已应用待生效的备份恢复：%s\n", outcome.Summary())
	}

	svc, err := openServices(cfg, withFreezePersistence(), withStaleWorkDirCleanup())
	if err != nil {
		return err
	}
	closed := false
	defer func() {
		if !closed {
			_ = svc.db.Close()
		}
	}()

	assets, err := web.Assets()
	if err != nil {
		return fmt.Errorf("加载内嵌前端资源：%w", err)
	}

	gate, err := svc.incidentSvc.RecoveryGateStatus(context.Background())
	if err != nil {
		return fmt.Errorf("读取恢复隔离状态：%w", err)
	}
	if err = recovery.New(cfg.DataDir).CheckEpoch(gate.SecurityEpoch); err != nil {
		return err
	}
	if err = recovery.New(cfg.DataDir).CheckBinding(gate.RestoreID, gate.State); err != nil {
		return err
	}
	isolated := gate.State != "normal"
	if isolated {
		// 恢复期只在本机随机端口接受审核，既有反向代理和 TLS 监听不得暴露隔离服务。
		cfg.HTTPAddr = "127.0.0.1:0"
		cfg.TLSAddr = ""
	}
	handler := newApplicationHandler(cfg, svc, assets)
	ingressCtx, stopIngress := context.WithCancel(context.Background())
	defer stopIngress()
	baseIngress := func(net.Listener) context.Context { return ingressCtx }
	httpServer := &http.Server{Addr: cfg.HTTPAddr, Handler: handler, ReadHeaderTimeout: 10 * time.Second, BaseContext: baseIngress}
	svc.guard.Configure(httpServer)
	var tlsServer *http.Server
	if cfg.TLSAddr != "" {
		tlsServer, err = buildTLSServer(cfg, handler)
		if err != nil {
			return fmt.Errorf("配置了 %s 但 TLS 启动失败：%w", config.EnvTLSAddr, err)
		}
		tlsServer.BaseContext = baseIngress
	}

	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	auditCtx, stopAudit := context.WithCancel(context.Background())
	defer stopAudit()
	if err := svc.securityAudit.Start(auditCtx); err != nil {
		return fmt.Errorf("启动安全审计：%w", err)
	}

	if !isolated {
		// 复制退役：出站同步调度器已随集群功能移除。
		// 收尾上次进程遗留的"生成中"备份包，避免列表里留下永久幻影。
		if n, err := svc.backupSvc.ReconcileStartup(); err == nil && n > 0 {
			fmt.Fprintf(os.Stderr, "备份：标记 %d 个服务重启遗留的生成中包为失败\n", n)
		}
		// 清理任务收口：把上次进程遗留的 queued/running 标为 interrupted。
		// 不做这一步的后果不是「少一条记录」——单并发守卫以「是否存在 running」为判据，
		// 残留的 running 会让此后每一次清理都被 409 拒绝且无法自愈，表现为「清理功能坏了」。
		if n, err := svc.cleanTaskRepo.MarkInterruptedOnStartup(); err != nil {
			fmt.Fprintf(os.Stderr, "清理任务：标记重启遗留任务失败：%v\n", err)
		} else if n > 0 {
			fmt.Fprintf(os.Stderr, "清理任务：标记 %d 个服务重启遗留的任务为中断\n", n)
		}
		// 清理崩在导入中途留下的暂存目录（有 restore.pending 时不清理，
		// 那是等待本次启动替换数据库的正品，由 ApplyPendingRestore 处理）。
		if err := svc.restoreSvc.ReconcileStaleStaging(); err != nil {
			fmt.Fprintf(os.Stderr, "导入：清理残留暂存目录失败：%v\n", err)
		}
		// 清理到期未完成的分片上传会话（磁盘 + 记录）；失败仅记日志，不影响启动。
		if n, err := svc.backupUploads.ReconcileExpired(time.Now()); err != nil {
			fmt.Fprintf(os.Stderr, "分片上传：清理过期会话失败：%v\n", err)
		} else if n > 0 {
			fmt.Fprintf(os.Stderr, "分片上传：清理 %d 个过期上传会话\n", n)
		}
		// 分钟聚合与当前主机采样只由运行期定时任务驱动，启动不扫描历史数据。
		svc.dashboardSvc.Start(ctx, time.Now)
		svc.assetDownloadSvc.Start(ctx, time.Now)
		svc.hostMonitoringSvc.Start(ctx, time.Now)
		// 上游健康采样的定期落盘（每 5s 一次 + ctx 结束后最后一次 flush）。
		// 它必须在 scheduler.Start 之前挂上：回源请求随时可能开始产生采样，
		// 早一秒开始刷盘就少一段只存在内存里、等不到落盘就关停的数据。
		svc.upstreamHealthSvc.Start(ctx)
		// 受管 mihomo 的流量采样：周期读取各实例的累计字节并折算增量落盘。
		// 只在有 kind=mihomo 代理且其实例在跑时产生数据，其余情况空转（每轮遍历一次列表）。
		svc.mihomoTrafficSampler.Start(ctx)
		// 维护类周期作业的统一调度器（作业已在 wiring 装配期注册完毕）。
		svc.scheduler.Start(ctx)
		// 搜索索引的后台异步回填。一次性任务、不阻塞启动（这里只是挂 goroutine），
		// 分批推进水位、可中断续跑；未完成期间搜索照常可用（走既有 LIKE 路径）。
		// 不用调度器：回填要尽快开始、只跑一次、跑完即退出，与周期作业语义相反。
		svc.searchIndexSvc.Start(ctx)
	} else {
		fmt.Fprintln(os.Stderr, "恢复隔离中，后台清理与发布暂停，确认后须重启服务")
	}

	errCh := make(chan error, 2)
	go func() {
		fmt.Printf("JianArtifact %s 正在监听 %s\n", version, cfg.HTTPAddr)
		listener, e := net.Listen("tcp", httpServer.Addr)
		if e != nil {
			errCh <- e
			return
		}
		if isolated {
			fmt.Fprintf(os.Stderr, "本机恢复审核入口：http://%s\n", listener.Addr())
		}
		if err := httpServer.Serve(svc.guard.Listen(listener)); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	if tlsServer != nil {
		go func() {
			fmt.Printf("JianArtifact %s TLS 正在监听 %s\n", version, cfg.TLSAddr)
			svc.guard.Configure(tlsServer)
			tlsListener, listenErr := net.Listen("tcp", tlsServer.Addr)
			if listenErr != nil {
				errCh <- listenErr
				return
			}
			if err := tlsServer.ServeTLS(svc.guard.Listen(tlsListener), cfg.TLSCert, cfg.TLSKey); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	// 一键重启的"该重启了"信号（触发点已在装配期接到领域服务上）。
	// 它由 HTTP 端点受理后延迟发出，因此这条分支就是"重启"本身：
	// 先优雅关停（与 SIGTERM 同一条路），再自替换映像。
	restartCh := svc.restartCh
	if restartCh == nil {
		// CLI 子命令不会走到这里（它们不启动 HTTP 服务）；真到了也只说明装配漏了，
		// 用一条永不触发的通道兜底，避免 select 里出现 nil 通道分支。
		restartCh = make(chan struct{})
	}

	var serveErr error
	restart := false
	select {
	case err := <-errCh:
		serveErr = fmt.Errorf("HTTP 服务异常：%w", err)
	case <-signalCtx.Done():
		fmt.Println("收到关停信号，正在优雅关停……")
	case <-restartCh:
		restart = true
		fmt.Println("收到一键重启请求，正在优雅关停……")
	}
	noteSearchBackfillInterrupted()
	shutdownErr := svc.shutdownApplication(func() {
		stopIngress()
		stopAudit()
	}, cancel, httpServer, tlsServer)
	closed = true
	return finishApplication(errors.Join(serveErr, shutdownErr), restart, domain.ReplaceSelf)
}

func finishApplication(shutdownErr error, restart bool, replaceSelf func() error) error {
	if shutdownErr != nil {
		return shutdownErr
	}
	if !restart {
		fmt.Println("已关停。")
		return nil
	}

	// 只有入口、采集和数据库全部关停后才自替换，否则新进程可能接手未完成的操作。
	fmt.Println("已关停，正在自替换进程映像……")
	if err := replaceSelf(); err != nil {
		return fmt.Errorf("一键重启：自替换失败（argv[0]=%q）：%w", os.Args[0], err)
	}
	return errors.New("一键重启：自替换未生效，进程仍在运行")
}

// noteSearchBackfillInterrupted 在关停路径上说明「后台索引回填可能被本批中断」。
//
// 为什么不在关停时等它退出：回填跑在 domain.SearchIndexService 自己的 goroutine 里，
// 关停只需要停止推进水位，等待会把关停时间额外绑在「当前批次还剩多少行」上。
// 大库一批可能有几十万行，等待可能耗尽外部编排器的终止预算；HTTP 的 15 秒只限制优雅排空。
//
// 不等待是安全的：水位（search_index_state.last_id）在**每批提交时**落库，被中断的那一批
// 至多回退到该批起点，下次启动从 last_id 续跑，不重复灌也不漏行；未完成期间搜索走既有
// 全表 LIKE 路径，结果仍然正确。代价只是「本批白做一次」，所以不在关停路径里等。
//
// 但仍然要打这一行日志：否则运维在「刚重启后 indexed 比关停前还少一点」时无从判断
// 是回退了还是索引坏了。
func noteSearchBackfillInterrupted() {
	fmt.Fprintln(os.Stderr, "提示：搜索索引的后台回填可能在本批中被中断；水位按批提交，下次启动将从 last_id 续跑，无需人工干预。")
}

// registerBlobGCJob 把孤立 blob 定时清理注册为调度器作业：按固定间隔执行、启动不立即扫描；
// 间隔 <= 0 或清理函数为空时不注册（禁用语义，对齐 JIAN_BLOB_GC_INTERVAL=0）。
// 复制退役后不再有 standby（此前 standby 不 GC 以免误删对端仍引用的 blob）；
// 单节点视角下未引用 blob 即可回收。
func registerBlobGCJob(sched *scheduler.Scheduler, interval time.Duration, cleanup func() (int, error)) {
	if interval <= 0 || cleanup == nil {
		return
	}
	sched.Register("blob-gc", interval, func(context.Context) error {
		removed, err := cleanup()
		if err != nil {
			return err
		}
		if removed > 0 {
			log.Printf("blob 定时清理完成：回收 %d 个未引用 blob", removed)
		}
		return nil
	})
}

// buildTLSServer 构造服务内置 TLS 的 http.Server。
// 先加载并校验 PEM 证书对;失败返回错误,由调用方决定整体启动失败(防静默降级)。
func buildTLSServer(cfg *config.Config, handler http.Handler) (*http.Server, error) {
	if strings.TrimSpace(cfg.TLSCert) == "" || strings.TrimSpace(cfg.TLSKey) == "" {
		return nil, fmt.Errorf("配置了 %s 但缺少 %s / %s", config.EnvTLSAddr, config.EnvTLSCert, config.EnvTLSKey)
	}
	if _, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey); err != nil {
		return nil, fmt.Errorf("加载 TLS 证书失败(%s/%s)：%w", cfg.TLSCert, cfg.TLSKey, err)
	}
	return &http.Server{
		Addr:              cfg.TLSAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}, nil
}

// smtpNotificationMailer 返回安全通知 SMTP 投递的实发送函数。未配置时返回 nil。
// 凭据绝不走明文：端口 465 走隐式 TLS，其余端口强制 STARTTLS 协商，
// 服务端不宣告 STARTTLS 即视为暂时失败重试而不是降级明文发送。
// net/smtp 不接收 ctx，因此尝试超时由 goroutine+select 外置截止
// （被截止的发送在后台成功也只记 failed＝安全侧至多重复送达）。
func smtpNotificationMailer(c config.SMTPConfig) domain.NotificationMailer {
	if !c.Enabled() {
		return nil
	}
	addr := fmt.Sprintf("%s:%d", c.Host, c.Port)
	tlsCfg := &tls.Config{ServerName: c.Host, MinVersion: tls.VersionTLS12}
	var authn smtp.Auth
	if c.User != "" {
		authn = smtp.PlainAuth("", c.User, c.Password, c.Host)
	}
	send := func(msg []byte, to string) error {
		var client *smtp.Client
		if c.Port == 465 {
			conn, err := tls.Dial("tcp", addr, tlsCfg)
			if err != nil {
				return err
			}
			client, err = smtp.NewClient(conn, c.Host)
			if err != nil {
				_ = conn.Close()
				return err
			}
		} else {
			var err error
			client, err = smtp.Dial(addr)
			if err != nil {
				return err
			}
			// 明文回路绝不放凭据与正文：不宣告 STARTTLS 即失败。
			if ok, _ := client.Extension("STARTTLS"); !ok {
				_ = client.Close()
				return errors.New("smtp server does not offer STARTTLS")
			}
			if err := client.StartTLS(tlsCfg); err != nil {
				_ = client.Close()
				return err
			}
		}
		defer func() { _ = client.Close() }()
		if authn != nil {
			if ok, _ := client.Extension("AUTH"); !ok {
				return errors.New("smtp server does not offer AUTH")
			}
			if err := client.Auth(authn); err != nil {
				return err
			}
		}
		if err := client.Mail(c.From); err != nil {
			return err
		}
		if err := client.Rcpt(to); err != nil {
			return err
		}
		w, err := client.Data()
		if err != nil {
			return err
		}
		if _, err := w.Write(msg); err != nil {
			return err
		}
		if err := w.Close(); err != nil {
			return err
		}
		return client.Quit()
	}
	return func(ctx context.Context, to, subject, text string) error {
		msg := "From: " + c.From + "\r\nTo: " + to + "\r\nSubject: " + subject +
			"\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + text
		done := make(chan error, 1)
		go func() { done <- send([]byte(msg), to) }()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-done:
			return err
		}
	}
}

// qqNotificationSender 返回安全治理 QQ 渠道的发送函数；未配置时返回 nil。
// 薄适配器：官方 BotGo 凭据未就绪期间，向配置端点 POST {openid,title,text}。
// 响应 2xx 视为发送成功，其余按临时错误进入重试。
func qqNotificationSender(c config.QQConfig) domain.NotificationQQSender {
	if !c.Enabled() {
		return nil
	}
	client := &http.Client{Timeout: 15 * time.Second}
	type qqPayload struct {
		Openid string `json:"openid"`
		Title  string `json:"title"`
		Text   string `json:"text"`
	}
	return func(ctx context.Context, openid, title, text string) error {
		buf, err := json.Marshal(qqPayload{Openid: openid, Title: title, Text: text})
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, bytes.NewReader(buf))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if c.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.Token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("qq endpoint %d", resp.StatusCode)
		}
		return nil
	}
}
