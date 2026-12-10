// Package api 是 HTTP 边界层：实现契约（api/openapi.yaml）生成的 ServerInterface，
// 编排 domain 服务，并复用 auth 中间件解析出的主体做认证 / 鉴权判定。
//
// 分层（见 internal/doc.go）：api -> domain, auth。api 不直连 repository / persistence。
package api

import (
	"context"
	"crypto/sha256"
	"errors"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/metrics"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
	"github.com/wcpe/jianartifact/apps/server/internal/scheduler"
	"github.com/wcpe/jianartifact/apps/server/internal/upstream"
)

// Deps 汇集 Handlers 的依赖。健康 / 就绪端点仅用 Version 与 Checks，
// 管理端点用各 domain 服务；Migration 供 /status 报告迁移版本。
type Deps struct {
	Version   string
	Checks    []func() error
	Migration func() (string, error)
	// InstanceUpgraded 报告实例是否升级而来（迁移批次时间跨度判定），供 /status
	// 告诉升级向导「无本地基线」该静默还是该弹引导；nil 时按未升级处理。
	InstanceUpgraded           func() (bool, error)
	Auth                       *domain.AuthService
	Mfa                        *domain.SecurityMfaService      // 强认证（nil = 未装配，MFA 端点返回 503）
	Incident                   *domain.SecurityIncidentService // 事故处置（nil = 未装配）
	Finding                    *domain.SecurityFindingService  // 規則検出投影（nil = 未装配）
	Users                      *domain.UserService
	Tokens                     *domain.TokenService
	Repos                      *domain.RepositoryService
	Assets                     *domain.AssetService // 制品批量删除
	Migrations                 *domain.MigrationService
	Settings                   *domain.SettingService
	MihomoBinAPIEnabled        bool                               // 部署期授权：是否允许经设置 API 写入 mihomo 路径（JIAN_MIHOMO_BIN_API）
	AuditLogs                  *repository.AuditLogRepo           // 审计日志
	AuditObservability         *repository.AuditObservabilityRepo // 统一审计读模型
	SecurityAuditQuery         *SecurityAuditQuery                // 安全事件查询与采集健康
	Admission                  *domain.AdmissionService
	AdmissionPrincipal         func(*http.Request) (*auth.Principal, error)
	OperationsObservability    *repository.OperationsObservabilityRepo // 当前节点业务与主机读模型
	OperationsAlerts           *repository.OperationsAlertRepo         // v0.8.0：运维告警去重持久化
	AssetDownloads             *repository.AssetDownloadRepo           // 制品下载计量明细（tree 计数列）
	Pinned                     *repository.PinnedRepoRepo              // 置顶仓库（用户级 + 全局兜底，迁移 0043）
	AuditAttentionKey          []byte                                  // 关注标识签名密钥（由启动密钥派生）
	AuditSourceNode            string                                  // 本节点审计标识
	ClusterTokenSet            bool                                    // 同步令牌是否已配置（不暴露明文）
	PublicURL                  string                                  // 对外基础 URL（CDN 域名，隐藏源站 IP）
	EnabledFormats             []string                                // 启动时启用的格式清单
	PublishPolicies            *domain.PublishPolicyService            // 发布账号策略管理
	UserGroups                 *domain.UserGroupService                // 用户组管理的授权载体
	OnUpstreamTimeoutChange    func(time.Duration)                     // 回源超时设置变更回调（wiring 注入 upstream.Client.SetTimeout；nil 不触发）
	OnGroupMemberTimeoutChange func(time.Duration)                     // group 成员确认预算变更回调（wiring 注入 AssetService.SetGroupMemberTimeout；nil 不触发）
	OnNegativeCacheTTLChange   func(time.Duration)                     // 负缓存 TTL 变更回调（wiring 注入 AssetService.SetNegativeCacheTTL；nil 不触发）
	OnRuntimePolicyChange      func(key string, d time.Duration)       // 时长类运行期策略变更回调（wiring 按 key 分发到调度器或对应服务；nil 不触发）
	OnTrashCapacityChange      func(maxBytes int64)                    // 回收站容量上限变更回调（wiring 注入 CleanupService.SetTrashCapacity；nil 不触发）
	Backups                    *domain.BackupService                   // 节点备份包生成与登记
	BackupLinkKey              []byte                                  // 备份下载令牌签名密钥（由启动密钥派生）
	BackupDrill                *domain.BackupDrillService              // 恢复演练与可查报告
	Freeze                     *domain.FreezeController                // 运行时写入冻结窗口
	BackupImports              *domain.BackupImportService             // 导入记录与 URL 拉取
	BackupUploads              *domain.BackupUploadService             // 分片上传（Web 第三通道）
	BackupAdopt                *domain.BackupAdoptService              // 未管理备份包的扫描与导入
	Metrics                    *metrics.Exposition                     // Prometheus 指标导出（/metrics；nil 时该端点返回 503）
	OIDC                       *OIDCDeps                               // OIDC 登录端点依赖（nil = 未启用，端点返回 404）
	LDAPAuth                   LDAPAuthenticator                       // LDAP 目录侧校验（nil = 未启用，登录不回退目录）
	MaintenanceJobs            MaintenanceJobController                // 维护作业清单与手动触发（nil 时端点返回 503）
	Restart                    RestartController                       // 一键重启（nil 时端点返回 503）
	SearchIndex                SearchIndexController                   // 搜索索引回填状态与全量重建（nil 时端点返回 503）
	StorageHealth              StorageHealthController                 // 存储体检快照（只读，nil 时端点返回 503）
	Cleanup                    CleanupController                       // 定向清理（预览 / 执行，nil 时端点返回 503）
	CleanTasks                 CleanTaskController                     // 清理任务队列只读查询
	Trash                      TrashController                         // 回收站（恢复 / 彻底删除 / 清空）
	UpstreamHealth             *repository.UpstreamHealthRepo          // 上游健康历史读写（nil 时端点返回 503）
	OutboundProxies            *domain.OutboundProxyService            // 全局出站代理池（nil 时端点返回 503）
	UpstreamClient             *upstream.Client                        // 回源客户端（供出站代理连通性测试复用）
	// OutboundStats 提供受管 mihomo 的实时指标（流量 / 连接数）。
	// 单独一个面向接口，而不是直接依赖 OutboundProxies：接口层只需要「读统计」这一个能力，
	// 依赖具体 service 会把它的全部方法（含写操作）暴露给 handler 包。
	OutboundStats OutboundStatsController
	// MihomoTraffic 是流量分钟采样的只读仓储，供趋势端点使用（nil 时端点返回 503）。
	MihomoTraffic *repository.MihomoTrafficRepo
}

