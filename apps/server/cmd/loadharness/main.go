// Package main 实现 JianArtifact 的本地 HTTP 压测 harness（dev-only）。
//
// 用途：在**单个进程内**装配完整协议栈（真实 SQLite + blob 存储 + 领域服务 + 鉴权 +
// Raw 协议路由），注入测试专用的放行回环上游客户端与进程内桩上游，供 k6 对真实 HTTP
// 接口施加负载，并由 scripts/load/run.* 采集成基线报告。
//
// 为什么不用发布二进制：生产回源客户端（upstream.NewClient）按 SSRF 策略拒绝回环 /
// 私网地址，因此「发布二进制 + 本地桩上游」的 proxy 场景在发布产物上不可能成立；
// 本工具改用 upstream.NewTestClient 在进程内装配，**不为一个压测场景放宽生产安全策略**。
//
// 警告：本命令仅供本地压测，**不得用于生产部署**——它使用固定开发密钥、放行回环上游、
// 并在进程内直接播种仓库 / ACL / 令牌，绕过了正常的管理流程与安全校验。
//
// 装配方式与 cmd/jianartifact 保持一致（同一批导出构造器与 httpserver 选项），改动协议接线
// 时两者必须同步。**已知差异（逐项列出，避免「只差三处旁路」这类会误导数字的表述）**：
//
//  1. dev-only 旁路三处：固定开发密钥（devJWTSecret）、upstream.NewTestClient 放行回环
//     上游、进程内直接播种仓库 / ACL / 令牌 / 制品（不经管理 API）。
//  2. 写路径钩子已按生产接线补齐：发布账号策略、仓库存储配额（含
//     流内早拒计数）与审计（普通审计 + 原子制品操作的同事务审计）。
//  3. 仍未装配的中间件（对数据面延迟的影响见括注）：
//     - httpserver.WithManagementSecurityAudit（只作用于管理面端点）；
//     - httpserver.WithAllowedHosts（主机名白名单）与 httpserver.WithOriginTokenGuard（回源令牌
//     回源令牌）：两者一旦配置就同样校验协议请求，harness 一律按「未配置」运行（等价于
//     白名单为空、回源令牌未启用），因此不引入这两道校验的开销；
//     - blobWritableCheck 就绪自检（harness 只查 SQLite 可写）。
//  4. 未装配的计量与统计钩子：生产的协议钩子还会调用仪表盘 RecordProtocol 与下载
//     计量 RecordDownload；两者都是**进程内累计 + 定时落库**（不是同步写库），因此对延迟
//     数字影响很小，但生产每次协议请求会多一次互斥锁 + 计数，报告的延迟因此仍略偏乐观。
//  5. 写入冻结窗口未装配（httpserver.WithWriteFreeze）：未冻结时是空操作，故对
//     数字无影响，但 harness 无法复现「冻结窗口内拒绝写入」的行为。
//  6. 格式路由只挂 Raw（含 Maven 包装）到 /repository 前缀；未挂 npm / OCI / cargo / pypi /
//     goproxy / nuget 的专属路由，也未使用 formats.AllPrefixes()。
//  7. 不挂载前端静态资源（Handler 传 nil），缺 web/dist 也能编译运行。
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/api"
	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/blobstore"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/formats"
	"github.com/wcpe/jianartifact/apps/server/internal/httpserver"
	"github.com/wcpe/jianartifact/apps/server/internal/metrics"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/protocol"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
	"github.com/wcpe/jianartifact/apps/server/internal/upstream"
)

// harnessVersion 是 harness 自身的版本标识：只出现在握手行与 /readyz 的已认证响应里，
// 不冒充任何发布版本号。
const harnessVersion = "loadharness"

// 构建来源标识：由包装脚本在构建时经 -ldflags 注入（scripts/load/run.ps1 / run.sh 传
// -X main.buildCommit=... -X main.buildBranch=... -X main.buildDirty=...）。
// 缺省值是 "unknown" 而不是空串：手工 go build 时不注入也照常工作，
// 同时报告与自检端点上一眼能看出「这份二进制没有来源标识」，而不是被读成「没有脏改动」。
var (
	buildCommit = "unknown"
	buildBranch = "unknown"
	buildDirty  = "unknown"
)

