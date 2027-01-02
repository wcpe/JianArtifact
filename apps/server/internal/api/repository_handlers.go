package api

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/auditctx"
	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// resolveRepoNameSet 把请求里的仓库名解析为「主名 ∪ 全部别名」的去重有序集合，供下载
// 计量按仓库维度聚合。下载明细按请求路径里的名字落库，别名功能下同一仓库可经
// 多个名字访问（重命名后旧名仍在用、或直接用别名下载），故按主名过滤会少算记在别名下的
// 部分；查询侧统一按此集合聚合，即可合并同一逻辑仓库的全部下载。
//
// 名字经 RepositoryService.Get（内部 GetByName 支持别名解析）取到主名仓库并带出别名列表；
// 仓库不存在时返回其错误（调用方沿用既有 404 语义）。仓库服务未接线（测试/降级）时退化为
// 单名集合，保证不回退既有行为。返回集合已去重、按字典序排序稳定，避免同一次查询重复计数。
func (h *Handlers) resolveRepoNameSet(name string) ([]string, error) {
	if h.repos == nil {
		return []string{name}, nil
	}
	repo, err := h.repos.Get(name)
	if err != nil {
		return nil, err
	}
	set := make([]string, 0, len(repo.Aliases)+1)
	seen := make(map[string]bool, len(repo.Aliases)+1)
	for _, candidate := range append([]string{repo.Name}, repo.Aliases...) {
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		set = append(set, candidate)
	}
	sort.Strings(set)
	return set, nil
}

const repositoryListFetchSize = 100

// listAllRepositories 分批读取全部仓库，供需要先做可见性过滤的列表端点使用。
// 每批固定 100 条，避免把分页上限误当成全量上限；各批次沿用同一排序参数，保证拼接顺序稳定。
func (h *Handlers) listAllRepositories(sortBy, order string) ([]repository.Repository, map[int64]domain.RepoStats, error) {
	all := make([]repository.Repository, 0, repositoryListFetchSize)
	stats := make(map[int64]domain.RepoStats)
	for offset := 0; ; offset += repositoryListFetchSize {
		rows, batchStats, _, err := h.repos.ListWithStats(repositoryListFetchSize, offset, sortBy, order)
		if err != nil {
			return nil, nil, err
		}
		if len(rows) == 0 {
			break
		}
		all = append(all, rows...)
		for id, value := range batchStats {
			stats[id] = value
		}
		if len(rows) < repositoryListFetchSize {
			break
		}
	}
	return all, stats, nil
}

// ListRepositories 仓库列表（分页）。管理员可见全部；普通用户仅见可读（public 或经 ACL 授权）者。
// 可选鉴权：匿名请求受全局开关约束（关则 401），开则返回匿名可读集合。
// 响应中每个仓库附带 artifactCount/totalSize 统计（GROUP BY 一次查出，避免 N+1）。
func (h *Handlers) ListRepositories(c *gin.Context, params ListRepositoriesParams) {
	p, authed := auth.PrincipalFrom(c)
	if !authed && !h.anonymousAllowed(c) {
		return
	}
	limit, offset := pageOffset(params.Page, params.PageSize)
	// 排序参数（可选）。
	sortBy := ""
	order := ""
	if s := c.Query("sort"); s != "" {
		sortBy = s
	}
	if o := c.Query("order"); o != "" {
		order = o
	}
	isAdmin := authed && p.IsAdmin()

	var rows []repository.Repository
	var statsMap map[int64]domain.RepoStats
	var total int
	var err error
	// 主体按用户 ID 展开组归属：组被授 read 的仓库也要列入可见集。
	// 展开失败按未知错误处理（writeDomainErr 默认 500），不泄露内部细节。
	var subject repository.Subject
	if !isAdmin && authed {
		var err error
		if subject, err = h.subjectOf(p); err != nil {
			writeDomainErr(c, err)
			return
		}
	}
	if isAdmin {
		rows, statsMap, total, err = h.repos.ListWithStats(limit, offset, sortBy, order)
	} else {
		var allRows []repository.Repository
		// 非管理员先批量读取统计并过滤 ACL。统计排序复用快照，避免每 100 个仓库重新聚合全库资产。
		statsOrder := sortBy == "artifact_count" || sortBy == "total_size"
		sourceOrder := sortBy
		if statsOrder {
			sourceOrder = ""
		}
		allRows, statsMap, err = h.listAllRepositories(sourceOrder, order)
		if err == nil {
			// 可见性判定走一次批量 ACL：行已在手上，逐仓调 CanAccessResolved 会按仓库
			// 各发一条 COUNT 查询（N 个仓库 = N 条，公开列表端点无需认证，是可放大的路径）。
			// ReadableRepoIDs 与之语义等价（公开仓库放行 + 用户自身 ∪ 所属组的授权并集，
			// 匿名主体另受全局开关约束），但语句数与仓库数无关。
			var readable map[int64]bool
			readable, err = h.repos.ReadableRepoIDs(allRows, subject)
			if err == nil {
				visible := make([]repository.Repository, 0, len(allRows))
				for i := range allRows {
					if readable[allRows[i].ID] {
						visible = append(visible, allRows[i])
					}
				}
				if statsOrder {
					metric := func(id int64) int64 {
						if sortBy == "total_size" {
							return statsMap[id].TotalSize
						}
						return statsMap[id].Count
					}
					sort.Slice(visible, func(i, j int) bool {
						a, b := visible[i].ID, visible[j].ID
						if order == "desc" {
							a, b = b, a
						}
						if metric(a) == metric(b) {
							return a < b
						}
						return metric(a) < metric(b)
					})
				}
				total = len(visible)
				if offset < len(visible) {
					end := offset + limit
					if end > len(visible) {
						end = len(visible)
					}
					rows = visible[offset:end]
				}
			}
		}
	}
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	var proxyNames map[int64]string
	if isAdmin && h.outboundProxies != nil {
		// 名称只是展示字段，查询失败不改变响应形状（降级为只回 outboundProxyId），
		// 但必须留痕：否则管理员看到「所有仓库都没有代理名」，无法区分
		// 是「没绑定代理」还是「查询失败了」。
		var nameErr error
		proxyNames, nameErr = h.outboundProxies.NameMap()
		if nameErr != nil {
			log.Printf("仓库列表：出站代理名称查询失败，本次响应将缺少 outboundProxyName：%v", nameErr)
		}
	}
	items := make([]Repository, 0, len(rows))
	for i := range rows {
		stats := statsMap[rows[i].ID]
		item := toAPIRepository(&rows[i], &stats)
		// 连接状态与出站代理名称均为管理面信息，仅管理员可见。
		if isAdmin {
			item.ConnectionStatus = h.connectionStatus(&rows[i])
			if item.OutboundProxyId != nil && *item.OutboundProxyId > 0 {
				if pName, ok := proxyNames[*item.OutboundProxyId]; ok && pName != "" {
					nameCopy := pName
					item.OutboundProxyName = &nameCopy
				}
			}
		}
		items = append(items, item)
	}
	c.JSON(http.StatusOK, RepositoryList{Items: items, Total: total})
}