// OutboundStatsController 是接口层对「读受管 mihomo 实时指标」的最小依赖。
// ok=false 表示本次读不到指标：该代理不是 mihomo 类型，或读取本身失败。
// 调用方需要用 IsMihomo 区分这两种情况才能给出正确的失败原因。
type OutboundStatsController interface {
	Stats(ctx context.Context, proxyID int64) (domain.MihomoStatsView, bool)
	// IsMihomo 报告该代理是否为 mihomo 类型（用于区分「类型不支持」与「读取失败」）。
	IsMihomo(proxyID int64) bool
	// HasProxy 报告该代理是否存在（不看启用状态），使「不存在」不被说成
	// 「该类型不提供统计」。error 非 nil 表示查询失败，调用方应回 500 而不是 404。
	HasProxy(proxyID int64) (bool, error)
}

// RestartController 是接口层对一键重启能力的最小依赖：同步预检、延迟触发重启动作。
// 与 MaintenanceJobController 同一抽象风格——刻意不依赖 *domain.RestartService 具体类型，
// 使接口层可以脱离真实的自替换执行验证鉴权、状态码与"响应先于动作"的顺序。
type RestartController interface {
	// Command 返回**手工重启**的等效命令串（不预检，任何情况下都非空）。
	// 它不是本进程将要执行的命令——自动重启走进程自替换，不执行任何外部命令。
	Command() string
	// Scope 返回配置的作用域（system / systemd-user / docker），供契约回显。
	Scope() string
	// Probe 同步预检能否自替换（平台支持 / argv[0] 可执行 / 触发点已接线）；
	// 判据不满足是正常业务结果，不返回 error。
	Probe() domain.RestartPlan
	// RestartAfter 在 delay 之后后台触发重启动作并立即返回（不阻塞调用方）。
	// 传回 Probe 的结论而不是让它重新判一次：响应里说的与后台做的不再同源就会脱节（见 domain.RestartPlan）。
	RestartAfter(plan domain.RestartPlan, delay time.Duration)
}

// MaintenanceJobController 是接口层对维护作业调度器的最小依赖：只读状态 + 按名触发一次。
// 刻意不依赖 *scheduler.Scheduler 具体类型，测试可注入桩（与 LDAPAuthenticator 同一抽象风格）。
type MaintenanceJobController interface {
	// Status 返回全部已注册作业的状态快照（只读、可并发调用）。
	Status() []scheduler.JobStatus
	// Run 按名触发一次执行并立即返回；名称未注册返回 scheduler.ErrJobNotFound，
	// 作业正在运行返回 scheduler.ErrJobRunning。
	Run(name string) error
}

// SearchIndexController 是接口层对索引回填服务的最小依赖：只读状态快照 + 受理一次重建。
// 与 MaintenanceJobController 同一抽象风格：测试可注入桩，从而确定性地覆盖
// 「运行中重复触发 409」这类并发语义，不必依赖真实回填的时序。
type SearchIndexController interface {
	// Status 返回回填状态快照（只读、可并发调用）。
	Status() (domain.SearchIndexStatus, error)
	// Rebuild 受理一次全量重建并立即返回；已有任务在跑时返回 domain.ErrSearchIndexRunning。
	Rebuild() error
}

// LDAPAuthenticator 是 LDAP 目录侧校验能力（由 auth.LDAPVerifier 适配；测试可替换）。
type LDAPAuthenticator func(ctx context.Context, username, password string) (auth.ExternalUser, error)

// Handlers 实现 ServerInterface 的全部端点。
type Handlers struct {
	version   string
	checks    []func() error
	migration func() (string, error)
	// instanceUpgraded 报告实例是否升级而来（迁移批次时间跨度判定），
	// 供升级向导区分「首次运行静默记基线」与「真升级应弹引导」。
	instanceUpgraded           func() (bool, error)
	auth                       *domain.AuthService
	mfa                        *domain.SecurityMfaService
	incident                   *domain.SecurityIncidentService
	finding                    *domain.SecurityFindingService
	users                      *domain.UserService
	tokens                     *domain.TokenService
	repos                      *domain.RepositoryService
	assets                     *domain.AssetService
	migrations                 *domain.MigrationService
	settings                   *domain.SettingService
	auditLogs                  *repository.AuditLogRepo // 审计日志
	auditObservability         *repository.AuditObservabilityRepo
	securityAuditQuery         *SecurityAuditQuery
	admission                  *domain.AdmissionService
	admissionPrincipal         func(*http.Request) (*auth.Principal, error)
	operationsObservability    *repository.OperationsObservabilityRepo
	operationsAlertStore       *repository.OperationsAlertRepo
	assetDownloads             *repository.AssetDownloadRepo // 制品下载计量明细（tree 计数列）
	pinned                     *repository.PinnedRepoRepo    // 置顶仓库（用户级 + 全局兜底）
	auditAttentionKey          []byte
	auditSourceNode            string // 本节点审计标识
	clusterTokenSet            bool
	publicURL                  string                       // 对外基础 URL（CDN 域名）
	enabledFormats             []string                     // 启动时启用的格式清单
	publishPolicies            *domain.PublishPolicyService // 发布账号策略管理
	userGroups                 *domain.UserGroupService     // 用户组（授权主体之一）的 CRUD 与成员维护
	onUpstreamTimeoutChange    func(time.Duration)          // 回源超时设置变更回调
	onGroupMemberTimeoutChange func(time.Duration)          // group 成员确认预算变更回调
	onNegativeCacheTTLChange   func(time.Duration)          // 负缓存 TTL 变更回调
	// onRuntimePolicyChange 在「时长类」运行期策略保存后触发，key 是设置键。
	//
	// 为什么用 key 分发而不是给 8 个字段各配一个回调：key → 目标（调度器作业名、
	// 具体服务）的映射是**装配知识**，只有 wiring 同时看得到调度器与各服务。
	// 若在 api 层写死"blob_gc_interval 对应 blob-gc 作业"，等于把装配关系搬进 HTTP 层，
	// 作业改名时会静默失配（SetInterval 对未知作业名只返回 false，不报错）。
	onRuntimePolicyChange func(key string, d time.Duration)
	// onTrashCapacityChange 在回收站容量上限变更后触发（0 = 不限制）。
	// 单独一个回调而不是塞进上面那个：本项量纲是字节而非时长，混用会把
	// "2147483648 纳秒"这种单位错配变成静默的行为错误。
	onTrashCapacityChange func(maxBytes int64)
	backups               *domain.BackupService          // 节点备份包
	backupLinks           *domain.BackupLinkSigner       // 下载令牌签名
	backupDrill           *domain.BackupDrillService     // 恢复演练与校验报告
	freeze                *domain.FreezeController       // 运行时写入冻结
	backupImports         *domain.BackupImportService    // 导入记录与 URL 拉取
	backupUploads         *domain.BackupUploadService    // 分片上传（Web 第三通道）
	backupAdopt           *domain.BackupAdoptService     // 未管理备份包的扫描与导入
	metrics               *metrics.Exposition            // Prometheus 指标导出
	oidc                  *OIDCDeps                      // OIDC 登录端点依赖（nil = 未启用）
	ldapAuth              LDAPAuthenticator              // LDAP 目录侧校验（nil = 未启用）
	maintenanceJobs       MaintenanceJobController       // 维护作业清单与手动触发
	restart               RestartController              // 一键重启（nil = 未装配）
	searchIndex           SearchIndexController          // 搜索索引回填状态与全量重建
	storageHealth         StorageHealthController        // 存储体检（只读，nil = 未装配）
	cleanup               CleanupController              // 定向清理
	cleanTasks            CleanTaskController            // 清理任务队列
	trash                 TrashController                // 回收站
	upstreamHealth        *repository.UpstreamHealthRepo // 上游健康历史
	outboundProxies       *domain.OutboundProxyService   // 全局出站代理池
	upstreamClient        *upstream.Client               // 回源客户端
	outboundStats         OutboundStatsController        // 受管 mihomo 实时指标
	mihomoTraffic         *repository.MihomoTrafficRepo  // mihomo 流量分钟采样
	mihomoBinAPIEnabled   bool                           // 部署期授权：API 写入 mihomo 路径是否开放
}