// buildInfo 是注入的构建来源标识，随握手行与自检端点暴露给报告；
// 它只回答「这份二进制是怎么来的」，不参与任何业务逻辑。
type buildInfo struct {
	// Commit 是构建工作区的 git 短 hash（未注入时为 unknown）。
	Commit string `json:"commit"`
	// Branch 是构建工作区的分支名（分离头指针时为 HEAD；未注入时为 unknown）。
	Branch string `json:"branch"`
	// Dirty 标记构建工作区是否有未提交改动（含未跟踪文件）：true / false / unknown（未注入）。
	Dirty string `json:"dirty"`
}

// currentBuildInfo 返回本次构建的来源标识。
func currentBuildInfo() buildInfo {
	return buildInfo{Commit: buildCommit, Branch: buildBranch, Dirty: buildDirty}
}

// devJWTSecret 是 harness 的**固定开发签名密钥**：仅本地压测使用。
// 进程与数据目录都是临时的、令牌不出本机，且此值显然不是生产密钥；
// 真实部署必须经 JIAN_JWT_SECRET 指定密钥，绝不使用本值。
const devJWTSecret = "loadharness-dev-only-key-not-for-production"

// 播种的仓库名与账号名：既有的三种 Raw 仓库类型各一个，供各场景按名访问。
const (
	hostedRepoName = "load-hosted"
	proxyRepoName  = "load-proxy"
	groupRepoName  = "load-group"
	loadUsername   = "load-operator"
)

// 自检观测端点路径（均匿名；只服务本地压测，不参与生产装配）。
const (
	statsPath    = "/__loadharness/stats"
	shutdownPath = "/__loadharness/shutdown"
)

// options 汇集 harness 的启动参数。
type options struct {
	// addr 是协议服务的监听地址；端口为 0 时由内核分配，实际地址见握手行。
	addr string
	// dataDir 是数据目录；为空时在系统临时目录下新建并在退出时清理。
	dataDir string
	// bigBytes 是大文件场景的制品大小。
	bigBytes int64
	// upstreamBytes 是桩上游回源正文大小。
	upstreamBytes int64
	// upstreamDelay 是桩上游的人为延迟，用于把冷回源窗口拉宽到可稳定观测的长度。
	upstreamDelay time.Duration
	// smallObjects 是小文件场景预置的制品数量。
	smallObjects int
	// smallBytes 是每件小文件的字节数。
	smallBytes int64
	// keepData 为真时保留自动创建的临时数据目录（排查用）。
	keepData bool
}

func main() {
	if err := run(); err != nil {
		log.Printf("压测 harness 异常退出：%v", err)
		os.Exit(1)
	}
}