// CreateRepository 创建仓库，仅管理员。
func (h *Handlers) CreateRepository(c *gin.Context) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	var req CreateRepositoryRequest
	if !bindJSON(c, &req) {
		return
	}
	if req.Name == "" {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "仓库名称不能为空")
		return
	}
	visibility := ""
	if req.Visibility != nil {
		visibility = string(*req.Visibility)
	}
	description := ""
	if req.Description != nil {
		description = *req.Description
	}
	cfg := repository.RepositoryConfig{}
	if req.RemoteUrl != nil {
		cfg.RemoteURL = *req.RemoteUrl
	}
	if req.CredentialRef != nil {
		cfg.CredentialRef = *req.CredentialRef
	}
	if req.OutboundProxyId != nil {
		cfg.OutboundProxyID = *req.OutboundProxyId
	}
	if req.NegativeCacheTtlSeconds != nil {
		ttl := *req.NegativeCacheTtlSeconds
		cfg.NegativeCacheTTLSeconds = &ttl
	}
	if req.Members != nil {
		cfg.Members = *req.Members
	}
	if req.ImmutableRelease != nil {
		cfg.ImmutableRelease = *req.ImmutableRelease
	}
	// 存储治理字段（配额 + 代理缓存保留天数）与其它配置同列落库，创建时整体写入。
	// 指针缺省即 config 里的 0，与契约的「0 / 缺省 = 不限 / 关闭代理缓存保留」同义。
	if req.QuotaBytes != nil {
		cfg.QuotaBytes = *req.QuotaBytes
	}
	if req.QuotaAssets != nil {
		cfg.QuotaAssets = *req.QuotaAssets
	}
	if req.CacheRetentionDays != nil {
		cfg.CacheRetentionDays = *req.CacheRetentionDays
	}
	var aliases []string
	if req.Aliases != nil {
		aliases = *req.Aliases
	}
	repo, err := h.repos.Create(req.Name, string(req.Format), string(req.Type), visibility, description, cfg, aliases...)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	// 审计附带逻辑凭据引用名称（只记名称，绝不记录环境变量名或解析结果）。
	detail := "format=" + string(req.Format) + " type=" + string(req.Type)
	if cfg.CredentialRef != "" {
		detail += " credentialRef=" + cfg.CredentialRef
	}
	if cfg.OutboundProxyID > 0 {
		detail += " outboundProxyId=" + strconv.FormatInt(cfg.OutboundProxyID, 10)
	}
	if cfg.NegativeCacheTTLSeconds != nil {
		detail += " negativeCacheTtlSeconds=" + strconv.Itoa(*cfg.NegativeCacheTTLSeconds)
	}
	if len(repo.Aliases) > 0 {
		detail += " aliases=" + strings.Join(repo.Aliases, ",")
	}
	// 只在真的设了上限 / 保留天数时记账——0 是「不限 / 关闭」的缺省态，写进审计只是噪声。
	if cfg.QuotaBytes > 0 {
		detail += " quotaBytes=" + strconv.FormatInt(cfg.QuotaBytes, 10)
	}
	if cfg.QuotaAssets > 0 {
		detail += " quotaAssets=" + strconv.FormatInt(cfg.QuotaAssets, 10)
	}
	if cfg.CacheRetentionDays > 0 {
		detail += " cacheRetentionDays=" + strconv.Itoa(cfg.CacheRetentionDays)
	}
	h.AuditLog(c, "repo.create", "repository", req.Name, req.Name, detail, "ok")
	c.JSON(http.StatusCreated, h.toRepo(repo, nil))
}

// repositoryUpdateRequestEmpty 判断更新请求体是否一个可更新字段都没带。
// 全空请求体是调用方错误（而不是「无事发生」），必须 400 而非静默成功；
// 每新增一个可更新字段都要在此登记，否则「只传新字段」的请求会被误判为空。
func repositoryUpdateRequestEmpty(req UpdateRepositoryRequest) bool {
	return req.Visibility == nil && req.Description == nil && req.RemoteUrl == nil &&
		req.CredentialRef == nil && req.OutboundProxyId == nil && req.NegativeCacheTtlSeconds == nil &&
		req.ImmutableRelease == nil && req.Members == nil &&
		req.Aliases == nil && req.QuotaBytes == nil && req.QuotaAssets == nil &&
		req.CacheRetentionDays == nil
}

// repositoryConfigUpdateTouched 判断请求是否触及 config 列承载的字段。
// config 是整体覆盖写（逐字段覆盖后整列替换），因此必须先把现有配置读回来再改；
// 一个 config 字段都没带时保持 nil，避免无谓的读改写把并发窗口放大。
func repositoryConfigUpdateTouched(req UpdateRepositoryRequest) bool {
	return req.RemoteUrl != nil || req.CredentialRef != nil || req.OutboundProxyId != nil ||
		req.NegativeCacheTtlSeconds != nil || req.ImmutableRelease != nil ||
		req.Members != nil || req.QuotaBytes != nil || req.QuotaAssets != nil ||
		req.CacheRetentionDays != nil
}