// StorageHealthController 提供存储体检快照（只读，不做任何清理）。
//
// 与 SearchIndexController 同一抽象风格：不依赖具体领域类型，便于测试注入桩。
type StorageHealthController interface {
	Snapshot() (domain.StorageHealth, error)
}

// NewHandlers 构造 Handlers。
func NewHandlers(d Deps) *Handlers {
	return &Handlers{
		version:                    d.Version,
		checks:                     d.Checks,
		migration:                  d.Migration,
		instanceUpgraded:           d.InstanceUpgraded,
		auth:                       d.Auth,
		mfa:                        d.Mfa,
		incident:                   d.Incident,
		finding:                    d.Finding,
		users:                      d.Users,
		tokens:                     d.Tokens,
		repos:                      d.Repos,
		assets:                     d.Assets,
		migrations:                 d.Migrations,
		settings:                   d.Settings,
		mihomoBinAPIEnabled:        d.MihomoBinAPIEnabled,
		auditLogs:                  d.AuditLogs,
		auditObservability:         d.AuditObservability,
		securityAuditQuery:         d.SecurityAuditQuery,
		admission:                  d.Admission,
		admissionPrincipal:         d.AdmissionPrincipal,
		operationsObservability:    d.OperationsObservability,
		operationsAlertStore:       d.OperationsAlerts,
		assetDownloads:             d.AssetDownloads,
		pinned:                     d.Pinned,
		auditAttentionKey:          auditAttentionKey(d.AuditAttentionKey, d.AuditSourceNode),
		auditSourceNode:            d.AuditSourceNode,
		clusterTokenSet:            d.ClusterTokenSet,
		publicURL:                  d.PublicURL,
		enabledFormats:             append([]string(nil), d.EnabledFormats...),
		publishPolicies:            d.PublishPolicies,
		userGroups:                 d.UserGroups,
		onUpstreamTimeoutChange:    d.OnUpstreamTimeoutChange,
		onGroupMemberTimeoutChange: d.OnGroupMemberTimeoutChange,
		onNegativeCacheTTLChange:   d.OnNegativeCacheTTLChange,
		onRuntimePolicyChange:      d.OnRuntimePolicyChange,
		onTrashCapacityChange:      d.OnTrashCapacityChange,
		backups:                    d.Backups,
		backupLinks:                domain.NewBackupLinkSigner(d.BackupLinkKey),
		backupDrill:                d.BackupDrill, // 恢复演练
		freeze:                     d.Freeze,
		backupImports:              d.BackupImports,
		backupUploads:              d.BackupUploads,
		backupAdopt:                d.BackupAdopt,
		metrics:                    d.Metrics,
		oidc:                       d.OIDC,
		ldapAuth:                   d.LDAPAuth,
		maintenanceJobs:            d.MaintenanceJobs,
		restart:                    d.Restart,
		searchIndex:                d.SearchIndex,
		storageHealth:              d.StorageHealth,
		cleanup:                    d.Cleanup,
		cleanTasks:                 d.CleanTasks,
		trash:                      d.Trash,
		upstreamHealth:             d.UpstreamHealth,
		outboundProxies:            d.OutboundProxies,
		upstreamClient:             d.UpstreamClient,
		outboundStats:              d.OutboundStats,
		mihomoTraffic:              d.MihomoTraffic,
	}
}

func auditAttentionKey(key []byte, sourceNode string) []byte {
	if len(key) > 0 {
		sum := sha256.Sum256(append(append([]byte(nil), key...), []byte("jianartifact/audit-attention/v1")...))
		return sum[:]
	}
	sum := sha256.Sum256([]byte("test-only/audit-attention/" + sourceNode))
	return sum[:]
}

// 编译期断言：Handlers 满足契约生成的接口。
var _ ServerInterface = (*Handlers)(nil)

// versionFor 按认证状态返回版本号：匿名请求脱敏为空串，
// 避免向公网暴露精确版本信息（降低已知漏洞被针对性利用的侦察价值）。
func (h *Handlers) versionFor(c *gin.Context) string {
	if _, ok := auth.PrincipalFrom(c); ok {
		return h.version
	}
	return ""
}

