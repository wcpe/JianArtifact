// Package protocol 承载仓库格式的原生客户端协议适配（0.3.0 起：Raw hosted）。
//
// 分层（见 internal/doc.go）：protocol -> domain, auth。protocol 把 HTTP 语义
// （方法、路径、头、状态码）翻译为 domain 服务调用，不直接触碰持久化或 blob 存储。
// 这些端点不在 OpenAPI 契约内（面向 curl 等原生客户端），经 httpserver 的
// WithProtocolRoutes 注册在契约路由之后、静态 SPA 回退之前。
package protocol

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/contentscan"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// RawHandler 处理 Raw 格式仓库的发布 / 拉取 / 删除。
type RawHandler struct {
	assets         *domain.AssetService
	repoSvc        *domain.RepositoryService
	publish        *domain.PublishPolicyService
	quota          QuotaGuard         // 仓库级存储配额判定（nil 不判定）
	audit          AuditFunc          // 审计记录回调（main 注入；nil 不记录）
	operationAudit OperationAuditFunc // 原子制品操作的同事务审计构造器
	securityAudit  *domain.SecurityAuditService
	admission      admissionService // 私有候选准入（nil 走原直发路径）
}

// SetSecurityAudit 将实例安全审计接入使用本处理器 Put 的发布样例。
func (h *RawHandler) SetSecurityAudit(audit *domain.SecurityAuditService) { h.securityAudit = audit }

// quotaReader 在流式上传超过预留上限时立即终止读取，避免先落盘再拒绝。
type quotaReader struct {
	r     io.Reader
	left  int64
	limit int64
}

func (r *quotaReader) Read(p []byte) (int, error) {
	if r.limit > 0 && r.left <= 0 {
		var one [1]byte
		n, err := r.r.Read(one[:])
		if n > 0 || err == nil {
			return 0, domain.ErrQuotaExceeded
		}
		return 0, err
	}
	if r.limit > 0 && int64(len(p)) > r.left {
		p = p[:r.left]
	}
	n, err := r.r.Read(p)
	r.left -= int64(n)
	return n, err
}

// QuotaGuard 是仓库级存储配额判定。协议层只需要两个能力：
// 准入判定（已知长度直接给结论，长度未知返回流式读取上限）与流式早拒上报。
// 由装配层注入 *domain.RepoQuotaService；接口在此声明是为了让协议单测可注入桩。
type QuotaGuard interface {
	// Admission 判定一次发布的准入并返回流式读取上限（0 表示不限）。
	Admission(repoName, path string, size int64) (int64, error)
	// RecordStreamRejection 上报一次由限额感知读取器在流中触发的早拒。
	RecordStreamRejection()
}

// AuditFunc 是审计记录回调：写操作成功后记录一条审计日志。
// 由 main 组装时注入（闭包绑定 api.Handlers.AuditLog），避免 protocol 依赖 api 包。
type AuditFunc func(c *gin.Context, action, entityType, entityKey, repo, detail, result string)

// OperationAuditFunc 从原生协议请求提取操作主体及同事务审计回调。
type OperationAuditFunc func(c *gin.Context, action, repo string) domain.AssetOperationAudit

// SetAudit 注入审计记录回调；nil 表示不记录。
func (h *RawHandler) SetAudit(f AuditFunc) { h.audit = f }

// SetOperationAudit 注入原子制品操作审计构造器；nil 表示保持旧装配兼容。
func (h *RawHandler) SetOperationAudit(f OperationAuditFunc) { h.operationAudit = f }

// SetPublishPolicy 注入发布账号策略校验；为空时保持旧行为，供兼容测试和只读部署使用。
func (h *RawHandler) SetPublishPolicy(s *domain.PublishPolicyService) { h.publish = s }

// SetQuotaGuard 注入仓库级存储配额判定；nil 表示不做判定，供兼容测试与只读部署使用。
func (h *RawHandler) SetQuotaGuard(g QuotaGuard) { h.quota = g }

// admissionFor 统一做仓库存储配额的准入判定（判定时序第 1/2 级）。
// 所有原生协议（raw/maven/npm/cargo/oci/pypi/nuget）的发布入口都经此一处调用，
// 避免逐协议各写一遍判定而漏掉某条绕过通道；越限错误经既有 ErrQuotaExceeded
// 映射落到 429 quota_exceeded，与发布额度的 429 口径一致。
func (h *RawHandler) admissionFor(repo, path string, size int64) (int64, error) {
	if h.quota == nil {
		return 0, nil
	}
	return h.quota.Admission(repo, path, size)
}

// minLimit 合并两个「字节上限」：0 表示不限；两者都非零取较小值。
func minLimit(a, b int64) int64 {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	if a < b {
		return a
	}
	return b
}

// recordQuotaRejection 在协议层观察到配额拒绝时上报一次（指标）。
// 预检与提交点的拒绝以 *domain.StorageQuotaError 形式返回、已由配额服务累加；
// 只在限额感知读取器于流中中断时（裸 ErrQuotaExceeded）才需要协议层补报，避免重复计数。
func (h *RawHandler) recordQuotaRejection(err error) {
	if h.quota == nil || !errors.Is(err, domain.ErrQuotaExceeded) {
		return
	}
	var counted *domain.StorageQuotaError
	if errors.As(err, &counted) {
		return
	}
	h.quota.RecordStreamRejection()
}

func (h *RawHandler) nativeOperationAudit(c *gin.Context, action, repo string) domain.AssetOperationAudit {
	if h.operationAudit == nil {
		return domain.AssetOperationAudit{}
	}
	return h.operationAudit(c, action, repo)
}