// UpdateRepository 更新仓库可见性/描述/配置，仅管理员。
func (h *Handlers) UpdateRepository(c *gin.Context, name RepoNameParam) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	var req UpdateRepositoryRequest
	if !bindJSON(c, &req) {
		return
	}
	if repositoryUpdateRequestEmpty(req) {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "缺少可更新字段")
		return
	}
	visibility := ""
	if req.Visibility != nil {
		visibility = string(*req.Visibility)
	}
	var cfg *repository.RepositoryConfig
	if repositoryConfigUpdateTouched(req) {
		existing, err := h.repos.Get(name)
		if err != nil {
			writeDomainErr(c, err)
			return
		}
		current, err := existing.DecodeConfig()
		if err != nil {
			auth.WriteError(c, http.StatusInternalServerError, "internal_error", "仓库配置解析失败")
			return
		}
		cfg = &current
		if req.RemoteUrl != nil {
			cfg.RemoteURL = *req.RemoteUrl
		}
		if req.CredentialRef != nil {
			cfg.CredentialRef = *req.CredentialRef
		}
		if req.OutboundProxyId != nil {
			cfg.OutboundProxyID = *req.OutboundProxyId
		}
		if req.NegativeCacheTtlSeconds != nil {
			// -1 表示「恢复继承全局」，只有 proxy 有这种语义。
			// 对 hosted/group 不能归一成 nil：域层 validateConfig 靠「字段非 nil」判定
			// 用户动过该字段，归一后它看不到这次修改，请求会静默 200 并写一条
			// 与实际不符的 (inherit) 审计——这两类仓库根本没有可继承的覆盖值。
			// 因此非 proxy 原样交给域层，由它按「该字段必须为空」拒绝为 400。
			if *req.NegativeCacheTtlSeconds == -1 {
				if existing != nil && existing.Type != "proxy" {
					ttl := *req.NegativeCacheTtlSeconds
					cfg.NegativeCacheTTLSeconds = &ttl
				} else {
					cfg.NegativeCacheTTLSeconds = nil
				}
			} else {
				ttl := *req.NegativeCacheTtlSeconds
				cfg.NegativeCacheTTLSeconds = &ttl
			}
		}
		if req.Members != nil {
			cfg.Members = *req.Members
		}
		if req.ImmutableRelease != nil {
			cfg.ImmutableRelease = *req.ImmutableRelease
		}
		// 治理字段按指针语义逐字段覆盖——nil 表示不修改，显式 0 表示改为不限 / 关闭代理缓存保留。
		// 负值与非 proxy 上的非 0 cacheRetentionDays 交由域层 validateConfig 拒绝（400）。
		if req.QuotaBytes != nil {
			cfg.QuotaBytes = *req.QuotaBytes
		}
		if req.QuotaAssets != nil {
			cfg.QuotaAssets = *req.QuotaAssets
		}
		if req.CacheRetentionDays != nil {
			cfg.CacheRetentionDays = *req.CacheRetentionDays
		}
	}
	repo, err := h.repos.Update(name, visibility, req.Description, cfg, req.Aliases)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	// 审计附带逻辑凭据引用变更（配置或清除），只记名称不记明文。
	detailParts := make([]string, 0, 8)
	if req.ImmutableRelease != nil {
		detailParts = append(detailParts, "immutableRelease="+strconv.FormatBool(*req.ImmutableRelease))
	}
	if req.CredentialRef != nil {
		if *req.CredentialRef != "" {
			detailParts = append(detailParts, "credentialRef="+*req.CredentialRef)
		} else {
			detailParts = append(detailParts, "credentialRef=(cleared)")
		}
	}
	if req.OutboundProxyId != nil {
		if *req.OutboundProxyId > 0 {
			detailParts = append(detailParts, "outboundProxyId="+strconv.FormatInt(*req.OutboundProxyId, 10))
		} else {
			detailParts = append(detailParts, "outboundProxyId=(direct)")
		}
	}
	if req.NegativeCacheTtlSeconds != nil {
		if *req.NegativeCacheTtlSeconds < 0 {
			detailParts = append(detailParts, "negativeCacheTtlSeconds=(inherit)")
		} else {
			detailParts = append(detailParts, "negativeCacheTtlSeconds="+strconv.Itoa(*req.NegativeCacheTtlSeconds))
		}
	}
	if req.Aliases != nil {
		detailParts = append(detailParts, "aliases="+strings.Join(*req.Aliases, ","))
	}
	// 治理字段只在请求显式带上时记账（显式 0 也要记：那是「改为不限 / 关闭」这一次变更）。
	if req.QuotaBytes != nil {
		detailParts = append(detailParts, "quotaBytes="+strconv.FormatInt(*req.QuotaBytes, 10))
	}
	if req.QuotaAssets != nil {
		detailParts = append(detailParts, "quotaAssets="+strconv.FormatInt(*req.QuotaAssets, 10))
	}
	if req.CacheRetentionDays != nil {
		detailParts = append(detailParts, "cacheRetentionDays="+strconv.Itoa(*req.CacheRetentionDays))
	}
	detail := strings.Join(detailParts, " ")
	h.AuditLog(c, "repo.update", "repository", name, name, detail, "ok")
	c.JSON(http.StatusOK, h.toRepo(repo, nil))
}

// RenameRepository 重命名仓库，仅管理员。
// 新名称需非空且未被任何仓库主名或别名占用；重命名后旧名自动转为别名，
// 旧链接与既有客户端仍可经 GetByName 解析到该仓库。
func (h *Handlers) RenameRepository(c *gin.Context, name RepoNameParam) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	var req RenameRepositoryRequest
	if !bindJSON(c, &req) {
		return
	}
	if strings.TrimSpace(req.NewName) == "" {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "新名称不能为空")
		return
	}
	repo, err := h.repos.Rename(name, req.NewName)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	h.AuditLog(c, "repo.rename", "repository", repo.Name, repo.Name, "oldName="+name+" newName="+repo.Name, "ok")
	c.JSON(http.StatusOK, h.toRepo(repo, nil))
}

// SetRepositoryOnline 设置仓库 online/offline 状态，仅管理员。
// online 为节点本地运维状态：不写复制变更日志（M-2），对端复制不会覆盖。
func (h *Handlers) SetRepositoryOnline(c *gin.Context, name RepoNameParam) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	var req SetRepositoryOnlineRequest
	if !bindJSON(c, &req) {
		return
	}
	if req.Online == nil {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "缺少 online 字段")
		return
	}
	online := *req.Online
	if err := h.repos.SetOnline(name, online); err != nil {
		writeDomainErr(c, err)
		return
	}
	repo, err := h.repos.Get(name)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	state := "offline"
	if online {
		state = "online"
	}
	h.AuditLog(c, "repo.online", "repository", name, name, "online="+state, "ok")
	c.JSON(http.StatusOK, h.toRepo(repo, nil))
}

// RecheckRepositoryConnection 手动重测仓库上游连接，仅管理员。
// 仅 online 的 proxy 仓库可重测：立即 HEAD 探测并更新 auto-block 状态，返回最新状态。
func (h *Handlers) RecheckRepositoryConnection(c *gin.Context, name RepoNameParam) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	if h.assets == nil {
		auth.WriteError(c, http.StatusInternalServerError, "internal_error", "连接探测未启用")
		return
	}
	repo, err := h.repos.Get(name)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	if repo.Type != "proxy" {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "仅 proxy 仓库可重测连接")
		return
	}
	if !repo.Online {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "仓库已离线，请先上线后再重测")
		return
	}
	cfg, err := repo.DecodeConfig()
	if err != nil || cfg.RemoteURL == "" {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "仓库未配置上游地址")
		return
	}
	h.AuditLog(c, "repo.recheck", "repository", name, name, "上游已配置", "ok")
	status := h.assets.RecheckConnection(repo.ID, cfg.RemoteURL)
	c.JSON(http.StatusOK, toAPIConnectionStatus(repo, status))
}