// GetMetrics 指标导出：Prometheus 文本暴露格式；匿名可见且不输出
// 版本等指纹信息（与 /healthz、/readyz、/api/v1/status 的脱敏口径一致）。
func (h *Handlers) GetMetrics(c *gin.Context) {
	if h.metrics == nil {
		// 未接线时明确不可用；AbortWithStatus 立即落地状态码，避免空 200。
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	c.Header("Content-Type", metrics.ContentType)
	c.Status(http.StatusOK)
	h.metrics.WritePrometheus(c.Writer)
}

// GetHealthz 存活探针：进程存活即 200；版本号仅对已认证请求返回。
func (h *Handlers) GetHealthz(c *gin.Context) {
	c.JSON(http.StatusOK, HealthStatus{Status: HealthStatusStatusOk, Version: h.versionFor(c)})
}

// GetReadyz 就绪探针：全部就绪自检通过才 200，任一未过返回 503；版本号仅对已认证请求返回。
func (h *Handlers) GetReadyz(c *gin.Context) {
	if !h.ready() {
		c.JSON(http.StatusServiceUnavailable, HealthStatus{Status: HealthStatusStatusUnavailable, Version: h.versionFor(c)})
		return
	}
	c.JSON(http.StatusOK, HealthStatus{Status: HealthStatusStatusOk, Version: h.versionFor(c)})
}

// GetStatus 运行时状态：就绪、初始化标志、用户数与自举许可匿名可见（前端自举引导依赖），
// 版本与迁移版本仅对已认证请求返回（匿名脱敏为空串）。
func (h *Handlers) GetStatus(c *gin.Context) {
	count := 0
	if h.users != nil {
		if n, err := h.users.Count(); err == nil {
			count = n
		}
	}
	info := StatusInfo{
		Ready:       h.ready(),
		Initialized: count > 0,
		UserCount:   count,
		// 复制退役：不再有 standby，自举只取决于是否已有用户。
		BootstrapAllowed: count == 0,
		// 前端据 oidcEnabled 决定是否展示 OIDC 登录入口。
		OidcEnabled: h.oidc != nil,
	}
	if _, ok := auth.PrincipalFrom(c); ok {
		info.Version = h.version
		if h.migration != nil {
			if v, err := h.migration(); err == nil {
				info.MigrationVersion = v
			}
		}
		if h.instanceUpgraded != nil {
			if up, err := h.instanceUpgraded(); err == nil {
				info.Upgraded = &up
			}
		}
	}
	c.JSON(http.StatusOK, info)
}

// GetEnabledFormats 返回本进程启动时启用的协议格式，仅管理员可见。
func (h *Handlers) GetEnabledFormats(c *gin.Context) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	items := make([]EnabledFormatsFormats, len(h.enabledFormats))
	for i, name := range h.enabledFormats {
		items[i] = EnabledFormatsFormats(name)
	}
	c.JSON(http.StatusOK, EnabledFormats{Formats: items})
}

// ready 判断全部就绪自检是否通过。
func (h *Handlers) ready() bool {
	for _, check := range h.checks {
		if check == nil {
			continue
		}
		if err := check(); err != nil {
			return false
		}
	}
	return true
}

// requirePrincipal 取出已认证主体；缺失则写 401 并返回 false。
func requirePrincipal(c *gin.Context) (*auth.Principal, bool) {
	p, ok := auth.PrincipalFrom(c)
	if !ok {
		auth.WriteError(c, http.StatusUnauthorized, "unauthenticated", "未认证或凭据无效")
		return nil, false
	}
	if p.WebLoginDisabled {
		auth.WriteError(c, http.StatusForbidden, "web_login_disabled", "该账号已禁止登录管理端")
		return nil, false
	}
	// 受限机器凭据只承载协议动作，不能进入管理面；未限用途旧凭据保留过渡兼容。
	if p.Kind == auth.KindToken && p.TokenPurpose != auth.TokenPurposeLegacy {
		auth.WriteError(c, http.StatusForbidden, "credential_channel_denied", "机器凭据不允许访问管理接口")
		return nil, false
	}
	return p, true
}

// requireAdmin 取出主体并要求管理员角色；未认证 401、非管理员 403。
func requireAdmin(c *gin.Context) (*auth.Principal, bool) {
	p, ok := requirePrincipal(c)
	if !ok {
		return nil, false
	}
	if !p.IsAdmin() {
		auth.WriteError(c, http.StatusForbidden, "forbidden", "需要管理员权限")
		return nil, false
	}
	return p, true
}

// errInternalSubject 表示「无法组装鉴权主体」（查用户所属组失败）。
//
// 统一用这一个哨兵，是因为组装失败在 HTTP 层只有一个合理的处理：500 且不带
// 内部细节（组名、SQL 文本都不该出现在响应里）。各守卫处直接引用它，
// 不必各自拼一段同样的错误。
var errInternalSubject = errors.New("无法组装鉴权主体")

// subjectOf 把请求中的 principal 转成鉴权主体（含其所属用户组）。
//
// 单独抽出来是为了让「按组织造鉴权主体」这一件事只有一个写法：api 层的每个仓库
// 守卫都要这么做，而漏做一处的后果是——该端点静默退化成不含组授权的老行为，
// 即使用户所属用户组已被授权也会被拒绝，且这种拒绝在测试里很难被发现。
// p 为 nil（匿名）时得到无用户、无组的匿名主体；repos 未接线时不做数据库访问。
func (h *Handlers) subjectOf(p *auth.Principal) (repository.Subject, error) {
	var userID int64
	if p != nil {
		userID = p.UserID
	}
	if h.repos == nil {
		return repository.UserSubject(userID), nil
	}
	subject, err := h.repos.SubjectFor(userID)
	if err != nil {
		return repository.Subject{}, errInternalSubject
	}
	return subject, nil
}

// writeDomainErr 把领域错误映射为契约约定的 HTTP 状态与错误码。
func writeDomainErr(c *gin.Context, err error) {
	writeDomainErrWithOperationID(c, err, "")
}