func (h *RawHandler) reserveKnownPublish(c *gin.Context, repo, path string, size int64) (int64, error) {
	// 仓库存储配额预检先于发布额度预留，越限时不读取请求体。
	if _, err := h.admissionFor(repo, path, size); err != nil {
		return 0, err
	}
	if h.publish == nil {
		return 0, nil
	}
	return h.publish.Begin(principalUserID(c), repo, path, size)
}

func (h *RawHandler) beginPublish(c *gin.Context, repo, path string, size int64) (func(bool), error) {
	id, err := h.reserveKnownPublish(c, repo, path, size)
	if err != nil {
		return nil, err
	}
	if h.publish == nil {
		return func(bool) {}, nil
	}
	// 结算只允许发生一次：调用方普遍写成「defer settle(false) + 成功时 settle(true)」，
	// 而 defer 会在成功路径上**再调一次** settle(false)。若首次 settle(true) 因事务失败
	// （满载下的 busy/timeout）而没有把 settled_at 置位，第二次的 settle(false) 会把这条
	// 预约整条删掉——用量从未累加、预约也消失，下一次 Resolve 便看到 used=0/reserved=0
	// 而放行，额度被静默绕过。一次性化后，成功路径的 defer 不生效；失败时预约保持未结算，
	// 仍会被算进 reserved，额度不会漏。
	var once sync.Once
	return func(success bool) {
		once.Do(func() {
			if err := h.publish.Settle(id, success); err != nil {
				// 不再丢弃：结算失败意味着账本可能不准，必须可从日志追查。
				log.Printf("发布额度结算失败（reservation=%d success=%v）：%v", id, success, err)
			}
		})
	}, nil
}

func NewRawHandler(assets *domain.AssetService, repoSvc *domain.RepositoryService) *RawHandler {
	return &RawHandler{assets: assets, repoSvc: repoSvc}
}

// assetSummary 是 PUT 成功后返回的制品摘要（非契约类型）。
type assetSummary struct {
	Repository  string `json:"repository"`
	Path        string `json:"path"`
	Hash        string `json:"hash"`
	Size        int64  `json:"size"`
	ContentType string `json:"contentType"`
}

// CacheResultContextKey 是请求上下文里缓存来源标记的键，由 main 的协议指标中间件读取。
const CacheResultContextKey = "jianartifact.protocol.cache_result"

type repositorySnapshotContextKey struct{}

func withRepositorySnapshot(c *gin.Context, repo *repository.Repository) {
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), repositorySnapshotContextKey{}, repo))
}

func repositorySnapshot(c *gin.Context, repoName string) (*repository.Repository, error) {
	if repo, ok := c.Request.Context().Value(repositorySnapshotContextKey{}).(*repository.Repository); ok {
		if repo.Name == repoName {
			return repo, nil
		}
		for _, alias := range repo.Aliases {
			if alias == repoName {
				return repo, nil
			}
		}
	}
	return nil, nil
}

// withCacheOutcome 在当前请求上下文挂载缓存来源记录器，使后续 domain 解析调用能产出 hit/miss。
// 所有制品读取 handler 都应在解析前调用；hosted/group 不会写入，保持缺省（未知）。
func withCacheOutcome(c *gin.Context) {
	c.Request = c.Request.WithContext(domain.WithCacheOutcome(c.Request.Context()))
}

// withNegativeCacheBypass 尊重客户端显式强刷信号（Cache-Control: no-cache / max-age=0 或 Pragma: no-cache），
// 让 Gradle --refresh-dependencies / mvn -U 等强制重验请求穿透 404 负缓存直连上游。
//
// 只在**已认证主体**上生效（调用方传入是否已认证）：该头零成本、可任意构造，
// 而制品读路径没有独立限流；若匿名请求也能触发，任何对不同 path 反复带该头的客户端
// 都能让每次读穿透 group 全部成员回源，把负缓存这道唯一的减速带关掉。
// 匿名读仍按普通路径走负缓存，行为与未接入本特性时一致。
// 调用顺序因此固定为「先鉴权、再调用本函数」，不能提前到 authorize 之前。
func withNegativeCacheBypass(c *gin.Context, authenticated bool) {
	if !authenticated {
		return
	}
	if clientRequestsRevalidation(c.GetHeader("Cache-Control"), c.GetHeader("Pragma")) {
		c.Request = c.Request.WithContext(domain.WithBypassNegativeCache(c.Request.Context()))
	}
}

// clientRequestsRevalidation 判定客户端是否要求绕过缓存重新验证。
//
// 按逗号拆分后逐条比较指令，而不是对整串做子串包含：
// 子串判断会把 `max-age=060`（RFC 9111 的 delta-seconds 允许前导 0，实际 60 秒）、
// `s-maxage=0`、`max-age=00` 都误判成强刷信号，让这些客户端每次读都跳过负缓存回源，
// 对 proxy/group 就是一次多余的上级探测。
func clientRequestsRevalidation(cacheControl, pragma string) bool {
	if hasDirective(pragma, "no-cache", "") {
		return true
	}
	return hasDirective(cacheControl, "no-cache", "") || hasDirective(cacheControl, "max-age", "0")
}

// hasDirective 在逗号分隔的指令列表里查找指定指令；wantValue 非空时还要求值完全相等。
// 指令名与值都按大小写不敏感比较（HTTP 头字段值不区分大小写）。
func hasDirective(header, name, wantValue string) bool {
	for _, part := range strings.Split(strings.ToLower(header), ",") {
		directive := strings.TrimSpace(part)
		if directive == "" {
			continue
		}
		key, value, hasValue := strings.Cut(directive, "=")
		if strings.TrimSpace(key) != name {
			continue
		}
		if wantValue == "" {
			return true
		}
		if hasValue && strings.Trim(strings.TrimSpace(value), `"`) == wantValue {
			return true
		}
	}
	return false
}