// run 完成装配、播种、监听与优雅关停。
func run() error {
	opts := parseOptions()
	addr, err := loopbackListenAddress(opts.addr)
	if err != nil {
		return err
	}

	dataDir, cleanupDataDir, err := prepareDataDir(opts)
	if err != nil {
		return err
	}
	defer cleanupDataDir()

	db, err := persistence.Open(filepath.Join(dataDir, "jianart.db"))
	if err != nil {
		return fmt.Errorf("打开临时 SQLite：%w", err)
	}
	defer func() { _ = db.Close() }()
	if err := db.Migrate(); err != nil {
		return fmt.Errorf("执行数据库迁移：%w", err)
	}

	userRepo := repository.NewUserRepo(db)
	tokenRepo := repository.NewTokenRepo(db)
	revokedRepo := repository.NewRevokedRepo(db)
	repoRepo := repository.NewRepoRepo(db)
	aclRepo := repository.NewAclRepo(db)
	assetRepo := repository.NewAssetRepo(db)
	// 发布策略与审计存储：写路径钩子的取数与落库目标，与生产同表。
	publishPolicyRepo := repository.NewPublishPolicyRepo(db)
	auditLogRepo := repository.NewAuditLogRepo(db)
	settingSvc := domain.NewSettingService(repository.NewSettingRepo(db))

	// 回源客户端走测试专用旁路：允许访问回环桩上游。
	// **仅本地压测，不得用于生产部署**（生产必须用 upstream.NewClient 执行 SSRF 校验）。
	permissiveUpstream := upstream.NewTestClient(30 * time.Second)
	assetSvc := domain.NewAssetService(repoRepo, assetRepo, blobstore.NewStore(filepath.Join(dataDir, "blobs")), permissiveUpstream)
	repoSvc := domain.NewRepositoryService(repoRepo, aclRepo, assetRepo, settingSvc, userRepo)

	jwtMgr := auth.NewJWTManager([]byte(devJWTSecret))
	authenticator := auth.NewAuthenticator(jwtMgr, domain.NewAuthStore(userRepo, tokenRepo, revokedRepo))

	// 桩上游先起监听：proxy 仓库的 remoteUrl 要用它的实际地址。
	stub := newStubUpstream(opts.upstreamBytes, opts.upstreamDelay)
	if err := stub.start(); err != nil {
		return fmt.Errorf("启动进程内桩上游：%w", err)
	}
	defer stub.stop()

	runID := randomHex(8)
	seed, token, err := seedLoadData(seedDeps{
		users:  domain.NewUserService(userRepo),
		tokens: domain.NewTokenService(tokenRepo, userRepo),
		repos:  repoSvc,
		acls:   aclRepo,
		assets: assetSvc,
		stub:   stub,
		opts:   opts,
	})
	if err != nil {
		return err
	}

	// 关停入口：SIGINT/SIGTERM 与自检端点共用同一条取消路径。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 播种结束先做一次 GC 再开始采样：口令哈希（argon2id）按 64 MiB 内存硬化，
	// 这一次性分配会把堆抬到 ~64MiB 并在下次 GC 前一直计入；不清一次的话，
	// 压测期的「峰值内存」读数会被它支配，无法作为「内存与文件大小解耦」的证据。
	// 采样基线（baseHeapAllocBytes）就取在这次 GC 之后，报告可据此区分进程基线与压测期增长。
	runtime.GC()
	metricsReg := metrics.New()
	sampler := startMemorySampler()
	defer sampler.stop()

	// 管理面接线与生产同一个出口（api.Handlers），但**只装配压测用得到的依赖**：
	// Metrics 已接，故 /healthz、/readyz、/metrics 与协议路由可用；契约里的其余管理端点
	// 虽然同样注册了路由，但依赖为 nil，被调用时不可用（可能返回 500），压测不涉及它们。
	// AuditLogs 单独装配：协议写路径的审计要写进真实的审计表。
	apiHandlers := api.NewHandlers(api.Deps{
		Version:   harnessVersion,
		Checks:    []func() error{db.Ping},
		Metrics:   metrics.NewExposition(metricsReg, nil),
		AuditLogs: auditLogRepo,
	})

	// 生产写路径钩子（与 cmd/jianartifact 同一批导出构造器）：发布账号策略、
	// 仓库存储配额（提交点权威复检 + 早拒计数）与审计。
	// 三项都必须装配：缺失时 hosted-mixed 的写延迟会系统性偏乐观——生产每次 PUT 都要多一次
	// 发布策略判定、一次配额预检（提交点再复检）与一次审计写入。
	publishPolicySvc := domain.NewPublishPolicyService(publishPolicyRepo, repoRepo, assetRepo)
	quotaSvc := domain.NewRepoQuotaService(repoRepo, assetRepo)
	quotaSvc.SetRejectionRecorder(metricsReg)
	assetSvc.SetStorageQuotaCheck(quotaSvc.CheckCommit)

	rawHandler := protocol.NewRawHandler(assetSvc, repoSvc)
	rawHandler.SetPublishPolicy(publishPolicySvc)
	rawHandler.SetQuotaGuard(quotaSvc)
	rawHandler.SetAudit(apiHandlers.AuditLog)
	// 同事务操作审计与生产同口径：资产变更在提交点写审计，与制品操作同一事务。
	rawHandler.SetOperationAudit(apiHandlers.ProtocolAssetOperationAudit)
	dispatcher := protocol.NewDispatcher(repoSvc, rawHandler, protocol.NewMavenHandler(rawHandler), formats.Default())

	stats := &harnessStats{
		runID:     runID,
		startedAt: time.Now().UTC(),
		stub:      stub,
		sampler:   sampler,
		seed:      seed,
		goVersion: goVersion(),
	}

	srv := httpserver.New(harnessVersion,
		httpserver.WithReadinessCheck(db.Ping),
		httpserver.WithHandlers(apiHandlers),
		httpserver.WithMiddleware(api.MiddlewareFunc(authenticator.Optional())),
		// 延迟直方图与在途并发由既有协议中间件成对维护，
		// *metrics.Registry 结构化满足 httpserver.ProtocolObserver，与 main.go 同一接线方式。
		httpserver.WithProtocolObserver(metricsReg),
		httpserver.WithProtocolMetric(func(c *gin.Context) {
			cacheResult, _ := c.Get(protocol.CacheResultContextKey)
			metricsReg.ProtocolRequest(c.Request.Method, c.Writer.Status(), cacheResultString(cacheResult))
		}),
		httpserver.WithProtocolRoutes(func(r gin.IRouter) {
			// 压测自检端点：桩上游命中数与进程运行时读数，供包装脚本采集报告字段。
			// 不放在 /repository 前缀下，因此不进入协议指标（不污染被测口径）。
			r.GET(statsPath, func(c *gin.Context) { c.JSON(http.StatusOK, stats.snapshot(time.Now())) })
			r.POST(shutdownPath, func(c *gin.Context) {
				c.Status(http.StatusAccepted)
				// 优雅关停与信号走同一条路径：Windows 下包装脚本无法发 SIGTERM，
				// 经此端点仍能走完整关停（关停 SQLite、回收临时目录）。
				go stop()
			})
			protocol.RegisterRoutes(r, dispatcher, authenticator.Protocol().Optional())
		}),
		httpserver.WithProtocolPrefixes("/repository"),
	)

	// 不挂载前端静态资源（传 nil）：harness 不需要 web/dist，缺前端产物也能编译运行。
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("监听 %s：%w", opts.addr, err)
	}
	httpServer := &http.Server{Handler: srv.Handler(nil), ReadHeaderTimeout: 10 * time.Second}

	errCh := make(chan error, 1)
	go func() {
		if serveErr := httpServer.Serve(listener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
	}()

	baseURL := "http://" + listener.Addr().String()
	// 单行 JSON 握手输出（stdout 只有这一行，便于包装脚本解析）；
	// 其余中文日志一律走 stderr，不污染 stdout。
	printHandshake(handshake{
		Harness:     harnessVersion,
		RunID:       runID,
		BaseURL:     baseURL,
		MetricsURL:  baseURL + "/metrics",
		StatsURL:    baseURL + statsPath,
		ShutdownURL: baseURL + shutdownPath,
		ReadyURL:    baseURL + "/readyz",
		UpstreamURL: stub.url(),
		Token:       token,
		DataDir:     dataDir,
		Seed:        seed,
		Build:       currentBuildInfo(),
		PID:         os.Getpid(),
	})
	log.Printf("压测 harness 已就绪：协议地址 %s，桩上游 %s，数据目录 %s", baseURL, stub.url(), dataDir)

	select {
	case serveErr := <-errCh:
		return fmt.Errorf("HTTP 服务异常：%w", serveErr)
	case <-ctx.Done():
		log.Printf("收到关停信号，正在优雅关停……")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("优雅关停失败：%w", err)
	}
	log.Printf("已关停。")
	return nil
}