// domainErrMessage 在错误携带了可读上下文时返回带上下文的文案，否则回落 canonical 文案。
//
// 为什么需要：错误哨兵（如 ErrConflict）本身只有一句泛化描述，真实原因在 fmt.Errorf 的
// wrapper 里。把文案写死会让「删 proxy 仓缓存制品」和「metadata 解析失败」呈现成同一句
// 与事实无关的话，排障时无从下手。
func domainErrMessage(err error, canonical string) string {
	msg := err.Error()
	if msg == "" || msg == canonical {
		return canonical
	}
	return msg
}

// writeDomainErrWithOperationID 将领域错误映射为契约约定的 HTTP 状态与错误码。
// operationID 仅用于已进入统一资产操作执行阶段的失败，其他端点保持既有错误响应形状。
func writeDomainErrWithOperationID(c *gin.Context, err error, operationID string) {
	write := func(status int, code, message string) {
		if operationID == "" {
			auth.WriteError(c, status, code, message)
			return
		}
		c.JSON(status, gin.H{
			"error":       gin.H{"code": code, "message": message},
			"operationId": operationID,
		})
	}
	switch {
	case errors.Is(err, domain.ErrSecurityAuditUnavailable):
		write(http.StatusServiceUnavailable, "security_audit_unavailable", "安全审计暂不可用")
	case errors.Is(err, domain.ErrInvalidAuthChallenge):
		write(http.StatusUnauthorized, "invalid_auth_challenge", "认证挑战无效或已失效")
	case errors.Is(err, domain.ErrAuthRateLimited):
		write(http.StatusTooManyRequests, "auth_rate_limited", "认证尝试过于频繁")
	case errors.Is(err, domain.ErrIncidentWriteLocked):
		write(http.StatusServiceUnavailable, "incident_write_locked", "实例业务写锁生效，仅安全出口可用")
	case errors.Is(err, domain.ErrIncidentRestricted):
		write(http.StatusForbidden, "incident_restricted", "目标受事故限制约束")
	case errors.Is(err, domain.ErrSecurityConfirmationStale):
		write(http.StatusConflict, "security_confirmation_stale", "确认指纹过期或与预览不一致")
	case errors.Is(err, domain.ErrSecurityIdempotencyConflict):
		write(http.StatusConflict, "security_idempotency_conflict", "幂等键已绑定不同内容")
	case errors.Is(err, domain.ErrSecurityTargetInvalid):
		write(http.StatusBadRequest, "invalid_security_target", "处置目标非法")
	case errors.Is(err, domain.ErrRecentMfaRequired):
		write(http.StatusForbidden, "recent_mfa_required", "需要近期强认证")
	case errors.Is(err, domain.ErrMfaRequired):
		write(http.StatusForbidden, "mfa_required", "需要完成强因子验证")
	case errors.Is(err, domain.ErrMfaFactorUnavailable):
		write(http.StatusServiceUnavailable, "security_state_unavailable", "强认证能力未就绪")
	case errors.Is(err, domain.ErrInvalidCredentials):
		write(http.StatusUnauthorized, "invalid_credentials", "用户名或口令错误")
	case errors.Is(err, domain.ErrAlreadyInitialized):
		write(http.StatusConflict, "already_initialized", "实例已初始化，自举关闭")
	// 必须排在 ErrConflict 之前：ErrRepositoryNotWritable 为兼容协议层判定同时满足
	// ErrConflict 与 ErrOperationUnsupported，若先命中 ErrConflict 分支，管理端点就会
	// 继续回「conflict / 资源已存在」——正是本次要修的错误结论。
	case errors.Is(err, domain.ErrRepositoryNotWritable):
		write(http.StatusConflict, "repository_not_writable", err.Error())
	case errors.Is(err, domain.ErrConflict):
		// 不能写死「资源已存在」：ErrConflict 被多种原因包装（metadata 非法、事务引擎未就绪、
		// 目标路径冲突…），写死会让调用方永远只看到一个与真实原因无关的结论。裸哨兵仍用
		// 原文案，带上下文时把上下文一并带出。
		write(http.StatusConflict, "conflict", domainErrMessage(err, "资源已存在"))
	case errors.Is(err, domain.ErrFormatDisabled):
		write(http.StatusConflict, "format_disabled", "请求的格式未启用")
	case errors.Is(err, domain.ErrLogicalDeleteRequired):
		write(http.StatusConflict, "logical_delete_required", "必须使用格式感知的逻辑删除目标")
	case errors.Is(err, domain.ErrOperationUnsupported):
		write(http.StatusConflict, "operation_unsupported", "该格式不支持此制品操作")
	case errors.Is(err, domain.ErrOperationLimit):
		write(http.StatusBadRequest, "operation_limit", "单次实际制品数不得超过 500")
	case errors.Is(err, domain.ErrNotFound):
		write(http.StatusNotFound, "not_found", "资源不存在")
	case errors.Is(err, domain.ErrCredentialScopeDenied):
		write(http.StatusBadRequest, "invalid_credential_scope", domainErrMessage(err, "机器凭据用途或作用域不允许"))
	case errors.Is(err, domain.ErrCredentialVersionConflict):
		write(http.StatusConflict, "credential_version_conflict", domainErrMessage(err, "账号或口令状态已变更"))
	// Maven 版本清理：目标版本目录下没有任何文件。这是「你要删的东西不存在」，
	// 属 404 而非 400——参数本身没错，是目标为空。
	case errors.Is(err, domain.ErrMavenVersionEmpty):
		write(http.StatusNotFound, "not_found", err.Error())
	// 批量清理未选中任何版本：请求体为空，属参数校验失败。
	// 必须在 ErrValidation 之前单独列出以获得更精确的 code，
	// 否则会落到下面 ErrValidation 分支给出一句泛化的「参数校验失败」。
	case errors.Is(err, domain.ErrMavenBatchEmpty):
		write(http.StatusBadRequest, "validation_error", redactErrorForLog(err))
	case errors.Is(err, domain.ErrValidation):
		// 校验失败的消息来自领域层，可能内嵌用户提交的配置片段：
		// 出站代理节点解析失败会经 validateAndBuildProxySecret 把 ParseMihomoConfig 的
		// YAML 库错误（%w 包装）原样带到这里，而其中可能含 password/uuid 等字段行。
		// 因此校验类分支与 500 兜底同样要过脱敏。
		write(http.StatusBadRequest, "validation_error", redactErrorForLog(err))
	case errors.Is(err, domain.ErrUpstream):
		write(http.StatusBadGateway, "upstream_error", "上游不可达或返回错误")
	case errors.Is(err, domain.ErrUpstreamTimeout):
		write(http.StatusGatewayTimeout, "upstream_timeout", "上游超时")
	case errors.Is(err, domain.ErrRestoreInProgress):
		// 并发恢复是**可重试**的正常状态，不是内部故障：等前一个跑完或稍后再点即可。
		write(http.StatusConflict, "import_in_progress", err.Error())
	case errors.Is(err, domain.ErrRestoreBaseMissing):
		// 差包缺基线：运维可处置（先导入基线包），不该伪装成内部错误。
		write(http.StatusConflict, "base_missing", err.Error())
	case errors.Is(err, domain.ErrRestorePackageNotDone):
		write(http.StatusConflict, "package_not_ready", err.Error())
	case errors.Is(err, context.Canceled):
		// 客户端已断开（浏览器关页、curl Ctrl-C、反向代理掐断）：请求上下文被取消，
		// 下游查询随之失败。这**不是服务端故障**，但也不属于任何一种可回给调用方的结果。
		//
		// 因此这里什么都不写：既不落响应体，也不进下面的兜底分支记「内部错误」日志。
		//   - 写响应体没意义——连接已断，写进去的内容没有任何人会读到；
		//   - 记「内部错误」更糟——客户端的每一次断开都会留下一条假警报，比超时噪音更难
		//     从日志里捞真正的故障。取消是**正常**的请求生命周期终点。
		//
		// 必须排在 ErrSearchTimeout 之前：deadline 耗尽才该是 504 search_timeout，
		// 而客户端主动取消（context.Canceled）与预算超时（context.DeadlineExceeded）
		// 是两件事，领域层只把后者归一为 ErrSearchTimeout，前者原样返回。
		//
		// Abort 只是阻止后续 handler/中间件继续写，真正生效的是「不调用任何写响应的
		// 方法」：gin 不会自动补写状态码，net/http 在连接已断时丢弃这次响应。
		c.Abort()
		return
	case errors.Is(err, domain.ErrSearchTimeout):
		// 本地查询超出预算：不复用 upstream_timeout——那个表示「上游不畅」，
		// 复用会让用户与运维分不清该查上游还是该缩小检索范围 / 查索引。
		write(http.StatusGatewayTimeout, "search_timeout", "搜索超时，请缩小检索范围后重试")
	default:
		// 兜底：**只有管理员**能看到原始错误文本。
		//
		// 早先这里对所有调用方都只返回「内部错误」，把真实原因（归档损坏、manifest 非法、
		// 磁盘权限、暂存目录写失败…）全部吞掉，用户看到的就是一句套话，日志里也可能没有
		// 对应记录——"查不出原因"正是这么来的。故管理面保留原始文本，便于自助排查。
		//
		// 但本函数并非只服务于管理端点：/api/v1/search、/api/v1/search/suggest、
		// /api/v1/public/repositories、/api/v1/repositories 都是可选鉴权、**匿名可达**的，
		// 它们的失败路径同样落在这个兜底分支（例如仓库列表的批量 ACL 查询失败）。
		// 若不加区分地回显，驱动原文（库名、表名、SQL 片段）就泄漏给了匿名用户——
		// 这是可达的对外信息泄漏路径，不是理论风险。
		//
		// 因此：原始错误一律先写服务端日志（中文前缀），响应体只对管理员附带细节，
		// 其余主体（含匿名）得到固定文案。日志带上请求方法与路径，否则一句
		// 「内部错误：…」在日志里无法定位到端点。
		//
		// 日志文本必须经 redactErrorForLog 脱敏：错误来自本系统的领域逻辑与驱动，
		// 而其中**确有可能**夹带凭据——出站代理的节点解析错误、上游 URL 解析错误
		// 都会把含 userinfo 的地址或节点字段带进 err（如 `password: hunter2`）。
		// 日志会落到 stdout / journald / 容器日志，属于会长期留存的位置。
		var method, path string
		if c.Request != nil {
			method, path = c.Request.Method, c.Request.URL.Path
		}
		log.Printf("内部错误：%s（%s %s）", redactErrorForLog(err), method, path)
		if p, ok := auth.PrincipalFrom(c); ok && p != nil && p.IsAdmin() {
			write(http.StatusInternalServerError, "internal_error", "内部错误："+redactErrorForLog(err))
			return
		}
		write(http.StatusInternalServerError, "internal_error", "内部错误")
	}
}