// markCacheResult 读取本次请求的缓存来源，仅当请求命中代理仓库且来源可判定（hit/miss）时写入上下文键。
// hosted/group 一律保持缺省：group 的首个命中成员无法在此层可靠判定，宁可未知也不猜。
func (h *RawHandler) markCacheResult(c *gin.Context, repoName string) {
	outcome := domain.CacheOutcomeFromContext(c.Request.Context())
	if outcome == domain.CacheOutcomeUnknown {
		return
	}
	repo, err := repositorySnapshot(c, repoName)
	if err != nil || repo == nil || repo.Type != "proxy" {
		return
	}
	c.Set(CacheResultContextKey, string(outcome))
}

// Get 处理 GET/HEAD：鉴权 read → 流式回写内容，设置 Content-Type/Length/ETag。
// HEAD 不写 body。
func (h *RawHandler) Get(c *gin.Context) {
	repo := c.Param("repo")
	withCacheOutcome(c)
	defer h.markCacheResult(c, repo)
	if !h.authorize(c, repo, "read") {
		return
	}
	// 必须在鉴权之后：匿名请求不得凭一个请求头绕开负缓存（见 withNegativeCacheBypass）。
	_, hasPrincipal := auth.PrincipalFrom(c)
	withNegativeCacheBypass(c, hasPrincipal)
	if h.tryBrowse(c) {
		return
	}
	artPath := cleanArtifactPath(c.Param("artifactPath"))
	repoSnapshot, err := repositorySnapshot(c, repo)
	if err != nil || repoSnapshot == nil {
		if err != nil {
			writeAssetErr(c, err)
		} else {
			auth.WriteError(c, http.StatusNotFound, "not_found", "仓库不存在")
		}
		return
	}
	asset, rc, err := h.assets.ResolveWithRepo(c.Request.Context(), repoSnapshot, artPath)
	if err != nil {
		writeAssetErr(c, err)
		return
	}
	defer func() { _ = rc.Close() }()

	c.Header("Content-Type", asset.ContentType)
	c.Header("ETag", `"`+asset.BlobHash+`"`)
	// 本地 blob 是 *os.File（可寻址）：交给 http.ServeContent 协商 Range / If-Range /
	// If-None-Match，使 curl -C -、构建工具重试等断点续传拿到 206 与 Content-Range；
	// 不可寻址的内容流（如 proxy 回源）退化为一次性全量回写，与改动前行为一致。
	if rs, ok := rc.(io.ReadSeeker); ok {
		http.ServeContent(c.Writer, c.Request, "", time.Time{}, rs)
		return
	}
	c.Header("Content-Length", strconv.FormatInt(asset.Size, 10))
	if c.Request.Method == http.MethodHead {
		c.Status(http.StatusOK)
		return
	}
	c.Status(http.StatusOK)
	_, _ = io.Copy(c.Writer, rc)
}

// PutWeb 把管理入口的已解析仓库和相对路径交给相同发布链。
// 保留原请求、认证主体和原始流。Put 会校验 publish 权限并执行候选、配额和审计。
func (h *RawHandler) PutWeb(c *gin.Context, repo *repository.Repository, artifactPath string) {
	withRepositorySnapshot(c, repo)
	c.AddParam("repo", repo.Name)
	c.AddParam("artifactPath", "/"+artifactPath)
	h.Put(c)
}