// DeleteRepository 删除仓库，仅管理员。
func (h *Handlers) DeleteRepository(c *gin.Context, name RepoNameParam, params DeleteRepositoryParams) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	var revision string
	if params.Revision != nil {
		if len(*params.Revision) != 64 {
			writeDomainErr(c, domain.ErrValidation)
			return
		}
		revision = *params.Revision
	}
	if err := h.repos.DeleteWithRevision(name, revision); err != nil {
		writeDomainErr(c, err)
		return
	}
	h.AuditLog(c, "repo.delete", "repository", name, name, "", "ok")
	c.Status(http.StatusNoContent)
}

// ListRepositoryAssets 列出仓库制品（分页，可按路径前缀过滤）：需对该仓库有 read 权限。
func (h *Handlers) ListRepositoryAssets(c *gin.Context, name RepoNameParam, params ListRepositoryAssetsParams) {
	if _, ok := h.requireRepoRead(c, name); !ok {
		return
	}
	prefix := ""
	if params.Prefix != nil {
		prefix = *params.Prefix
	}
	limit, offset := pageOffset(params.Page, params.PageSize)
	rows, total, err := h.repos.ListAssets(name, prefix, limit, offset)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	items := make([]AssetSummary, 0, len(rows))
	for i := range rows {
		items = append(items, toAPIAsset(&rows[i]))
	}
	c.JSON(http.StatusOK, AssetList{Items: items, Total: total})
}

// GetRepositoryUsage 返回仓库客户端接入片段（据 format/type 与对外基址组装）：需 read 权限。
func (h *Handlers) GetRepositoryUsage(c *gin.Context, name RepoNameParam) {
	principal, ok := h.requireRepoRead(c, name)
	if !ok {
		return
	}
	base := h.apiBaseURL(c)
	repo, snippets, err := h.repos.Usage(name, base, requestLang(c))
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	subject, err := h.subjectOf(principal)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	publish, err := h.repos.CanOfferPublish(repo, subject, principal != nil && principal.IsAdmin())
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	items := make([]UsageSnippet, 0, len(snippets))
	for _, s := range snippets {
		if s.Group == domain.UsageGroupPublish && !publish {
			continue
		}
		items = append(items, toAPIUsageSnippet(s))
	}
	address := domain.UsageURL(repo, base)
	c.Header("Cache-Control", "private, no-store")
	out := UsageInfo{Format: repo.Format, Type: repo.Type, Snippets: items, CanPublish: &publish, RepositoryUrl: &address}
	// 匿名详情页经 usage 端点取仓库基本信息，描述一并带出。
	if repo.Description != "" {
		desc := repo.Description
		out.Description = &desc
	}
	c.JSON(http.StatusOK, out)
}

// GetRepositoryAcl 读取仓库 ACL：需全局管理员或对该仓库有 admin 授权。
func (h *Handlers) GetRepositoryAcl(c *gin.Context, name RepoNameParam) {
	if _, ok := h.requireRepoAdmin(c, name); !ok {
		return
	}
	rows, err := h.repos.GetAcl(name)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	c.JSON(http.StatusOK, AclList{Items: aclEntries(rows)})
}

// SetRepositoryAcl 覆盖写入仓库 ACL：需全局管理员或对该仓库有 admin 授权。
func (h *Handlers) SetRepositoryAcl(c *gin.Context, name RepoNameParam) {
	if _, ok := h.requireRepoAdmin(c, name); !ok {
		return
	}
	var req PutAclRequest
	if !bindJSON(c, &req) {
		return
	}
	entries := make([]repository.Acl, 0, len(req.Items))
	for _, e := range req.Items {
		// 主体类型缺省为 user（契约 default），显式 group 才按组主体解释；
		// 两个 ID 按 subjectType 二选一，另一列留零（写库时显式置 NULL）。
		entry := repository.Acl{SubjectType: repository.SubjectTypeUser, Action: string(e.Action)}
		if e.SubjectType != nil && string(*e.SubjectType) == repository.SubjectTypeGroup {
			entry.SubjectType = repository.SubjectTypeGroup
			if e.SubjectGroupId == nil {
				auth.WriteError(c, http.StatusBadRequest, "bad_request", "组主体条目必须提供 subjectGroupId")
				return
			}
			entry.SubjectGroupID = *e.SubjectGroupId
		} else {
			if e.SubjectId == nil {
				auth.WriteError(c, http.StatusBadRequest, "bad_request", "用户主体条目必须提供 subjectId")
				return
			}
			entry.SubjectID = *e.SubjectId
		}
		entries = append(entries, entry)
	}
	rows, err := h.repos.SetAcl(name, entries)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	h.AuditLog(c, "acl.set", "acl", name, name, "entries="+strconv.Itoa(len(rows)), "ok")
	c.JSON(http.StatusOK, AclList{Items: aclEntries(rows)})
}

// requireRepoAdmin 要求主体对仓库有管理权：全局管理员或该仓库 admin ACL。
// 判定含主体所属用户组的授权：组被授 admin 等同于该组成员被授 admin。
func (h *Handlers) requireRepoAdmin(c *gin.Context, name RepoNameParam) (*auth.Principal, bool) {
	p, ok := requirePrincipal(c)
	if !ok {
		return nil, false
	}
	if p.IsAdmin() {
		return p, true
	}
	subject, err := h.subjectOf(p)
	if err != nil {
		writeDomainErr(c, err)
		return nil, false
	}
	allowed, err := h.repos.CanAccess(name, subject, repository.ActionAdmin)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			auth.WriteError(c, http.StatusNotFound, "not_found", "资源不存在")
			return nil, false
		}
		writeDomainErr(c, err)
		return nil, false
	}
	if !allowed {
		auth.WriteError(c, http.StatusForbidden, "forbidden", "无权管理该仓库 ACL")
		return nil, false
	}
	return p, true
}