// credentialHeaderPattern 匹配 `Authorization: Bearer <token>` / `Basic <b64>` 这类
// 「键 + 认证方案 + 令牌」三段式。必须单独处理：通用键值正则会在空格处截断，
// 只抹掉 scheme 而把真正的令牌留下——那等于没脱敏。
var credentialHeaderPattern = regexp.MustCompile(
	`(?i)\b(authorization|proxy-authorization)\b\s*[:=]\s*(basic|bearer|digest|token)?\s*[^\s,;}\]]+`,
)

// credentialLikePattern 匹配错误文本里「键: 值」形式的凭据字段。
//
// 覆盖本系统会出现的几种写法：YAML 的 `password: xxx`、JSON 的 `"password":"xxx"`，
// 以及常见的下划线参数名（access_token / api_key / refresh_token 等）。
// 注意不能只写 `\btoken\b`：下划线属于单词字符，`access_token=` 里 token 前面是 `_`，
// 单词边界不成立，那些值会原样漏进日志。故参数名用 `\w*` 前缀匹配。
var credentialLikePattern = regexp.MustCompile(
	`(?i)("?)\b(\w*(?:password|passwd|pwd|secret|token|key|signature|sig|uuid|pbk|auth)\w*)("?)\s*[:=]\s*("[^"]*"|'[^']*'|[^\s&,;}\]]+)`,
)

// urlUserinfoPattern 匹配 URL 里的 userinfo 段。
// 口令部分必须可选：`https://<token>@host` 这类只有令牌没有冒号的写法同样要遮蔽。
var urlUserinfoPattern = regexp.MustCompile(`://[^/\s@:]+(?::[^/\s@]+)?@`)