// parseOptions 解析命令行参数；用法说明为中文。
func parseOptions() options {
	var opts options
	flag.StringVar(&opts.addr, "addr", "127.0.0.1:19090", "本机回环监听地址；端口写 0 由内核分配（实际地址见握手行）")
	flag.StringVar(&opts.dataDir, "data-dir", "", "数据目录（SQLite 与 blob）；留空则在系统临时目录下新建，退出时清理")
	flag.Int64Var(&opts.bigBytes, "big-bytes", 64<<20, "大文件场景制品大小（字节，默认 64MiB）")
	flag.Int64Var(&opts.upstreamBytes, "upstream-bytes", 1<<20, "桩上游每次回源的正文大小（字节，默认 1MiB）")
	flag.DurationVar(&opts.upstreamDelay, "upstream-delay", 25*time.Millisecond,
		"桩上游人为延迟；冷回源窗口据此拉宽，single-flight 场景需明显大于并发请求的到达间隔")
	flag.IntVar(&opts.smallObjects, "small-objects", 64, "预置的小文件制品数量")
	flag.Int64Var(&opts.smallBytes, "small-bytes", 4<<10, "每件小文件的字节数（默认 4KiB）")
	flag.BoolVar(&opts.keepData, "keep-data", false, "保留自动创建的临时数据目录（排查用；指定 -data-dir 时本开关无意义）")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), `JianArtifact 本地 HTTP 压测 harness（dev-only，不得用于生产部署）

用法：
  loadharness [参数]

说明：
  进程内装配完整协议栈（临时 SQLite + blob + 领域服务 + 鉴权 + Raw 协议路由），
  注入测试专用上游客户端与进程内桩上游，并预置压测所需的仓库 / ACL / 令牌 / 制品。
  启动后 stdout 打印一行 JSON 握手信息（地址、令牌、观测端点），供 k6 与包装脚本使用。

参数：
`)
		flag.PrintDefaults()
	}
	flag.Parse()
	return opts
}