// requireRepoRead 要求主体对仓库有读权限：全局管理员、public 仓库（含匿名）或该仓库 read/write/admin ACL。
// 采用可选鉴权：public 仓库允许匿名读；私有仓库匿名 401、已认证但越权 403，与协议层放行策略一致。
// 已认证主体的判定含其所属用户组的授权。
func (h *Handlers) requireRepoRead(c *gin.Context, name RepoNameParam) (*auth.Principal, bool) {
	p, authed := auth.PrincipalFrom(c)
	if authed && p.IsAdmin() {
		return p, true
	}
	// 未认证即匿名：匿名不属于任何组，故主体恒为「无用户、无组」。
	subject, err := h.subjectOf(p)
	if err != nil {
		writeDomainErr(c, err)
		return nil, false
	}
	allowed, err := h.repos.CanAccess(name, subject, repository.ActionRead)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			auth.WriteError(c, http.StatusNotFound, "not_found", "资源不存在")
			return nil, false
		}
		writeDomainErr(c, err)
		return nil, false
	}
	if !allowed {
		if !authed {
			auth.WriteError(c, http.StatusUnauthorized, "unauthenticated", "未认证或凭据无效")
		} else {
			auth.WriteError(c, http.StatusForbidden, "forbidden", "无权访问该仓库")
		}
		return nil, false
	}
	return p, true
}

// apiBaseURL 返回对外基址（scheme + host），供使用片段拼接客户端地址。
// 配置了 publicURL（对外 CDN 域名）则优先使用，隐藏源站地址；
// 改为优先读 setting（web 可运行时修改），未配置回退启动值 / 请求推断。
func (h *Handlers) apiBaseURL(c *gin.Context) string {
	if h.settings != nil {
		if u := h.settings.PublicURL(); u != "" {
			return u
		}
	}
	if h.publicURL != "" {
		return h.publicURL
	}
	return auditctx.RequestOrigin(c.Request)
}

// CleanupEmptyMavenArtifacts 清理 Maven 仓库中无 jar 的 GAV 目录。
// 非契约端点，经 WithProtocolRoutes 注册。
//
// 这是唯一的「批量物理删除」运维入口，必须留痕（成功与失败都记 repo.cleanup）；
// 响应体形状保持不变（{"deleted": n}），审计只发生在服务端。
func (h *Handlers) CleanupEmptyMavenArtifacts(c *gin.Context) {
	name := c.Param("name")
	if _, ok := h.requireRepoAdmin(c, name); !ok {
		return
	}
	deleted, err := h.repos.CleanupEmptyMavenArtifacts(name)
	if err != nil {
		// 先写响应再记审计：审计条目里的 statusCode 取的是已写出的状态码，
		// 这样失败留痕能和调用方真正看到的 4xx/409 对上。
		writeDomainErr(c, err)
		h.AuditLog(c, "repo.cleanup", "repository", name, name, "deleted=0 reason="+cleanupFailureReason(err), "failed")
		return
	}
	h.AuditLog(c, "repo.cleanup", "repository", name, name, "deleted="+strconv.Itoa(deleted), "ok")
	c.JSON(http.StatusOK, gin.H{"deleted": deleted})
}

// cleanupFailureReason 把清理失败归一为稳定的短原因，供审计 detail 使用。
// 刻意不复用错误原文：底层错误可能带数据库位置或文件系统路径，而审计条目是要长期保留、
// 并对管理员可见的，不该落盘这类环境信息。取值对应 writeDomainErr 的错误码分类。
func cleanupFailureReason(err error) string {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return "not_found"
	case errors.Is(err, domain.ErrValidation):
		return "format_unsupported"
	case errors.Is(err, domain.ErrFormatDisabled):
		return "format_disabled"
	case errors.Is(err, domain.ErrOperationLimit):
		return "operation_limit"
	case errors.Is(err, domain.ErrConflict):
		return "conflict"
	default:
		return "internal_error"
	}
}

// ListPublicRepositories 匿名可读仓库列表（无需认证）：public ∪ anonymous 主体
// 被授 read 的仓库。全局开关关闭时 401。
// 响应附带 pinnedNames（全局置顶且匿名可读的仓库名），使**公开页也能展示置顶**。
// 路径已在契约内（api/openapi.yaml /api/v1/public/repositories），由生成的
// ServerInterfaceWrapper 注册，此处实现接口方法。
func (h *Handlers) ListPublicRepositories(c *gin.Context) {
	if !h.anonymousAllowed(c) {
		return
	}
	list, err := h.publicRepositoryList()
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	c.JSON(http.StatusOK, list)
}

// publicRepositoryList 计算公开仓库列表：public ∪ 匿名主体被授 read 的仓库，附带
// 匿名可读的全局置顶名（顺序即置顶顺序）。
// 匿名访问全局开关由调用方判定：ListPublicRepositories 关闭时写 401，
// PublicRepositorySnapshot 则把开关状态一并交给调用方（根路径着陆页）。
func (h *Handlers) publicRepositoryList() (PublicRepositoryList, error) {
	rows, statsMap, err := h.listAllRepositories("", "")
	if err != nil {
		return PublicRepositoryList{}, err
	}
	// 一次批量判定匿名主体的可读集合，取代原先逐仓 CanAccessResolved（N 个仓库 N 次查询）。
	// 匿名主体恒不属于任何组；判定顺序（匿名开关 → 公开放行 → ACL）由 ReadableRepoIDs
	// 内部单点保证，与 canAccessAnonymous 等价。
	readable, err := h.repos.ReadableRepoIDs(rows, repository.AnonymousSubject())
	if err != nil {
		return PublicRepositoryList{}, err
	}
	items := make([]Repository, 0, len(rows))
	for i := range rows {
		if !readable[rows[i].ID] {
			continue
		}
		stats := statsMap[rows[i].ID]
		items = append(items, toAPIRepository(&rows[i], &stats))
	}
	pinnedNames, err := h.globalPinnedNames()
	if err != nil {
		return PublicRepositoryList{}, err
	}
	return PublicRepositoryList{Items: items, Total: len(items), PinnedNames: pinnedNames}, nil
}

// PublicRepositorySnapshot 返回公开仓库快照与匿名访问全局开关状态，供根路径着陆页复用，
// 口径与 GET /api/v1/public/repositories 完全一致。
// 第二个返回值表示匿名访问全局开关是否开启：关闭时返回零值列表与 false，且不查询仓库
// （既省掉无谓查询，也避免调用方误用未经开关约束的列表）。
// 查询失败返回错误；此时第二个返回值是已读到的开关状态（开关本身读取失败时为 false，
// 因为无法确认可以匿名列出仓库）。
func (h *Handlers) PublicRepositorySnapshot() (PublicRepositoryList, bool, error) {
	enabled, err := h.settings.AnonymousAccessEnabled()
	if err != nil {
		return PublicRepositoryList{}, false, err
	}
	if !enabled {
		return PublicRepositoryList{}, false, nil
	}
	list, err := h.publicRepositoryList()
	if err != nil {
		return PublicRepositoryList{}, true, err
	}
	return list, true, nil
}