// Put 处理 PUT：鉴权 publish → 流式入库；成功返回 201 与制品摘要。
//
// 动作从 write 收窄为 publish：「能写某个路径」与「能发布新版本」在细化后的
// 动作集里是两件事。向后兼容由 Publish 的蕴含关系保证——write 蕴含 publish，
// 故存量 write 授权照旧可以发布，而新授予的 publish 不再顺带拿到 write/read。
func (h *RawHandler) Put(c *gin.Context) {
	repo := c.Param("repo")
	artPath := cleanArtifactPath(c.Param("artifactPath"))
	if artPath == "" {
		h.auditRejected(c, "asset.put", repo, artPath, "invalid_path")
		h.recordPutDenied(c, "bad_request", http.StatusBadRequest)
		auth.WriteError(c, http.StatusBadRequest, "invalid_path", "制品路径不能为空")
		return
	}
	if !h.authorize(c, repo, repository.ActionPublish) {
		h.auditRejected(c, "asset.put", repo, artPath, "authorization_denied")
		switch c.Writer.Status() {
		case http.StatusUnauthorized:
			h.recordPutDenied(c, "unauthorized", http.StatusUnauthorized)
		case http.StatusForbidden:
			h.recordPutDenied(c, "forbidden", http.StatusForbidden)
		}
		return
	}
	// 准入管线：hosted 仓库的写入先私有候选、隔离裁定，净字节再经原发布链提升。
	var candidateRow repository.AdmissionCandidateRow
	var candidatePrincipal *auth.Principal
	var candidateRC io.ReadCloser
	if h.admission != nil {
		if p, hasP := auth.PrincipalFrom(c); hasP {
			if snap, _ := repositorySnapshot(c, repo); snap != nil && snap.Type == "hosted" && (snap.Format == "raw" || snap.Format == "maven") {
				row, err := h.admission.IntakeCandidate(c.Request.Context(), p, snap.ID, artPath, c.GetHeader("Content-Type"), c.Request.Body)
				if err != nil {
					h.auditRejected(c, "asset.put", repo, artPath, publishRejectionDetail(err))
					writeAdmissionPutErr(c, err)
					return
				}
				candidateRow, candidatePrincipal = row, p
			}
		}
	}
	var settle func(bool, int64)
	var reservationID, limit int64
	var err error
	if h.securityAudit == nil {
		settle, limit, err = h.beginRawPublish(c, repo, artPath)
	} else {
		reservationID, limit, err = h.reserveRawPublish(c, repo, artPath)
	}
	if err != nil {
		h.abortRawPublish(c.Request.Context(), candidateRow, reservationID)
		h.auditRejected(c, "asset.put", repo, artPath, publishRejectionDetail(err))
		h.recordQuotaRejection(err)
		writePublishErr(c, err)
		return
	}
	if settle != nil {
		defer func() {
			if !domain.IsAssetCommitUnknown(err) {
				settle(false, 0)
			}
		}()
	}
	body := io.Reader(c.Request.Body)
	if candidateRow.OperationID != "" {
		// 准入已把字节封存并裁定；发布链只消费已验证的封存字节。
		candidateRC, _, err = h.admission.PromoteBytes(c.Request.Context(), candidateRow)
		if err != nil {
			h.abortRawPublish(c.Request.Context(), candidateRow, reservationID)
			h.auditRejected(c, "asset.put", repo, artPath, publishRejectionDetail(err))
			writeAdmissionPutErr(c, err)
			return
		}
		defer candidateRC.Close()
		body = candidateRC
	} else if c.Request.ContentLength < 0 && limit > 0 {
		body = &quotaReader{r: c.Request.Body, left: limit, limit: limit}
	}
	ctx := c.Request.Context()
	actor := principalUserID(c)
	if principal, ok := auth.PrincipalFrom(c); ok {
		ctx = domain.WithSecurityAuditIdentity(ctx, domain.SecurityAuditIdentity{ActorUserID: actor, AuthMethod: principal.AuthSource})
		// 最终完成事务内按同一证明重查凭据状态。
		ctx = domain.WithCredentialProof(ctx, principal.CredentialProof())
		// 同一事务内再复核实时 ACL 与机器凭据作用域（排队有权不代表公开有权）。
		ctx = domain.WithPublishPrincipal(ctx, principal)
	}
	var asset *repository.Asset
	var operationID string
	if h.securityAudit == nil {
		asset, err = h.assets.Put(repo, artPath, body, c.GetHeader("Content-Type"))
	} else {
		var reservation *domain.PublishCommitReservation
		if reservationID != 0 {
			reservation = h.publish.CommitReservation(reservationID)
		}
		if candidateRow.OperationID != "" {
			ctx = h.admission.WithPublishCandidate(ctx, candidateRow)
		}
		asset, operationID, err = h.assets.PutWithReservedSecurityAudit(ctx, h.securityAudit, reservation, actor, repo, artPath, body, c.GetHeader("Content-Type"))
	}
	if err != nil {
		if domain.IsAssetCommitUnknown(err) {
			// 结果未决时保留候选和预留，交由原操作恢复，协议不公开内部操作号。
			auth.WriteError(c, http.StatusServiceUnavailable, "security_audit_unavailable", "提交结果暂无法确认，请勿据此重试写入")
			return
		}
		h.abortRawPublish(ctx, candidateRow, reservationID)
		h.auditRejected(c, "asset.put", repo, artPath, publishRejectionDetail(err))
		if errors.Is(err, domain.ErrAdmissionUnavailable) {
			writeAdmissionPutErr(c, err)
			return
		}
		if errors.Is(err, domain.ErrQuotaExceeded) {
			h.recordQuotaRejection(err)
			writePublishErr(c, err)
			return
		}
		writeAssetErr(c, err)
		return
	}
	if settle != nil {
		settle(true, asset.Size)
	}
	if h.securityAudit == nil && candidateRow.OperationID != "" {
		// 未装配安全审计的兼容入口仍在发布后标记，审计入口已在完成事务中标记。
		if _, markErr := h.admission.MarkPublished(c.Request.Context(), candidatePrincipal, candidateRow, asset.ID); markErr != nil {
			log.Printf("准入候选提升后标记失败（operation=%s）：%v", candidateRow.OperationID, markErr)
		}
	}
	if h.audit != nil {
		h.audit(c, "asset.put", "asset", repo+"/"+asset.Path, repo,
			"size="+strconv.FormatInt(asset.Size, 10), "ok")
	}
	responseErrors := len(c.Errors)
	c.JSON(http.StatusCreated, assetSummary{
		Repository:  repo,
		Path:        asset.Path,
		Hash:        asset.BlobHash,
		Size:        asset.Size,
		ContentType: asset.ContentType,
	})
	if h.securityAudit != nil {
		fact := domain.SecurityAuditResponse{OperationID: operationID, Outcome: "succeeded", ActorUserID: actor, RepositoryID: asset.RepositoryID}
		if c.Writer.Written() {
			fact.HTTPStatus = c.Writer.Status()
		}
		if len(c.Errors) > responseErrors || ctx.Err() != nil {
			fact.Outcome, fact.ErrorCode = "failed", "internal_error"
		}
		h.securityAudit.RecordResponse(ctx, fact)
	}
}

// abortRawPublish 仅在明确未提交时归还本次发布的预留和候选名额。
func (h *RawHandler) abortRawPublish(ctx context.Context, row repository.AdmissionCandidateRow, reservationID int64) {
	if reservationID != 0 {
		if err := h.publish.Settle(reservationID, false); err != nil {
			log.Printf("未提交发布的额度预留释放失败（reservation=%d）：%v", reservationID, err)
		}
	}
	if row.OperationID != "" {
		if err := h.admission.AbortIntake(ctx, row); err != nil {
			log.Printf("未提交发布的准入候选释放失败（operation=%s）：%v", row.OperationID, err)
		}
	}
}