// loopbackListenAddress 限制测试专用服务只暴露在本机，且不依赖主机名的 DNS 结果。
func loopbackListenAddress(addr string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("解析压测监听地址：%w", err)
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Unmap().IsLoopback() {
		return "", errors.New("压测装置仅允许监听本机回环地址")
	}
	return net.JoinHostPort(ip.String(), port), nil
}

// prepareDataDir 准备数据目录：未指定时在系统临时目录下新建一个，并在退出时清理。
// 返回的清理函数只删除由本进程创建的目录：调用方显式传入的 -data-dir 一律保留。
func prepareDataDir(opts options) (string, func(), error) {
	if opts.dataDir != "" {
		if err := os.MkdirAll(opts.dataDir, 0o700); err != nil {
			return "", func() {}, fmt.Errorf("创建数据目录：%w", err)
		}
		return opts.dataDir, func() {}, nil
	}
	dir, err := os.MkdirTemp("", "jianart-loadharness-")
	if err != nil {
		return "", func() {}, fmt.Errorf("创建临时数据目录：%w", err)
	}
	if opts.keepData {
		log.Printf("临时数据目录已保留（-keep-data）：%s", dir)
		return dir, func() {}, nil
	}
	return dir, func() {
		if removeErr := os.RemoveAll(dir); removeErr != nil {
			log.Printf("清理临时数据目录失败：%v", removeErr)
		}
	}, nil
}

// handshake 是启动后打印到 stdout 的单行 JSON：包装脚本据此获得地址、令牌与观测端点。
type handshake struct {
	Harness     string   `json:"harness"`
	RunID       string   `json:"runId"`
	BaseURL     string   `json:"baseUrl"`
	MetricsURL  string   `json:"metricsUrl"`
	StatsURL    string   `json:"statsUrl"`
	ShutdownURL string   `json:"shutdownUrl"`
	ReadyURL    string   `json:"readyUrl"`
	UpstreamURL string   `json:"upstreamUrl"`
	Token       string   `json:"token"`
	DataDir     string   `json:"dataDir"`
	Seed        seedInfo `json:"seed"`
	// Build 是构建来源标识（-ldflags 注入的 git commit / 分支 / dirty），
	// 供包装脚本核对「报告的数字对应哪份源码」。
	Build buildInfo `json:"build"`
	PID   int       `json:"pid"`
}

// printHandshake 把握手信息以单行 JSON 写到 stdout。
// 这是与包装脚本的机器可读契约，不是调试输出：stdout 仅此一行，日志一律走 stderr。
func printHandshake(h handshake) {
	encoded, err := json.Marshal(h)
	if err != nil {
		log.Printf("编码握手信息失败：%v", err)
		return
	}
	fmt.Println(string(encoded))
}

// cacheResultString 归一化缓存结果上下文值，与 cmd/jianartifact 的同名助手同口径。
func cacheResultString(value any) string {
	result, _ := value.(string)
	if result == "hit" || result == "miss" {
		return result
	}
	return ""
}

// seedInfo 记录进程内播种的结果，随握手行与自检端点一起对外暴露。
type seedInfo struct {
	Username     string `json:"username"`
	Hosted       string `json:"hosted"`
	Proxy        string `json:"proxy"`
	Group        string `json:"group"`
	Repositories int    `json:"repositories"`
	SmallObjects int    `json:"smallObjects"`
	SmallBytes   int64  `json:"smallBytes"`
	BigPath      string `json:"bigPath"`
	BigBytes     int64  `json:"bigBytes"`
}

// seedDeps 汇集播种所需的服务与参数。
type seedDeps struct {
	users  *domain.UserService
	tokens *domain.TokenService
	repos  *domain.RepositoryService
	acls   *repository.AclRepo
	assets *domain.AssetService
	stub   *stubUpstream
	opts   options
}