// anonymousAllowed 校验匿名访问全局开关；关闭则写 401 并返回 false。
func (h *Handlers) anonymousAllowed(c *gin.Context) bool {
	enabled, err := h.settings.AnonymousAccessEnabled()
	if err != nil {
		writeDomainErr(c, err)
		return false
	}
	if !enabled {
		auth.WriteError(c, http.StatusUnauthorized, "unauthenticated", "匿名访问已关闭")
		return false
	}
	return true
}

// ListRepositoryTree 按目录懒加载：返回仓库指定前缀下当前层的目录和文件。
// 非契约端点，经 WithProtocolRoutes 注册。
func (h *Handlers) ListRepositoryTree(c *gin.Context) {
	name := c.Param("name")
	if _, ok := h.requireRepoRead(c, name); !ok {
		return
	}
	prefix := c.Query("prefix")
	entry, err := h.repos.ListDirectory(name, prefix)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	type fileItem struct {
		Path          string `json:"path"`
		Size          int64  `json:"size"`
		Hash          string `json:"hash"`
		Sha1          string `json:"sha1,omitempty"`
		Md5           string `json:"md5,omitempty"`
		ContentType   string `json:"contentType,omitempty"`
		CreatedAt     string `json:"createdAt,omitempty"`
		UpdatedAt     string `json:"updatedAt"`
		DownloadCount int64  `json:"downloadCount"` // 累计完整下载次数（原始口径）
	}
	// 本层文件批量取下载计数（单次 IN 查询；空层不发起查询）。
	// 仓库名解析为「主名 ∪ 别名」集合，使经别名访问的下载记数并入主名。
	var counts map[string]int64
	if h.assetDownloads != nil {
		names, err := h.resolveRepoNameSet(name)
		if err != nil {
			writeDomainErr(c, err)
			return
		}
		paths := make([]string, 0, len(entry.Files))
		for _, f := range entry.Files {
			paths = append(paths, f.Path)
		}
		counts, err = h.assetDownloads.SumPaths(names, paths)
		if err != nil {
			writeDomainErr(c, err)
			return
		}
	}
	files := make([]fileItem, 0, len(entry.Files))
	for _, f := range entry.Files {
		files = append(files, fileItem{
			Path:          f.Path,
			Size:          f.Size,
			Hash:          f.BlobHash,
			Sha1:          f.Sha1,
			Md5:           f.Md5,
			ContentType:   f.ContentType,
			CreatedAt:     f.CreatedAt,
			UpdatedAt:     f.UpdatedAt,
			DownloadCount: counts[f.Path],
		})
	}
	dirs := entry.Dirs
	if dirs == nil {
		dirs = []string{}
	}
	c.JSON(http.StatusOK, gin.H{"directories": dirs, "files": files})
}

// RepositoryDownloadTrendResponse 是仓库详情页「下载趋势 + 仓库总下载」的响应。
// Trend 为补零后的连续桶序列（前端折线直接可画）；TotalDownloadCount 是仓库全时段
// 累计下载（**原始口径**，与树节点 downloadCount 列同口径，不受 from/to 约束）。
type RepositoryDownloadTrendResponse struct {
	From               time.Time            `json:"from"`
	To                 time.Time            `json:"to"`
	EffectiveBucket    ObservabilityBucket  `json:"effectiveBucket"`
	TotalDownloadCount int64                `json:"totalDownloadCount"`
	Trend              []DownloadTrendPoint `json:"trend"`
}

// GetRepositoryDownloadTrend 返回仓库详情页的下载趋势与仓库总下载（原始累计口径）。
// 非契约端点，经 WithProtocolRoutes 注册，与 ListRepositoryTree 同级同风格——tree 不在契约内，
// 故本端点路径同样不入契约；响应结构已收口至 openapi.yaml components/schemas 的
// RepositoryDownloadTrendResponse（供文档与前端类型，路径仅此处手写注册）。
// 权限：与树一致走 requireRepoRead —— 仓库详情页匿名也可见制品树与 downloadCount，
// 本端点只暴露仓库级聚合时序，不含来源 IP / UA 明文，故不高于树的读权限；
// 私有仓匿名仍 401、非授权主体 403（由 requireRepoRead 统一判定）。
func (h *Handlers) GetRepositoryDownloadTrend(c *gin.Context) {
	name := c.Param("name")
	if _, ok := h.requireRepoRead(c, name); !ok {
		return
	}
	// requireRepoRead 的管理员快捷分支不校验仓库存在性（tree 端点由 ListDirectory 兜底
	// 404）；本端点只查下载计量表，故显式补一次存在性查询，避免对不存在的仓库
	// 返回「全零趋势 200」的错觉。非管理员分支已由 requireRepoRead 查过，此处幂等。
	// 用匿名主体探测：不因调用者身份而异，只回答「这个仓库是否存在」。
	if _, err := h.repos.CanAccess(name, repository.AnonymousSubject(), repository.ActionRead); err != nil {
		writeDomainErr(c, err)
		return
	}
	from, to, ok := observabilityRangeQuery(c)
	if !ok {
		return
	}
	if h.assetDownloads == nil {
		// 下载计量仓储未接线时返回 409，不伪造 0 计数的空趋势。
		authWriteUnavailable(c)
		return
	}
	// 仓库名（可能是别名）解析为「主名 ∪ 别名」集合：重命名后按主名检索也要并入记在
	// 旧名（现为别名）下的下载，避免同一逻辑仓库的下载数在趋势与总计里被拆分。
	names, err := h.resolveRepoNameSet(name)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	bucket := operationsBucket(from, to)
	rows, err := h.assetDownloads.DownloadTrendForRepo(names, from, to, bucket)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	total, err := h.assetDownloads.SumByRepo(names)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	values := make(map[time.Time]int64, len(rows))
	for _, row := range rows {
		start, parseErr := time.Parse(time.RFC3339, row.Bucket)
		if parseErr != nil {
			continue
		}
		values[truncateOperationsBucket(start, bucket)] = row.Count
	}
	response := RepositoryDownloadTrendResponse{
		From: from, To: to, EffectiveBucket: ObservabilityBucket(bucket),
		TotalDownloadCount: total,
		Trend:              zeroFilledDownloadTrendPoints(values, from, to, bucket),
	}
	c.JSON(http.StatusOK, response)
}