func (h *RawHandler) recordPutDenied(c *gin.Context, code string, status int) {
	if h.securityAudit == nil {
		return
	}
	fact := domain.SecurityAuditDenied{EventType: "protocol.write_denied", ErrorCode: code, HTTPStatus: status}
	if p, ok := auth.PrincipalFrom(c); ok {
		fact.ActorUserID = p.UserID
	}
	if repo, _ := repositorySnapshot(c, c.Param("repo")); repo != nil {
		fact.RepositoryID = repo.ID
	}
	h.securityAudit.RecordDenied(c.Request.Context(), fact)
}

// auditRejected 记录可预期的协议拒绝；仅保存稳定的拒绝类别，不拼接错误文本或请求凭据。
func (h *RawHandler) auditRejected(c *gin.Context, action, repo, artifactPath, detail string) {
	if h.audit == nil {
		return
	}
	h.audit(c, action, "asset", repo+"/"+artifactPath, repo, detail, "rejected")
}

func (h *RawHandler) auditPublish(c *gin.Context, action, repo, artifactPath string, size int64) {
	if h.audit == nil {
		return
	}
	h.audit(c, action, "asset", repo+"/"+artifactPath, repo, "size="+strconv.FormatInt(size, 10), "ok")
}

func publishRejectionDetail(err error) string {
	switch {
	case errors.Is(err, domain.ErrPublishPathDenied):
		return "publish_path_denied"
	case errors.Is(err, domain.ErrImmutableRelease):
		return "immutable_release"
	case errors.Is(err, domain.ErrQuotaExceeded):
		return "quota_exceeded"
	case errors.Is(err, domain.ErrConflict):
		return "conflict"
	default:
		return "write_failed"
	}
}

// beginRawPublish 为「路径已知」的发布做预检：已知 Content-Length 时在读取请求体之前
// 判定（越限直接返回，不读流）；长度未知时返回流式上限，由调用方包成限额感知读取器早拒。
func (h *RawHandler) beginRawPublish(c *gin.Context, repo, path string) (func(bool, int64), int64, error) {
	if c.Request.ContentLength >= 0 {
		settle, err := h.beginPublish(c, repo, path, c.Request.ContentLength)
		return func(ok bool, _ int64) { settle(ok) }, 0, err
	}
	id, limit, err := h.reserveRawPublish(c, repo, path)
	if err != nil {
		return nil, 0, err
	}
	if h.publish == nil {
		return func(bool, int64) {}, limit, nil
	}
	// 一次性结算，理由同 beginPublish：避免成功路径上的 defer settle(false) 把
	// 结算失败的预约整条删掉，从而漏算额度。
	var once sync.Once
	return func(ok bool, size int64) {
		once.Do(func() {
			if err := h.publish.SettleSize(id, ok, size); err != nil {
				log.Printf("发布额度结算失败（reservation=%d success=%v size=%d）：%v", id, ok, size, err)
			}
		})
	}, limit, nil
}

func (h *RawHandler) reserveRawPublish(c *gin.Context, repo, path string) (id, limit int64, err error) {
	if size := c.Request.ContentLength; size >= 0 {
		id, err = h.reserveKnownPublish(c, repo, path, size)
		return id, 0, err
	}
	quotaLimit, err := h.admissionFor(repo, path, -1)
	if err != nil {
		return 0, 0, err
	}
	if h.publish == nil {
		return 0, quotaLimit, nil
	}
	id, limit, err = h.publish.BeginStreaming(principalUserID(c), repo, path)
	if err != nil {
		return 0, 0, err
	}
	return id, minLimit(limit, quotaLimit), nil
}

// beginUnresolvedPublish 为「路径尚未解析」的发布做预检（multipart / 上传会话建立时）。
// 路径未知时无法计算覆盖写抵扣，只能给出不会误拒合法写入的安全上限（整仓配额），
// 精确判定由路径解析后的 validateUnresolvedPublish 与提交点复检负责。
func (h *RawHandler) beginUnresolvedPublish(c *gin.Context, repo string) (func(bool, int64), int64, error) {
	quotaLimit, err := h.admissionFor(repo, "", -1)
	if err != nil {
		return nil, 0, err
	}
	if h.publish == nil {
		return func(bool, int64) {}, quotaLimit, nil
	}
	userID := int64(0)
	if p, ok := auth.PrincipalFrom(c); ok {
		userID = p.UserID
	}
	id, limit, err := h.publish.BeginUnresolvedStreaming(userID, repo)
	if err != nil {
		return nil, 0, err
	}
	// 一次性结算，理由同 beginPublish。
	var once sync.Once
	return func(ok bool, size int64) {
		once.Do(func() {
			if err := h.publish.SettleSize(id, ok, size); err != nil {
				log.Printf("发布额度结算失败（reservation=%d success=%v size=%d）：%v", id, ok, size, err)
			}
		})
	}, minLimit(limit, quotaLimit), nil
}

// validateUnresolvedPublish 在制品路径解析出来后补做准入判定与发布额度路径校验。
// 此时路径已知，可做精确判定（件数上限 + 字节上限 + 覆盖写抵扣），
// 判定发生在任何内容进入 blob 存储之前，越限即 429。
func (h *RawHandler) validateUnresolvedPublish(c *gin.Context, repo, path string) error {
	if _, err := h.admissionFor(repo, path, -1); err != nil {
		return err
	}
	if h.publish == nil {
		return nil
	}
	userID := int64(0)
	if p, ok := auth.PrincipalFrom(c); ok {
		userID = p.UserID
	}
	return h.publish.ValidateUnresolvedPublish(userID, repo, path)
}