// seedLoadData 在进程内直接播种压测所需的账号、令牌、三种 Raw 仓库、ACL 与预制制品，
// 返回播种摘要与令牌明文。
//
// 不走管理 API：本 harness 度量的是数据面吞吐与延迟，建仓流程不在测量范围内，
// 直接播种比串一遍 REST 更确定、也让场景启动更快。
func seedLoadData(deps seedDeps) (seedInfo, string, error) {
	// 口令用随机值且**不打印、不落盘**：harness 只需要令牌，口令本身没有任何用途。
	password := randomHex(16)
	user, err := deps.users.Create(loadUsername, password, "user")
	if err != nil {
		return seedInfo{}, "", fmt.Errorf("播种账号：%w", err)
	}
	token, _, err := deps.tokens.Create(user.ID, "load-harness")
	if err != nil {
		return seedInfo{}, "", fmt.Errorf("签发压测令牌：%w", err)
	}

	hosted, err := deps.repos.Create(hostedRepoName, "raw", "hosted", "private", "压测：Raw hosted 读写", repository.RepositoryConfig{})
	if err != nil {
		return seedInfo{}, "", fmt.Errorf("播种 hosted 仓库：%w", err)
	}
	proxy, err := deps.repos.Create(proxyRepoName, "raw", "proxy", "private", "压测：Raw proxy 冷回源与热命中",
		repository.RepositoryConfig{RemoteURL: deps.stub.url()})
	if err != nil {
		return seedInfo{}, "", fmt.Errorf("播种 proxy 仓库：%w", err)
	}
	group, err := deps.repos.Create(groupRepoName, "raw", "group", "private", "压测：Raw group 聚合读",
		repository.RepositoryConfig{Members: []string{hostedRepoName, proxyRepoName}})
	if err != nil {
		return seedInfo{}, "", fmt.Errorf("播种 group 仓库：%w", err)
	}

	// 该账号是普通用户（非全局管理员）：一次 ACL 判定因此真实走库，
	// 与生产热路径同口径；授权动作取 admin 一档即蕴含读 / 写 / 发布 / 删除。
	for _, repo := range []*repository.Repository{hosted, proxy, group} {
		entries := []repository.Acl{{SubjectID: user.ID, SubjectType: repository.SubjectTypeUser, Action: repository.ActionAdmin}}
		if err := deps.acls.Replace(repo.ID, entries); err != nil {
			return seedInfo{}, "", fmt.Errorf("播种仓库 %s 的 ACL：%w", repo.Name, err)
		}
	}

	// 小文件池：小文件并发混合读写场景的读侧数据源。
	for i := range deps.opts.smallObjects {
		if err := putDeterministic(deps.assets, hostedRepoName, smallObjectPath(i), deps.opts.smallBytes, int64(i)+1); err != nil {
			return seedInfo{}, "", err
		}
	}
	// 大文件：下载侧数据源（与上传侧同路径写入会互相覆盖，故上传场景另用独立路径）。
	if err := putDeterministic(deps.assets, hostedRepoName, bigObjectPath, deps.opts.bigBytes, 97); err != nil {
		return seedInfo{}, "", err
	}

	info := seedInfo{
		Username:     user.Username,
		Hosted:       hosted.Name,
		Proxy:        proxy.Name,
		Group:        group.Name,
		Repositories: 3,
		SmallObjects: deps.opts.smallObjects,
		SmallBytes:   deps.opts.smallBytes,
		BigPath:      bigObjectPath,
		BigBytes:     deps.opts.bigBytes,
	}
	return info, token, nil
}

// 预置制品的路径约定：与 k6 脚本共享（见 scripts/load/lib.js）。
const (
	bigObjectPath = "big/seed.bin"
)

// smallObjectPath 返回第 i 件小文件的制品路径。
func smallObjectPath(i int) string {
	return fmt.Sprintf("small/%04d.bin", i)
}

// putDeterministic 把 size 字节的确定性内容写入指定 hosted 仓库路径。
// 内容由 patternReader 现场生成，不预分配整份内存：大文件播种同样保持流式。
func putDeterministic(assets *domain.AssetService, repo, path string, size, seed int64) error {
	_, err := assets.Put(repo, path, io.LimitReader(&patternReader{seed: seed}, size), "application/octet-stream")
	if err != nil {
		return fmt.Errorf("播种制品 %s/%s：%w", repo, path, err)
	}
	return nil
}

// patternReader 生成按位置确定的伪随机字节流：同一 (seed, 偏移) 恒得同一字节。
// 它不保存任何状态数据，因此大文件播种与校验都不需要把内容整体读进内存。
type patternReader struct {
	seed   int64
	offset int64
}

func (r *patternReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte((r.offset+int64(i)*7+r.seed*31)%251) + 1
	}
	r.offset += int64(len(p))
	return len(p), nil
}

// randomHex 生成 n 字节随机数的十六进制串（用于运行标识与一次性口令）。
func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		// 随机源不可用时退回时间戳：仅影响标识唯一性与一次性口令的强度，
		// 而两者都只存在于本次临时进程内，不值得因此让 harness 启动失败。
		return fmt.Sprintf("%016x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