// SearchAssets 全局跨仓库制品搜索。
// 非契约端点，经 WithProtocolRoutes 注册。
func (h *Handlers) SearchAssets(c *gin.Context) {
	q := c.Query("q")
	if q == "" {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "搜索关键词不能为空")
		return
	}
	page := parseSearchPage(c.Query("page"))
	if c.Query("group_by") == domain.SearchGroupByPackage {
		page = parsePackagePage(c.Query("page"))
	}
	pageSize := parseSearchPageSize(c.Query("page_size"))
	limit := pageSize
	offset := (page - 1) * pageSize

	// 排序参数白名单（非法值静默回落默认 path asc）
	sort := c.Query("sort")
	switch sort {
	case "name", "repo", "path", "size", "updated":
	default:
		sort = ""
	}
	// 分组维度：缺省 file——仓库内搜索依赖 path asc 的文件级结果建树，
	// 因此**默认值不能变**。package 只在结果页显式请求时启用。
	groupBy := c.Query("group_by")
	if groupBy != domain.SearchGroupByPackage {
		groupBy = domain.SearchGroupByFile
	}
	order := c.Query("order")
	relevanceRequested := order == "relevance"
	switch {
	case relevanceRequested && groupBy == domain.SearchGroupByPackage:
		// 包相关度在查询时计算，文件级 items 仍按
		// path asc 分页——relevance 需要全量候选集，而分页是无状态的，两者只能解耦。
		sort, order = "", "asc"
	case relevanceRequested:
		// 文件模式下 relevance 没有可下推的 SQL 排序键（相关度只能在全量候选集上算），
		// 因此退化为 path asc。这里必须**同时清掉 sort**：只改 order 会让
		// `sort=size&order=relevance` 实际按 size 升序返回，与文档承诺的 path asc 不符。
		sort, order = "", "asc"
	case order == "desc":
		order = "desc"
	default:
		order = "asc"
	}

	// 解析主体（可能匿名）；匿名受全局开关约束
	p, authed := auth.PrincipalFrom(c)
	if !authed && !h.anonymousAllowed(c) {
		return
	}
	var subjectID int64
	var isAdmin bool
	if authed {
		subjectID = p.UserID
		isAdmin = p.IsAdmin()
	}

	// 仓库范围过滤（下推到服务层，保证 total 精确）
	repoFilter := c.Query("repository")
	if repoFilter != "" {
		// 单仓库内搜索：先检查读权限（含主体所属用户组的授权）。
		//
		// **口径：无权限与仓库不存在必须返回同一个响应。**
		//
		// CanAccess 对「仓库不存在」返回 ErrNotFound、对「存在但无权」返回 (false, nil)。
		// 若把两者分别映射成 404 与 401/403，调用方只要反复改动 repository= 参数就能把
		// 二者区分开，从而枚举出实例上有哪些私有仓库存在——这是一条匿名可达的信息泄漏
		// 路径，且与 suggest 立的口径直接冲突（可读集合为空时返回空结果，绝不 403：
		// 403 会把「这里存在一个你看不到的仓库」泄漏出去）。
		//
		// 因此非管理员 / 匿名一律 **404 not_found**，与「仓库不存在」不可区分：
		// 选 404 而不是一律 403，是因为 404 是「你看不到任何东西」的中性回答，
		// 而 403 本身就承认了资源存在（这正是上面要消除的信号）。
		// 只有管理员例外——他本就搜得到全部仓库，不存在可泄漏的差异，故按原错误映射走。
		subject, err := h.subjectOf(p)
		if err != nil {
			writeDomainErr(c, err)
			return
		}
		allowed, err := h.repos.CanAccess(repoFilter, subject, repository.ActionRead)
		switch {
		case isAdmin:
			if err != nil {
				writeDomainErr(c, err)
				return
			}
		case err != nil && !errors.Is(err, domain.ErrNotFound):
			// 真正的内部故障（数据库不可用等）：照实上抛。它与「仓库是否存在」无关，
			// 不构成枚举信号，伪装成 404 只会把故障藏起来。
			writeDomainErr(c, err)
			return
		case err != nil || !allowed:
			// 仓库不存在 / 存在但无权：同一个响应，不可区分。
			auth.WriteError(c, http.StatusNotFound, "not_found", "资源不存在")
			return
		}
	}

	// 超时预算由领域层统一施加：这里只把请求上下文（含客户端断开即取消）
	// 传下去，不再额外套一层 deadline，避免双层 deadline 让报错语义混乱。
	var out *domain.SearchOutput
	var err error
	if groupBy == domain.SearchGroupByPackage {
		opts := repository.CatalogOptions{
			BySource:      c.Query("package_scope") == "repository",
			HideSnapshots: c.Query("hide_snapshots") == "true",
			Kind:          c.Query("package_kind"), Coordinate: c.Query("coordinate"), Version: c.Query("package_version"),
			Sources: c.QueryArray("source"), MemberPage: parsePackagePage(c.Query("member_page")),
		}
		out, err = h.repos.SearchPackagePage(c.Request.Context(), q, repoFilter, subjectID, isAdmin, sort, order, limit, offset, opts)
	} else {
		out, err = h.repos.SearchAssets(c.Request.Context(), q, repoFilter, subjectID, isAdmin, sort, order, limit, offset)
	}
	if err != nil {
		writeDomainErr(c, err)
		return
	}

	type searchItem struct {
		Repository string `json:"repository"`
		Path       string `json:"path"`
		Size       int64  `json:"size"`
		Hash       string `json:"hash"`
		// Sha1 是纯追加键：结果详情面板要用它做校验和展示，老客户端忽略即可。
		Sha1      string `json:"sha1"`
		UpdatedAt string `json:"updatedAt"`
	}
	type searchFacet struct {
		Repository string `json:"repository"`
		Count      int    `json:"count"`
	}
	items := make([]searchItem, 0, len(out.Items))
	for _, r := range out.Items {
		items = append(items, searchItem{
			Repository: r.RepoName,
			Path:       r.Asset.Path,
			Size:       r.Asset.Size,
			Hash:       r.Asset.BlobHash,
			Sha1:       r.Asset.Sha1,
			UpdatedAt:  r.Asset.UpdatedAt,
		})
	}
	facets := make([]searchFacet, 0, len(out.Facets))
	for _, f := range out.Facets {
		facets = append(facets, searchFacet{Repository: f.RepoName, Count: f.Count})
	}
	response := gin.H{"items": items, "total": out.Total, "facets": facets}
	// package 模式才追加聚合字段：`group_by=file`（缺省）下响应形状与改造前逐字段一致，
	// 只多出 items[].sha1 这个纯追加键。
	if groupBy == domain.SearchGroupByPackage {
		response["packageTotal"] = out.PackageTotal
		response["packages"] = toAPISearchPackages(out.Packages)
		response["aggregation"] = gin.H{
			"scanned":   out.Aggregation.Scanned,
			"truncated": out.Aggregation.Truncated,
		}
		// 排序在整个包集合上生效，分页后不得在客户端再次改变顺序。
		if sort == "" {
			response["appliedOrder"] = "relevance"
		} else {
			response["appliedOrder"] = order
		}
		if c.Query("package_scope") == "repository" || c.Query("member_page") != "" {
			response["memberPageSize"] = repository.MemberPageSize
		}
	} else if relevanceRequested {
		// relevance 在 file 模式下静默回落 path asc（§3.5），回告实际生效的排序值，
		// 免得前端"以为在按相关度排"。
		response["appliedOrder"] = order
	}
	c.JSON(http.StatusOK, response)
}