func writePublishErr(c *gin.Context, err error) {
	switch {
	case errors.Is(err, domain.ErrPublishPathDenied):
		auth.WriteError(c, http.StatusForbidden, "publish_path_denied", "发布路径不在允许前缀内")
	case errors.Is(err, domain.ErrImmutableRelease):
		auth.WriteError(c, http.StatusConflict, "immutable_release", "不可变 Release 不允许覆盖")
	case errors.Is(err, domain.ErrQuotaExceeded):
		auth.WriteError(c, http.StatusTooManyRequests, "quota_exceeded", quotaRejectionMessage(err))
	case errors.Is(err, domain.ErrConflict):
		auth.WriteError(c, http.StatusConflict, "conflict", "该仓库不支持此操作")
	case errors.Is(err, domain.ErrLogicalDeleteRequired):
		auth.WriteError(c, http.StatusConflict, "logical_delete_required", "必须使用格式感知的逻辑删除目标")
	case errors.Is(err, domain.ErrOperationUnsupported):
		auth.WriteError(c, http.StatusConflict, "operation_unsupported", "该格式不支持此制品操作")
	case errors.Is(err, domain.ErrOperationLimit):
		auth.WriteError(c, http.StatusBadRequest, "operation_limit", "单次实际制品数不得超过 500")
	default:
		writeAssetErr(c, err)
	}
}

// Delete 处理 DELETE：管理员，或对该仓库持有 delete 授权的主体（blob 内容保留）。
//
// 删除权从「仅全局管理员」放开到 ACL 的 delete 动作：仓库级删除授权此前
// 只能靠给账号加全局管理员，等于把实例级权限当仓库级权限发。delete 只蕴含自身，
// 故授予 delete 不会顺带拿到 read/write/publish；全局管理员分支原样保留。
func (h *RawHandler) Delete(c *gin.Context) {
	repo := c.Param("repo")
	artPath := cleanArtifactPath(c.Param("artifactPath"))
	operationID := domain.NewOperationID()
	if !h.requireDelete(c, repo, operationID) {
		h.auditRejected(c, "asset.delete", repo, artPath, "authorization_denied")
		return
	}
	result, err := h.assets.ApplyOperation(repo, domain.AssetOperation{
		Action:  domain.AssetOperationDelete,
		Targets: []domain.AssetOperationTarget{{Type: domain.AssetTargetRawPath, Path: artPath}},
		Audit:   h.nativeOperationAudit(c, "asset.delete", repo),
	})
	if err != nil {
		h.auditRejected(c, "asset.delete", repo, artPath, publishRejectionDetail(err))
		if result != nil {
			operationID = result.OperationID
		}
		writeRawDeleteError(c, err, operationID)
		return
	}
	c.Status(http.StatusNoContent)
}

// requireDelete 要求删除制品的授权：全局管理员，或对该仓库持有 delete 动作者。
// 未认证 401、已认证越权 403；为 Raw 删除失败保留操作追踪标识。
func (h *RawHandler) requireDelete(c *gin.Context, repo string, operationID string) bool {
	principal, ok := auth.PrincipalFrom(c)
	if !ok {
		c.Header("WWW-Authenticate", `Basic realm="JianArtifact"`)
		writeRawDeleteErrorResponse(c, http.StatusUnauthorized, "unauthenticated", "未认证或凭据无效", operationID)
		return false
	}
	// 受限机器凭据的作用域词汇不含删除动作：任何受限用途一律拒绝，管理员名下亦然。
	if principal.Kind == auth.KindToken && principal.TokenPurpose != auth.TokenPurposeLegacy {
		writeRawDeleteErrorResponse(c, http.StatusForbidden, "credential_scope_denied", "机器凭据作用域不允许此操作", operationID)
		return false
	}
	if principal.IsAdmin() {
		return true
	}
	// 主体（含组归属）展开一次，再按 delete 动作判定。
	subject, err := h.repoSvc.SubjectFor(principal.UserID)
	if err != nil {
		writeRawDeleteErrorResponse(c, http.StatusInternalServerError, "internal", "内部错误", operationID)
		return false
	}
	allowed, err := h.repoSvc.CanAccess(repo, subject, repository.ActionDelete)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			writeRawDeleteErrorResponse(c, http.StatusNotFound, "not_found", "仓库不存在", operationID)
			return false
		}
		writeRawDeleteErrorResponse(c, http.StatusInternalServerError, "internal", "内部错误", operationID)
		return false
	}
	if !allowed {
		writeRawDeleteErrorResponse(c, http.StatusForbidden, "forbidden", "无权删除该仓库制品", operationID)
		return false
	}
	return true
}

func writeRawDeleteError(c *gin.Context, err error, operationID string) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		writeRawDeleteErrorResponse(c, http.StatusNotFound, "not_found", "资源不存在", operationID)
	case errors.Is(err, domain.ErrConflict):
		writeRawDeleteErrorResponse(c, http.StatusConflict, "conflict", "该仓库不支持此操作", operationID)
	case errors.Is(err, domain.ErrUpstreamTimeout):
		writeRawDeleteErrorResponse(c, http.StatusGatewayTimeout, "upstream_timeout", "上游回源超时", operationID)
	case errors.Is(err, domain.ErrUpstream):
		writeRawDeleteErrorResponse(c, http.StatusBadGateway, "upstream_error", "上游回源失败", operationID)
	default:
		// 同 writeAssetErr 的 500 兜底：删路径的未映射错误同样要留下错误值。
		logInternalError(c, "删除错误兜底", err)
		writeRawDeleteErrorResponse(c, http.StatusInternalServerError, "internal", "内部错误", operationID)
	}
}

func writeRawDeleteErrorResponse(c *gin.Context, status int, code, message, operationID string) {
	c.JSON(status, gin.H{
		"error":       gin.H{"code": code, "message": message},
		"operationId": operationID,
	})
}