// redactErrorForLog 在错误文本进入日志或响应前抹掉疑似凭据。
//
// 为什么必须做：兜底分支会把 err 原文写进服务端日志与管理员响应，
// 而出站代理（节点分享链接解析、URL userinfo）与上游地址解析都可能让凭据进入 err。
// 这里做的是**保守脱敏**：宁可多抹掉一些诊断细节，也不让密钥落到日志里；
// 需要完整上下文时按端点 + 服务端其它日志定位。
// err 为 nil 时返回空串（log.Printf 的 %s 对 nil error 会 panic）。
func redactErrorForLog(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	msg = urlUserinfoPattern.ReplaceAllString(msg, "://***@")
	// 先处理三段式认证头，再处理通用键值：反过来通用正则会把
	// `Authorization: Bearer <token>` 截成 `Authorization: *** <token>`。
	msg = credentialHeaderPattern.ReplaceAllString(msg, "$1: ***")
	msg = credentialLikePattern.ReplaceAllString(msg, "$1$2$3: ***")
	return msg
}

// bindJSON 解析请求体；失败写 400 并返回 false。
func bindJSON(c *gin.Context, dst any) bool {
	if err := c.ShouldBindJSON(dst); err != nil {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "请求体格式错误")
		return false
	}
	return true
}

// pageOffset 解析分页参数，返回 (limit, offset)。默认第 1 页、每页 20，上限 100。
// 页码与每页条数都走「夹取而非报错」的口径（见 parseSearchPage / parseSearchPageSize）：
// 页码必须有上界，否则 (page-1)*pageSize 会整数溢出成负数，而 SQLite 把负 OFFSET 当 0，
// 表现为「静默返回第一页」——既不报错也不返回空页，最容易被误判成数据错乱。
func pageOffset(page, pageSize *int) (int, int) {
	p, ps := 1, 20
	if page != nil && *page > 0 {
		p = *page
	}
	if pageSize != nil && *pageSize > 0 {
		ps = *pageSize
	}
	if ps > searchPageSizeMax {
		ps = searchPageSizeMax
	}
	if p > searchPageMax {
		p = searchPageMax
	}
	return ps, (p - 1) * ps
}

// toAPIUser 把行模型转为契约 User。
func toAPIUser(u *repository.User) User {
	return User{
		Id:               u.ID,
		Username:         u.Username,
		Role:             UserRole(u.Role),
		Status:           UserStatus(u.Status),
		WebLoginDisabled: u.WebLoginDisabled,
		CreatedAt:        u.CreatedAt,
	}
}

// toAPIRepository 把行模型转为契约 Repository。stats 非 nil 时填入统计字段。
func toAPIRepository(r *repository.Repository, stats *domain.RepoStats) Repository {
	out := Repository{
		Id:         r.ID,
		Name:       r.Name,
		Format:     RepositoryFormat(r.Format),
		Type:       RepositoryType(r.Type),
		Visibility: RepositoryVisibility(r.Visibility),
		Online:     &r.Online,
		CreatedAt:  r.CreatedAt,
	}
	if r.Description != "" {
		desc := r.Description
		out.Description = &desc
	}
	if len(r.Aliases) > 0 {
		aliases := r.Aliases
		out.Aliases = &aliases
	}
	if cfg, err := r.DecodeConfig(); err == nil {
		immutable := cfg.ImmutableRelease
		out.ImmutableRelease = &immutable
		if safeRemoteURLForResponse(cfg.RemoteURL) {
			out.RemoteUrl = &cfg.RemoteURL
		}
		if cfg.CredentialRef != "" {
			out.CredentialRef = &cfg.CredentialRef
		}
		if cfg.OutboundProxyID > 0 {
			pid := cfg.OutboundProxyID
			out.OutboundProxyId = &pid
		}
		if cfg.NegativeCacheTTLSeconds != nil {
			ttl := *cfg.NegativeCacheTTLSeconds
			out.NegativeCacheTtlSeconds = &ttl
		}
		if len(cfg.Members) > 0 {
			members := cfg.Members
			out.Members = &members
		}
		// 治理字段（0 / 缺省 = 不限 / 关闭代理缓存保留）只在设了非 0 值时回显，
		// 与前端 hasQuotaLimit 的「缺省即不限」判定以及 devmock 样例的省略写法保持一致。
		if cfg.QuotaBytes > 0 {
			quotaBytes := cfg.QuotaBytes
			out.QuotaBytes = &quotaBytes
		}
		if cfg.QuotaAssets > 0 {
			quotaAssets := cfg.QuotaAssets
			out.QuotaAssets = &quotaAssets
		}
		if cfg.CacheRetentionDays > 0 {
			days := cfg.CacheRetentionDays
			out.CacheRetentionDays = &days
		}
	}
	if stats != nil {
		count := int(stats.Count)
		totalSize := stats.TotalSize
		out.ArtifactCount = &count
		out.TotalSize = &totalSize
	}
	return out
}