// toAPISearchPackages 把领域层的聚合结果转成响应结构。
// files 一律输出为数组（无文件时是 []，不是 null），前端不必区分两种空值形态。
func toAPISearchPackages(pkgs []domain.SearchPackage) []searchPackage {
	out := make([]searchPackage, 0, len(pkgs))
	for _, p := range pkgs {
		versions := make([]searchPackageVersion, 0, len(p.Versions))
		for _, v := range p.Versions {
			versions = append(versions, searchPackageVersion{
				Version:         v.Version,
				Precision:       v.Precision,
				FileCount:       v.FileCount,
				Size:            v.Size,
				LatestUpdatedAt: v.LatestUpdatedAt,
				Files:           toAPISearchPackageFiles(v.Files),
			})
		}
		out = append(out, searchPackage{
			Coordinate:      p.Coordinate,
			Kind:            p.Kind,
			Repositories:    append([]string{}, p.Repositories...),
			VersionCount:    p.VersionCount,
			FileCount:       p.FileCount,
			BestPrecision:   p.BestPrecision,
			LatestUpdatedAt: p.LatestUpdatedAt,
			TopVersion:      p.TopVersion,
			Versions:        versions,
			Files:           toAPISearchPackageFiles(p.Files),
		})
	}
	return out
}

// toAPISearchPackageFiles 转换文件级明细。
func toAPISearchPackageFiles(files []domain.PackageFile) []searchPackageFile {
	out := make([]searchPackageFile, 0, len(files))
	for _, f := range files {
		out = append(out, searchPackageFile{
			Name:       f.Name,
			Path:       f.Path,
			Repository: f.Repository,
			Size:       f.Size,
			Sha1:       f.Sha1,
			UpdatedAt:  f.UpdatedAt,
			FileKind:   f.FileKind,
		})
	}
	return out
}

// searchPackage 是响应 packages[] 的单个包节点。
//
// files 只在 kind=file 的「无坐标」伪包上出现：规格 §3.2 要求这类条目跳过版本层、
// 文件直接挂在包下，因此需要包级 files 承载它们。有坐标的包（maven / npm）没有这个键——
// 它们的文件都在 versions[].files 里，多输出一个空数组只会偏离规格的 JSON 形状。
type searchPackage struct {
	Coordinate      string                 `json:"coordinate"`
	Kind            string                 `json:"kind"`
	Repositories    []string               `json:"repositories"`
	VersionCount    int                    `json:"versionCount"`
	FileCount       int                    `json:"fileCount"`
	BestPrecision   string                 `json:"bestPrecision"`
	LatestUpdatedAt string                 `json:"latestUpdatedAt"`
	TopVersion      string                 `json:"topVersion"`
	Versions        []searchPackageVersion `json:"versions"`
	Files           []searchPackageFile    `json:"files,omitempty"`
}

// searchPackageVersion 是响应 packages[].versions[] 的单个版本组。
type searchPackageVersion struct {
	Version         string              `json:"version"`
	Precision       string              `json:"precision"`
	FileCount       int                 `json:"fileCount"`
	Size            int64               `json:"size"`
	LatestUpdatedAt string              `json:"latestUpdatedAt"`
	Files           []searchPackageFile `json:"files"`
}

// searchPackageFile 是响应 packages[].versions[].files[] 的单个文件行。
type searchPackageFile struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	Repository string `json:"repository"`
	Size       int64  `json:"size"`
	Sha1       string `json:"sha1"`
	UpdatedAt  string `json:"updatedAt"`
	FileKind   string `json:"fileKind"`
}

// parseIntQuery 尝试将字符串解析为 int。
// 搜索分页参数口径：非法/非正数回落默认；**超上限夹取到上限**。
// 关键回归（仓库内搜索「只搜到前几个结果」的根因）：此前实现为「n <= 100 才采纳，
// 否则整个忽略」——请求 200 条会被静默丢弃、回落默认 20 条，调用方与用户都无任何信号。
const (
	searchPageSizeDefault = 20
	searchPageSizeMax     = 100
	// 文件模式和既有分页辅助函数维持契约上界。
	searchPageMax = 10000
)

func parseSearchPageSize(raw string) int {
	if raw == "" {
		return searchPageSizeDefault
	}
	n, err := parseIntQuery(raw)
	if err != nil || n <= 0 {
		return searchPageSizeDefault
	}
	if n > searchPageSizeMax {
		return searchPageSizeMax
	}
	return n
}

// 包页及成员页必须能进入第 10001 页，仍保证 offset 乘法不溢出。
func parsePackagePage(raw string) int {
	n, err := parseIntQuery(raw)
	if err != nil || n <= 0 {
		return 1
	}
	return min(n, int(^uint(0)>>1)/max(searchPageSizeMax, repository.MemberPageSize))
}

// parseSearchPage 解析页码：非法/非正数回落第 1 页，超上限夹取到 searchPageMax。
// 口径与 parseSearchPageSize 保持一致（夹取而非 400），避免两个分页参数两套脾气。
func parseSearchPage(raw string) int {
	if raw == "" {
		return 1
	}
	n, err := parseIntQuery(raw)
	if err != nil || n <= 0 {
		return 1
	}
	if n > searchPageMax {
		return searchPageMax
	}
	return n
}

func parseIntQuery(s string) (int, error) {
	var n int
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}

// aclEntries 把行模型批量转为契约 AclEntry。
func aclEntries(rows []repository.Acl) []AclEntry {
	items := make([]AclEntry, 0, len(rows))
	for _, a := range rows {
		items = append(items, toAPIAcl(a))
	}
	return items
}