// principalUserID 取出当前请求的用户 ID；未认证返回 0（匿名）。
//
// 单独抽出来是因为协议层各处都要「有主体才取 ID、否则当匿名」这个同样的三行，
// 而这正是最容易漏判的一处——漏一次就把未认证请求当成 ID 为 0 的有效主体传下去。
func principalUserID(c *gin.Context) int64 {
	if p, ok := auth.PrincipalFrom(c); ok {
		return p.UserID
	}
	return 0
}

// authorize 判定主体对仓库是否可执行动作。全局管理员放行；否则按 ACL（含 public read）判定。
// 无主体且无权限 → 401；有主体无权限 → 403；仓库不存在 → 404。返回 false 时已写出响应。
func (h *RawHandler) authorize(c *gin.Context, repo, action string) bool {
	repoSnapshot, lookupErr := repositorySnapshot(c, repo)
	if lookupErr != nil {
		writeAssetErr(c, lookupErr)
		return false
	}
	if repoSnapshot == nil {
		var err error
		repoSnapshot, err = h.repoSvc.Get(repo)
		if err != nil {
			if errors.Is(err, domain.ErrNotFound) {
				auth.WriteError(c, http.StatusNotFound, "not_found", "仓库不存在")
			} else {
				writeAssetErr(c, err)
			}
			return false
		}
		withRepositorySnapshot(c, repoSnapshot)
	}
	principal, hasPrincipal := auth.PrincipalFrom(c)
	// 受限机器凭据：用途先收窄动作，再按仓库/路径 scope 与 ACL 取交集。
	// 通用路由读 artifactPath，原生协议路由（npm/cargo/oci 等）路径在 rest；
	// 两者都没有的路径按仓库级操作处理，仅根 scope 可命中。
	if hasPrincipal && principal.Kind == auth.KindToken && principal.TokenPurpose != auth.TokenPurposeLegacy {
		scopePath := cleanArtifactPath(c.Param("artifactPath"))
		if scopePath == "" {
			scopePath = cleanArtifactPath(c.Param("rest"))
		}
		if !auth.MachinePurposeAllows(principal.TokenPurpose, action) ||
			!auth.MachineScopeAllowed(principal.TokenScopes, repoSnapshot.ID, scopePath, action) {
			auth.WriteError(c, http.StatusForbidden, "credential_scope_denied", "机器凭据作用域不允许此操作")
			return false
		}
	}
	if hasPrincipal && principal.IsAdmin() {
		return true
	}
	// 主体（含其所属用户组）在本层展开一次：HasPermission 需要组 ID 集合，
	// 而协议层的十来个 authorize 调用点都只持有用户 ID。
	subject, err := h.repoSvc.SubjectFor(principalUserID(c))
	if err != nil {
		logInternalError(c, "鉴权主体展开", err)
		auth.WriteError(c, http.StatusInternalServerError, "internal", "内部错误")
		return false
	}
	ok, err := h.repoSvc.CanAccessResolved(repoSnapshot, subject, action)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			auth.WriteError(c, http.StatusNotFound, "not_found", "仓库不存在")
			return false
		}
		logInternalError(c, "仓库访问判定", err)
		auth.WriteError(c, http.StatusInternalServerError, "internal", "内部错误")
		return false
	}
	if !ok {
		if hasPrincipal {
			auth.WriteError(c, http.StatusForbidden, "forbidden", "无权访问该仓库")
		} else {
			writeUnauthorized(c)
		}
		return false
	}
	return true
}

// writeUnauthorized 写出协议端点的 401，并携带 WWW-Authenticate: Basic 质询头：
// Maven/Gradle 等客户端默认非抢占式认证，收不到 Basic 质询就不会带凭据重试。
// 仅限 /repository/* 协议端点使用；/api/* 不得携带该头，否则浏览器会弹原生登录框。
func writeUnauthorized(c *gin.Context) {
	if strings.HasPrefix(c.Request.URL.Path, "/v2/") {
		writeOCIUnauthorized(c)
		return
	}
	c.Header("WWW-Authenticate", `Basic realm="JianArtifact"`)
	auth.WriteError(c, http.StatusUnauthorized, "unauthenticated", "未认证或凭据无效")
}

// quotaRejectionMessage 给出配额超限的可读提示。仓库存储配额的
// 「当前占用 / 上限」文本由领域层构造，只含仓库名与数字，**不含文件系统路径**（docs/API.md:10）。
func quotaRejectionMessage(err error) string {
	var quotaErr *domain.StorageQuotaError
	if errors.As(err, &quotaErr) {
		return quotaErr.Error()
	}
	return "发布额度已用尽"
}

// logInternalError 记录协议层把「未映射错误」折叠成 5xx 的那一次：场景、错误值、
// HTTP 方法与请求路径。
//
// 为什么要有它：这些出口原先只写响应、不留任何痕迹，线上/压测偶发的 500 事后无法
// 诊断（错误值被丢弃，只剩一个 "internal"）。日志只含方法与路径这类常规运维数据，
// 不含请求头与请求体；错误文本先脱敏，路径和错误说明按单行输出。
func logInternalError(c *gin.Context, scene string, err error) {
	path := domain.SanitizeDiagnosticPath(c.Request.URL.Path)
	detail := domain.SanitizeDiagnosticPath(auth.RedactError(err))
	log.Printf("警告：协议层内部错误（%s）：%s %s：%s", scene, c.Request.Method, path, detail)
}