// safeRemoteURLForResponse 仅回显与当前 proxy 配置规则一致的上游地址。
// 遗留配置可能绕过现有校验写入，管理端不得因此暴露用户信息或查询中的秘密。
func safeRemoteURLForResponse(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.IsAbs() && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

// toRepo 把行模型转为契约 Repository，并按 MD-2 规则填充连接状态与出站代理名。
func (h *Handlers) toRepo(r *repository.Repository, stats *domain.RepoStats) Repository {
	out := toAPIRepository(r, stats)
	out.ConnectionStatus = h.connectionStatus(r)
	if out.OutboundProxyId != nil && *out.OutboundProxyId > 0 && h.outboundProxies != nil {
		// 用 NameByID 而不是 Get：Get 会扫描整张 repository 表统计绑定仓库，
		// 而这里只要一个名称（Create/Update/Rename/SetOnline 都会走到这里）。
		if name, ok := h.outboundProxies.NameByID(*out.OutboundProxyId); ok {
			out.OutboundProxyName = &name
		}
	}
	return out
}

// connectionStatus 返回仓库连接状态：assets 未注入或 hosted 仓库返回 nil。
func (h *Handlers) connectionStatus(r *repository.Repository) *ConnectionStatus {
	if h.assets == nil {
		return nil
	}
	return toAPIConnectionStatus(r, h.assets.Status(r.ID))
}

// toAPIConnectionStatus 按 MD-2 状态合并规则生成契约 ConnectionStatus：
//   - hosted 不展示连接状态（返回 nil）；
//   - online=false（离线）优先覆盖其它状态：无论内存态为何一律 OFFLINE；
//   - 仅 online=true 显示内存态连接状态（READY/AVAILABLE/AUTO_BLOCKED/HALF_OPEN/UNAVAILABLE）；
//   - group 无独立上游，online 时显示 READY（未连接）。
func toAPIConnectionStatus(r *repository.Repository, h domain.RemoteHealth) *ConnectionStatus {
	if r.Type == "hosted" {
		return nil
	}
	if !r.Online {
		return &ConnectionStatus{Status: ConnectionStatusStatus(domain.StatusOffline), Description: optionalString("已手动离线")}
	}
	switch h.Status {
	case domain.StatusAutoBlocked:
		out := &ConnectionStatus{Status: ConnectionStatusStatus(domain.StatusAutoBlocked), Description: optionalString("上游不可用，自动阻止中")}
		if !h.BlockedUntil.IsZero() {
			until := h.BlockedUntil
			out.BlockedUntil = &until
		}
		return out
	case domain.StatusHalfOpen:
		// 半开期（阻止窗口已到、正在试探上游）对业务流量同样等效封锁——
		// 每轮半开只放行一个探测请求，其余快速失败——因此对外必须呈现为阻止态。
		// 契约已新增 HALF_OPEN 枚举，故与 AUTO_BLOCKED 分开映射：展示侧据此
		// 区分「窗口内封锁」与「正在试探」，而不再把半开期误报成自动阻止。
		out := &ConnectionStatus{Status: ConnectionStatusStatus(domain.StatusHalfOpen), Description: optionalString("上游不可用，正在试探上游")}
		if !h.BlockedUntil.IsZero() {
			until := h.BlockedUntil
			out.BlockedUntil = &until
		}
		return out
	case domain.StatusUnavailable:
		return &ConnectionStatus{Status: ConnectionStatusStatus(domain.StatusUnavailable), Description: optionalString("上游不可用")}
	case domain.StatusAvailable:
		return &ConnectionStatus{Status: ConnectionStatusStatus(domain.StatusAvailable), Description: optionalString("上游可用")}
	default:
		// READY 及未知状态：尚未探测（未连接）。
		if r.Type == "group" {
			return &ConnectionStatus{Status: ConnectionStatusStatus(domain.StatusReady), Description: optionalString("尚未探测（group 无独立上游）")}
		}
		return &ConnectionStatus{Status: ConnectionStatusStatus(domain.StatusReady), Description: optionalString("尚未探测")}
	}
}

// toAPIToken 把持久 Token 投影为契约对象；names 为仓库 ID→名称，
// 缺失时回退为 ID 字符串（回显不退化成无法与签发输入对齐的裸 ID）。
func toAPIToken(t repository.Token, names map[int64]string) Token {
	out := Token{Id: t.ID, Name: t.Name, CreatedAt: t.CreatedAt}
	if t.Purpose != "" {
		purpose := TokenPurpose(t.Purpose)
		out.Purpose = &purpose
	}
	if scopes, err := auth.ParseMachineScopes(t.ScopesJSON); err == nil && len(scopes) > 0 {
		list := make([]MachineTokenScope, 0, len(scopes))
		for _, sc := range scopes {
			repoName, ok := names[sc.RepositoryID]
			if !ok {
				repoName = strconv.FormatInt(sc.RepositoryID, 10)
			}
			item := MachineTokenScope{Repository: repoName, PathPrefix: &sc.PathPrefix}
			for _, a := range sc.Actions {
				item.Actions = append(item.Actions, MachineTokenScopeActions(a))
			}
			list = append(list, item)
		}
		out.Scopes = &list
	}
	if t.ExpiresAt != nil {
		expiresAt := time.Unix(*t.ExpiresAt, 0).UTC().Format(time.RFC3339)
		out.ExpiresAt = &expiresAt
	}
	return out
}

// toAPIAsset 把 asset 行模型转为契约 AssetSummary。
func toAPIAsset(a *repository.Asset) AssetSummary {
	out := AssetSummary{
		Path:      a.Path,
		Size:      a.Size,
		Hash:      a.BlobHash,
		Sha1:      &a.Sha1,
		Md5:       &a.Md5,
		UpdatedAt: a.UpdatedAt,
	}
	if a.ContentType != "" {
		ct := a.ContentType
		out.ContentType = &ct
	}
	if a.CreatedAt != "" {
		created := a.CreatedAt
		out.CreatedAt = &created
	}
	return out
}

// toAPIUsageSnippet 把领域使用片段转为契约 UsageSnippet。
func toAPIUsageSnippet(s domain.UsageSnippet) UsageSnippet {
	out := UsageSnippet{Title: s.Title, Code: s.Code, Group: UsageSnippetGroup(s.Group), Tool: s.Tool}
	if s.Description != "" {
		d := s.Description
		out.Description = &d
	}
	return out
}

// toAPIAcl 把行模型转为契约 AclEntry。
//
// 主体类型由行的 subject_type 决定：组主体只回 subjectGroupId（subjectId 为 null），
// 用户主体只回 subjectId。两列互斥由表内 CHECK 保证，这里只负责如实回显——
// 若不加区分地把两列都填进去，前端会同时看到两个 ID 而无法判断当前条目到底授给了谁。
func toAPIAcl(a repository.Acl) AclEntry {
	out := AclEntry{Action: AclEntryAction(a.Action)}
	if a.SubjectType == repository.SubjectTypeGroup {
		groupID := a.SubjectGroupID
		out.SubjectType = ptr(AclEntrySubjectType(repository.SubjectTypeGroup))
		out.SubjectGroupId = &groupID
		return out
	}
	userID := a.SubjectID
	out.SubjectType = ptr(AclEntrySubjectType(repository.SubjectTypeUser))
	out.SubjectId = &userID
	return out
}

// ptr 取值的指针（生成模型里可选字段用指针表达，此处仅为字面量取址）。
func ptr[T any](v T) *T { return &v }

// stringValue 解引用可能为 nil 的字符串指针，返回空字符串或取值。
// 由已退役的复制应用日志处理器原定义，现保留为包级工具函数供审计/连接状态处理复用。
func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// optionalString 把空字符串映射为 nil 指针，非空则为指向该值的指针。
func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