// writeAssetErr 把领域错误映射为协议层 HTTP 状态：不存在 404、非 raw-hosted / 写只读仓库 409、
// 回源上游失败 502、回源超时 504、其余 500。
func writeAssetErr(c *gin.Context, err error) {
	switch {
	case errors.Is(err, repository.ErrCredentialRejected):
		// 最终事务重查发现凭据已失效：发布未完成，按当前状态拒绝。
		auth.WriteError(c, http.StatusForbidden, "credential_scope_denied", "凭据在提交前已失效")
	case errors.Is(err, domain.ErrSecurityAuditUnavailable):
		auth.WriteError(c, http.StatusServiceUnavailable, "security_audit_unavailable", "安全审计暂不可用")
	case errors.Is(err, domain.ErrSupplyDenied):
		auth.WriteError(c, http.StatusForbidden, "supply_denied", "制品未通过供应链策略")
	case errors.Is(err, domain.ErrNotFound):
		auth.WriteError(c, http.StatusNotFound, "not_found", "资源不存在")
	case errors.Is(err, domain.ErrConflict):
		auth.WriteError(c, http.StatusConflict, "conflict", "该仓库不支持此操作")
	case errors.Is(err, domain.ErrUpstreamTimeout):
		auth.WriteError(c, http.StatusGatewayTimeout, "upstream_timeout", "上游回源超时")
	case errors.Is(err, domain.ErrUpstream):
		auth.WriteError(c, http.StatusBadGateway, "upstream_error", "上游回源失败")
	default:
		// 未映射的领域错误：这是各协议共用的 500 出口，必须留下错误值，
		// 否则线上/压测出现 500 时无从定位（历史压测中这里就丢掉过一次 500 的错误）。
		logInternalError(c, "资产错误兜底", err)
		auth.WriteError(c, http.StatusInternalServerError, "internal", "内部错误")
	}
}

// cleanArtifactPath 归一化 gin 通配段 *artifactPath：去除全部前导斜杠并折叠连续斜杠（// → /）。
// 客户端拼接 baseUrl + "/" + path 可能产生双斜杠（如 /repository/maven-public//io/...），
// gin 的 * 通配符会保留其（如 "//io/..."），折叠并去前导斜杠后与库内存储路径一致，避免 404。
func cleanArtifactPath(raw string) string {
	s := strings.TrimLeft(raw, "/")
	for strings.Contains(s, "//") {
		s = strings.ReplaceAll(s, "//", "/")
	}
	return s
}

// admissionService 提交托管 Raw 写入到私有候选准入管线。
type admissionService interface {
	BindCommit(context.Context, *auth.Principal, repository.AdmissionCandidateRow) domain.AdmissionCommit
	IntakeCandidate(ctx context.Context, principal *auth.Principal, repositoryID int64, canonicalPath, contentType string, body io.Reader) (repository.AdmissionCandidateRow, error)
	PromoteBytes(ctx context.Context, row repository.AdmissionCandidateRow) (io.ReadCloser, int64, error)
	WithPublishCandidate(ctx context.Context, row repository.AdmissionCandidateRow) context.Context
	AbortIntake(ctx context.Context, row repository.AdmissionCandidateRow) error
	BindBatchPublishCompletion(ctx context.Context, principal *auth.Principal, row repository.AdmissionCandidateRow, mainPath string, planned []*repository.Asset) repository.MutationCompletionHook
	MarkPublished(ctx context.Context, principal *auth.Principal, row repository.AdmissionCandidateRow, assetID int64) (domain.AdmissionStatus, error)
}

// SetAdmission 在 hosted Raw PUT 上启用私有候选准入（原路径保留给未启用节点）。
func (h *RawHandler) SetAdmission(a *domain.AdmissionService) { h.admission = a }

// writeAdmissionPutErr 把准入失败映射为 Raw 封套错误；任何情况下不返回发布成功。
func writeAdmissionPutErr(c *gin.Context, err error) {
	var review *domain.ReviewRequired
	if errors.As(err, &review) {
		c.Header("X-Admission-Operation-ID", review.OperationID)
		auth.WriteError(c, http.StatusConflict, "pending_review", "制品待人工审核，尚未发布")
		return
	}
	switch {
	case errors.Is(err, contentscan.ErrBlocked):
		auth.WriteError(c, http.StatusServiceUnavailable, "scan_environment_blocked", "无法在受限扫描进程中完成检测")
	case errors.Is(err, domain.ErrAdmissionIntegrityRejected):
		auth.WriteError(c, http.StatusUnprocessableEntity, "admission_rejected", "内容未通过完整性裁定，已拒绝")
	case errors.Is(err, domain.ErrAdmissionUnauthenticated):
		auth.WriteError(c, http.StatusUnauthorized, "unauthenticated", "未认证或凭据无效")
	case errors.Is(err, domain.ErrAdmissionForbidden):
		auth.WriteError(c, http.StatusForbidden, "admission_forbidden", "当前凭据不允许提交候选")
	case errors.Is(err, domain.ErrValidation):
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "上传字段不合规")
	default:
		if errors.Is(err, domain.ErrAdmissionLimit) {
			// 直接透出详细维度（条数/字节、单仓/全实例、当前值与上限）：
			// 只报「容量已满」会让使用者往文件过大或权限不足方向排查。
			var limitErr *domain.AdmissionLimitError
			if errors.As(err, &limitErr) {
				auth.WriteError(c, http.StatusRequestEntityTooLarge, "admission_limit", limitErr.Error())
				return
			}
			auth.WriteError(c, http.StatusRequestEntityTooLarge, "admission_limit", "私有暂存容量已满")
			return
		}
		auth.WriteError(c, http.StatusServiceUnavailable, "admission_unavailable", "候选处理暂不可确认")
	}
}

// bindAdmission 只在注册了准入管线且完成接收时提供完成钩子。
func bindAdmission(ctx context.Context, s admissionService, p *auth.Principal, row repository.AdmissionCandidateRow) domain.AdmissionCommit {
	if s == nil || row.OperationID == "" {
		return nil
	}
	return s.BindCommit(ctx, p, row)
}
