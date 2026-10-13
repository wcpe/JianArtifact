// npm registry 级端点：挂在 registry 基址 `/npm/:repo/` 下、路径以 `-/`
// 开头的标准端点——ping / whoami / login / dist-tag / search / audit 兜底，以及
// unpublish 系列（修订写与删除，路径不以 `-/` 开头但同属本文件职责）。
//
// 设计要点：
//   - login（PUT /-/user/org.couchdb.user:<name>）验证用户名+口令后签发真 API Token
//     （复用 TokenService，后台可见可吊销）；npm≥9 默认 web 登录流 POST /-/v1/login
//     得到 404 后自动回落本 legacy 流。
//   - unpublish 走 npm 客户端三步流：修订 PUT 替换写 packument → DELETE 单 tarball
//     → 整包 DELETE；均需 write 权限且限 hosted 仓库。
//   - audit 端点固定返回空报告（本系统无漏洞库），消除 install 时客户端告警。
package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// npmInstallMediaType 是 abbreviated packument 的媒体类型（install 加速）。
const npmInstallMediaType = "application/vnd.npm.install-v1+json"

// registryGet 分派 GET/HEAD 的 registry 级端点。
func (h *NpmHandler) registryGet(c *gin.Context, repoName, rest string) {
	switch rest {
	case "-/ping":
		c.JSON(http.StatusOK, gin.H{})
	case "-/whoami":
		p, ok := auth.PrincipalFrom(c)
		if !ok {
			writeUnauthorized(c)
			return
		}
		c.JSON(http.StatusOK, gin.H{"username": p.Username})
	case "-/v1/search":
		h.registrySearch(c, repoName)
	default:
		if pkg, tag, ok := splitDistTags(rest); ok && tag == "" {
			h.distTagsGet(c, repoName, pkg)
			return
		}
		auth.WriteError(c, http.StatusNotFound, "not_found", "资源不存在")
	}
}

// registryPut 分派 PUT 的 registry 级端点（login / dist-tag 写）。
func (h *NpmHandler) registryPut(c *gin.Context, repoName, rest string) {
	if strings.HasPrefix(rest, "-/user/org.couchdb.user:") {
		h.registryLogin(c)
		return
	}
	if pkg, tag, ok := splitDistTags(rest); ok && tag != "" {
		h.distTagPut(c, repoName, pkg, tag)
		return
	}
	auth.WriteError(c, http.StatusNotFound, "not_found", "资源不存在")
}

// registryPost 分派 POST 的 registry 级端点（audit 兜底）。
// /-/v1/login 不实现，走 default 404：npm≥9 会自动回落 legacy adduser 流。
func (h *NpmHandler) registryPost(c *gin.Context, repoName, rest string) {
	switch rest {
	case "-/npm/v1/security/advisories/bulk":
		if !h.authorize(c, repoName, "read") {
			return
		}
		c.JSON(http.StatusOK, gin.H{})
	case "-/npm/v1/security/audits/quick":
		if !h.authorize(c, repoName, "read") {
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"actions":    []any{},
			"advisories": gin.H{},
			"muted":      []any{},
			"metadata": gin.H{
				"vulnerabilities": gin.H{
					"info": 0, "low": 0, "moderate": 0, "high": 0, "critical": 0,
				},
				"dependencies":         0,
				"devDependencies":      0,
				"optionalDependencies": 0,
				"totalDependencies":    0,
			},
		})
	default:
		auth.WriteError(c, http.StatusNotFound, "not_found", "资源不存在")
	}
}

// registryDelete 分派 DELETE 的 registry 级端点（dist-tag 删除）。
func (h *NpmHandler) registryDelete(c *gin.Context, repoName, rest string) {
	if pkg, tag, ok := splitDistTags(rest); ok && tag != "" {
		h.distTagDelete(c, repoName, pkg, tag)
		return
	}
	auth.WriteError(c, http.StatusNotFound, "not_found", "资源不存在")
}

// registryLogin 处理 npm login/adduser（legacy 流）：验证用户名+口令后签发
// API Token 返回，npm 自动写入 .npmrc；口令错误 401（不带 Basic 质询）。
func (h *NpmHandler) registryLogin(c *gin.Context) {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		auth.WriteError(c, http.StatusBadRequest, "invalid_body", "读取请求体失败")
		return
	}
	var req struct {
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	if jerr := json.Unmarshal(body, &req); jerr != nil || req.Name == "" || req.Password == "" {
		auth.WriteError(c, http.StatusBadRequest, "invalid_body", "用户名与口令不能为空")
		return
	}
	p, err := h.store.PrincipalByPassword(req.Name, req.Password)
	if err != nil {
		auth.WriteError(c, http.StatusUnauthorized, "unauthenticated", "用户名或口令错误")
		return
	}
	p.Protocol = true
	plaintext, _, err := h.tokens.CreateForPrincipal(c.Request.Context(), p, "npm login "+req.Name+"@"+time.Now().Format("2006-01-02 15:04"))
	if err != nil {
		// 只记错误值，令牌明文绝不出现在日志里（明文仅经响应体回给客户端一次）。
		logInternalError(c, "签发 npm 登录令牌", err)
		auth.WriteError(c, http.StatusInternalServerError, "internal", "内部错误")
		return
	}
	c.JSON(http.StatusCreated, gin.H{
		"ok":    true,
		"id":    "org.couchdb.user:" + req.Name,
		"token": plaintext,
	})
}

// splitDistTags 解析 dist-tags 路径：`-/package/<pkg>/dist-tags[/<tag>]`。
// pkg 可含 `/`（scoped 包 @scope/name），故以最后一个 `/dist-tags` 分隔。
func splitDistTags(rest string) (pkg, tag string, ok bool) {
	const prefix = "-/package/"
	if !strings.HasPrefix(rest, prefix) {
		return "", "", false
	}
	rest = rest[len(prefix):]
	idx := strings.LastIndex(rest, "/dist-tags")
	if idx <= 0 {
		return "", "", false
	}
	pkg = rest[:idx]
	tail := rest[idx+len("/dist-tags"):]
	switch {
	case tail == "":
		return pkg, "", true
	case strings.HasPrefix(tail, "/") && len(tail) > 1:
		return pkg, tail[1:], true
	default:
		return "", "", false
	}
}

// distTagsGet 返回包的 dist-tags 映射（`npm dist-tag ls`）。
func (h *NpmHandler) distTagsGet(c *gin.Context, repoName, pkg string) {
	if !h.authorize(c, repoName, "read") {
		return
	}
	doc, ok := h.loadPackument(c, repoName, pkg)
	if !ok {
		return
	}
	tags := subMap(doc, "dist-tags")
	if tags == nil {
		tags = map[string]any{}
	}
	c.JSON(http.StatusOK, tags)
}

// distTagPut 新增/更新标签（`npm dist-tag add`）：body 为版本号 JSON 字符串，
// 版本必须已存在于 versions。
func (h *NpmHandler) distTagPut(c *gin.Context, repoName, pkg, tag string) {
	if !h.authorize(c, repoName, repository.ActionPublish) {
		return
	}
	if !h.requireHosted(c, repoName) {
		return
	}
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		auth.WriteError(c, http.StatusBadRequest, "invalid_body", "读取请求体失败")
		return
	}
	var version string
	if jerr := json.Unmarshal(body, &version); jerr != nil || version == "" {
		auth.WriteError(c, http.StatusBadRequest, "invalid_body", "请求体须为版本号 JSON 字符串")
		return
	}
	doc, ok := h.loadPackument(c, repoName, pkg)
	if !ok {
		return
	}
	if _, exists := subMap(doc, "versions")[version]; !exists {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "版本不存在："+version)
		return
	}
	ensureMap(doc, "dist-tags")[tag] = version
	if !h.savePackument(c, repoName, pkg, doc) {
		return
	}
	c.JSON(http.StatusCreated, gin.H{"ok": true})
}

// distTagDelete 删除标签（`npm dist-tag rm`）；latest 拒删。
func (h *NpmHandler) distTagDelete(c *gin.Context, repoName, pkg, tag string) {
	if !h.authorize(c, repoName, repository.ActionPublish) {
		return
	}
	if !h.requireHosted(c, repoName) {
		return
	}
	if tag == "latest" {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "latest 标签不可删除")
		return
	}
	doc, ok := h.loadPackument(c, repoName, pkg)
	if !ok {
		return
	}
	tags := subMap(doc, "dist-tags")
	if _, exists := tags[tag]; !exists {
		auth.WriteError(c, http.StatusNotFound, "not_found", "标签不存在："+tag)
		return
	}
	delete(tags, tag)
	if !h.savePackument(c, repoName, pkg, doc) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// unpublishRevPut 处理 `npm unpublish <pkg>@<ver>` 的修订写。npm 客户端随后会
// 单独 DELETE tarball，因此此阶段只校验并确认请求，不得单独修改 packument。
func (h *NpmHandler) unpublishRevPut(c *gin.Context, repoName, pkg string) {
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		auth.WriteError(c, http.StatusBadRequest, "invalid_body", "读取请求体失败")
		return
	}
	var doc map[string]any
	if jerr := json.Unmarshal(body, &doc); jerr != nil {
		auth.WriteError(c, http.StatusBadRequest, "invalid_body", "请求体非合法 JSON")
		return
	}
	if doc == nil {
		auth.WriteError(c, http.StatusBadRequest, "invalid_body", "请求体必须为 JSON 对象")
		return
	}
	c.JSON(http.StatusCreated, gin.H{"ok": true})
}

// unpublishTarball 在 unpublish 单版本最后一步按 tarball 路径解析唯一逻辑版本，
// 将 packument 更新、tarball 删除、审计与 v2 operation 合入同一原子事务。
func (h *NpmHandler) unpublishTarball(c *gin.Context, repoName, pkg, file string) {
	result, err := h.assets.ApplyOperation(repoName, domain.AssetOperation{
		Action: domain.AssetOperationDelete,
		Targets: []domain.AssetOperationTarget{{
			Type: domain.AssetTargetAssetPath,
			Path: pkg + "/-/" + file,
		}},
		Audit: h.nativeOperationAudit(c, "npm.unpublish", repoName),
	})
	if err != nil {
		writeAssetErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "operationId": result.OperationID})
}

// unpublishPackage 整包删除（`npm unpublish <pkg> --force`）：删 packument 与全部 tarball。
func (h *NpmHandler) unpublishPackage(c *gin.Context, repoName, pkg string) {
	result, err := h.assets.ApplyOperation(repoName, domain.AssetOperation{
		Action:  domain.AssetOperationDelete,
		Targets: []domain.AssetOperationTarget{{Type: domain.AssetTargetNpmPackage, Path: pkg}},
		Audit:   h.nativeOperationAudit(c, "npm.unpublish", repoName),
	})
	if err != nil {
		writeAssetErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "operationId": result.OperationID})
}

// registrySearch 处理 `npm search`（GET /-/v1/search?text=&size=&from=）：
// 在本仓（group 则各成员）packument 中按路径子串检索，组装 npm 标准响应。
//
// 成员聚合的**正常路径**是一条语句：原实现对每个成员循环调用完整的 SearchAssets——成员越多
// 越慢（每个成员各跑 COUNT + 分页 SELECT + facet 聚合，还要再算一遍可搜范围与仓库名映射），
// 且每次都把 `from+size` 行拉回内存再去重。现在把成员仓库 ID 集合交给 SearchPerRepoByFilter，
// 由 SQL 按成员分别取前 `from+size` 条（窗口函数），Go 侧只做去重与 packument 解析。
//
// 但合并查询**不能是唯一路径**：单条语句只共享一份搜索预算，成员多、库大的 group 上容易整体
// 超时，而整次降级为空结果会让 `npm search` 从「个别成员没有结果」退化到 `total: 0`——那是
// 用户可感知的可用性倒退。因此合并查询因超时失败时回退到逐成员搜索（见 npmSearchCandidates）：
// 合并检索与逐成员回退共享 registrySearch 派生的**同一份总预算**，成员再多也不会把最坏耗时
// 放大成 N 份；回退循环在每个成员前检查 ctx，预算耗尽即停止。
//
// 语义与响应结构保持不变：仍按成员顺序遍历、仍按 asset.path 去重、仍跳过非 packument、
// `total` 仍是「去重且可解析的条目数」。
func (h *NpmHandler) registrySearch(c *gin.Context, repoName string) {
	if !h.authorize(c, repoName, "read") {
		return
	}
	text := strings.TrimSpace(c.Query("text"))
	size := clampAtoi(c.Query("size"), 20, 1, 250)
	from := clampAtoi(c.Query("from"), 0, 0, 10000)
	empty := gin.H{"objects": []any{}, "total": 0, "time": time.Now().UTC().Format(http.TimeFormat)}
	if text == "" {
		c.JSON(http.StatusOK, empty)
		return
	}
	// 整次 registry 搜索只派生**一份**总预算，合并查询与逐成员回退共用它。
	//
	// 必须在这里派生：SearchAssets / SearchAssetsPerRepo 各自内部也会从传入 ctx 再派生一次
	// 完整 deadline，若上游 ctx 没有 deadline，N 个成员就是 N 份独立预算（最坏 N × 搜索上限），
	// 而这个端点匿名可达、HTTP 服务器也没有写入超时——几条并发慢请求就足以长时间占住
	// 有限的数据库连接。父 ctx 带上 deadline 后，子 deadline 取两者的更早者，最坏耗时回到一份。
	ctx, cancel := context.WithTimeout(c.Request.Context(), h.repoSvc.SearchTimeout())
	defer cancel()
	repo, err := h.repoSvc.Get(repoName)
	if err != nil {
		writeAssetErr(c, err)
		return
	}
	// 非 group：当前仓库就是唯一成员，直接用刚读到的元数据，省掉一次批量名字解析。
	resolved := []npmSearchMember{{name: repo.Name, id: repo.ID}}
	if repo.Type == "group" {
		cfg, cerr := repo.DecodeConfig()
		if cerr != nil {
			writeAssetErr(c, cerr)
			return
		}
		resolved, err = h.npmSearchMembers(cfg.Members)
		if err != nil {
			writeAssetErr(c, err)
			return
		}
	}
	// 排除 tarball 路径（含 `/-/`），仅命中 packument（路径即包名）。
	// 必须用完整的 `/-/` 标记：包名本身允许含 `-`（如 `@scope/-weird`），把条件放宽成
	// `/-` 会连这类合法 packument 一起排除。
	keyword := text + ` -"/-/"`
	byRepo := h.npmSearchCandidates(ctx, repoName, resolved, keyword, from+size)
	objects := make([]any, 0, size)
	seen := map[string]bool{}
	total := 0
	for _, m := range resolved {
		for _, item := range byRepo[m.id] {
			if seen[item.Path] {
				continue
			}
			seen[item.Path] = true
			obj := h.searchObject(m.name, item.Path)
			if obj == nil {
				continue
			}
			total++
			if total > from && len(objects) < size {
				objects = append(objects, obj)
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"objects": objects,
		"total":   total,
		"time":    time.Now().UTC().Format(http.TimeFormat),
	})
}

// npmSearchMember 是一次 npm 搜索的聚合成员。
type npmSearchMember struct {
	name string // 主名（别名已解析）：用于读取 packument 与限定检索范围
	id   int64  // 仓库 ID：用于把合并查询的行按成员分组
}

// npmSearchMembers 把 group 成员名批量解析为仓库（含别名），按配置顺序去重。
//
// 一次批量解析替代逐个 Get（后者每个成员两条查询）。成员不存在就跳过：这与既有口径一致
// ——不存在的成员只是「这里搜不到东西」，不影响其余成员。
func (h *NpmHandler) npmSearchMembers(names []string) ([]npmSearchMember, error) {
	if len(names) == 0 {
		return nil, nil
	}
	byName, err := h.repoSvc.ReposByNames(names)
	if err != nil {
		return nil, err
	}
	out := make([]npmSearchMember, 0, len(names))
	seen := make(map[int64]bool, len(names))
	for _, name := range names {
		m, ok := byName[name]
		if !ok || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		out = append(out, npmSearchMember{name: m.Name, id: m.ID})
	}
	return out, nil
}

// npmSearchMerged / npmSearchMemberAssets 是 registrySearch 依赖的两个搜索原语。
//
// 声明成变量只为留一个测试缝：「合并查询超时、逐成员查询不超时」在真实数据库上无法稳定复现
// （两条路径共用同一个驱动与同一份超时预算），没有注入点就覆盖不到回退分支。生产路径恒为
// 下面这两份实现，测试替换后必须复原。
var (
	npmSearchMerged = func(svc *domain.RepositoryService, ctx context.Context, keyword string, repoIDs []int64, perRepoLimit int) ([]repository.Asset, error) {
		return svc.SearchAssetsPerRepo(ctx, keyword, repoIDs, perRepoLimit)
	}
	npmSearchMemberAssets = func(svc *domain.RepositoryService, ctx context.Context, keyword, repoName string, limit int) ([]repository.Asset, error) {
		// 仓库级 read 已由 authorize 判定，isAdmin=true 跳过二次 ACL；
		// repoScope 限定单仓库保证不越权。
		out, err := svc.SearchAssets(ctx, keyword, repoName, 0, true, "path", "asc", limit, 0)
		if err != nil {
			return nil, err
		}
		assets := make([]repository.Asset, 0, len(out.Items))
		for _, item := range out.Items {
			assets = append(assets, item.Asset)
		}
		return assets, nil
	}
)

// npmSearchCandidates 取回各成员的候选 packument，返回「成员仓库 ID → 组内 path 升序制品」。
//
// 正常路径是一条合并查询（成本与成员数解耦）；**仅在它因超时失败时**回退到逐成员搜索：
// 每个成员按顺序尝试，超时或预算耗尽的跳过、其余成员照常返回，避免大 group 因整体超时退化
// 为空结果。合并查询的结果在回退时整份丢弃，两条路径不会重复计数。
//
// 两条边界：
//
//   - **只有超时才回退**。合并查询的非超时错误（表缺失、连接故障、SQL 错误）对每个成员都会
//     同样复现，回退等于把 1 次注定失败的查询放大成 N 次，并刷出 N 条 warn 日志。这类错误
//     直接降级为空结果，只记 1 条日志，日志本身已区分超时与数据层故障（见 logNpmSearchWarn）。
//   - **回退共享上游的一份预算**。ctx 由 registrySearch 派生并带了总预算，因此每次成员查询前
//     检查 ctx.Err()：预算耗尽就停止，不再逐个成员各领一份新的 deadline，最坏耗时不会变成
//     N 份。已经取到的成员结果仍然返回——那正是回退想保住的部分可用性。
func (h *NpmHandler) npmSearchCandidates(ctx context.Context, repoName string, members []npmSearchMember, keyword string, limit int) map[int64][]repository.Asset {
	if len(members) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(members))
	for _, m := range members {
		ids = append(ids, m.id)
	}
	assets, err := npmSearchMerged(h.repoSvc, ctx, keyword, ids, limit)
	if err == nil {
		return npmAssetsByRepo(assets)
	}
	if !errors.Is(err, domain.ErrSearchTimeout) {
		// 非超时故障：回退只会把同一个错误重演 N 次，直接降级（响应形状不变）。
		logNpmSearchWarn("仓库 "+repoName+" 的合并检索", "降级为空结果", h.repoSvc.SearchTimeout(), err)
		return nil
	}
	// 单成员没有「跳过该成员继续」的余地：回退与整体降级的结果同为「没有结果」，
	// 重试只会白白多跑一次注定超时的查询。
	if len(members) == 1 {
		logNpmSearchWarn("仓库 "+repoName+" 的合并检索", "降级为空结果", h.repoSvc.SearchTimeout(), err)
		return nil
	}
	logNpmSearchWarn("仓库 "+repoName+" 的合并检索", "回退逐成员检索", h.repoSvc.SearchTimeout(), err)
	byRepo := make(map[int64][]repository.Asset, len(members))
	for _, m := range members {
		// 预算已耗尽：后续成员必然同样超时，继续调用只会把总耗时拖成 N 份。
		if cerr := ctx.Err(); cerr != nil {
			log.Printf("npm 搜索超时（警告）：仓库 %s 的逐成员检索预算已耗尽，跳过剩余成员（已取到 %d/%d 个成员）：%v",
				repoName, len(byRepo), len(members), cerr)
			return byRepo
		}
		rows, merr := npmSearchMemberAssets(h.repoSvc, ctx, keyword, m.name, limit)
		if merr != nil {
			// 既有容错口径：单个成员搜不到就换下一个，不让整个请求失败。
			logNpmSearchWarn("仓库 "+repoName+" 的成员 "+m.name+" 检索", "跳过该成员继续", h.repoSvc.SearchTimeout(), merr)
			continue
		}
		byRepo[m.id] = rows
	}
	return byRepo
}

// npmAssetsByRepo 把「按成员顺序 + 组内 path 升序」的行集按仓库分组，顺序原样保留。
func npmAssetsByRepo(assets []repository.Asset) map[int64][]repository.Asset {
	byRepo := make(map[int64][]repository.Asset, len(assets))
	for _, a := range assets {
		byRepo[a.RepositoryID] = append(byRepo[a.RepositoryID], a)
	}
	return byRepo
}

// logNpmSearchWarn 记一条中文 warn 日志：scope 说明出问题的检索范围，action 说明处置动作。
//
// 超时与其它故障分开描述：前者是预算不够（调搜索超时上限解决），后者是数据层故障，
// 排查方向不同。日志不含制品路径。
func logNpmSearchWarn(scope, action string, timeout time.Duration, err error) {
	if errors.Is(err, domain.ErrSearchTimeout) {
		log.Printf("npm 搜索超时（警告）：%s超过搜索超时上限 %s，%s：%v", scope, timeout, action, err)
		return
	}
	log.Printf("npm 搜索失败（警告）：%s出错，%s：%v", scope, action, err)
}

// searchObject 读取 packument 提炼搜索条目；非 packument（解析失败/无 name）返回 nil。
func (h *NpmHandler) searchObject(repoName, pkg string) gin.H {
	_, rc, err := h.assets.Get(repoName, pkg)
	if err != nil {
		return nil
	}
	data, rerr := io.ReadAll(rc)
	_ = rc.Close()
	if rerr != nil {
		return nil
	}
	var doc map[string]any
	if json.Unmarshal(data, &doc) != nil {
		return nil
	}
	name, _ := doc["name"].(string)
	if name == "" {
		return nil
	}
	version, _ := subMap(doc, "dist-tags")["latest"].(string)
	description := ""
	date := ""
	if vm, ok := subMap(doc, "versions")[version].(map[string]any); ok {
		description, _ = vm["description"].(string)
	}
	if m, ok := subMap(doc, "time")["modified"].(string); ok {
		date = m
	}
	return gin.H{
		"package": gin.H{
			"name":        name,
			"version":     version,
			"description": description,
			"date":        date,
			"links":       gin.H{},
			"maintainers": []any{},
		},
		"score": gin.H{
			"final":  1,
			"detail": gin.H{"quality": 1, "popularity": 1, "maintenance": 1},
		},
		"searchScore": 1,
	}
}

// loadPackument 读取并解析本仓 packument；失败时已写出响应，返回 ok=false。
func (h *NpmHandler) loadPackument(c *gin.Context, repoName, pkg string) (map[string]any, bool) {
	_, rc, err := h.assets.Resolve(c.Request.Context(), repoName, pkg)
	if err != nil {
		writeAssetErr(c, err)
		return nil, false
	}
	data, rerr := io.ReadAll(rc)
	_ = rc.Close()
	if rerr != nil {
		logInternalError(c, "读取 packument 数据", rerr)
		auth.WriteError(c, http.StatusInternalServerError, "internal", "内部错误")
		return nil, false
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		logInternalError(c, "解析 packument 文档", err)
		auth.WriteError(c, http.StatusInternalServerError, "internal", "packument 文档非法")
		return nil, false
	}
	return doc, true
}

// savePackument 序列化并覆盖写 packument；失败时已写出响应，返回 false。
func (h *NpmHandler) savePackument(c *gin.Context, repoName, pkg string, doc map[string]any) bool {
	out, err := json.Marshal(doc)
	if err != nil {
		logInternalError(c, "packument 序列化", err)
		auth.WriteError(c, http.StatusInternalServerError, "internal", "内部错误")
		return false
	}
	// packument 覆盖写同样受仓库存储配额约束（path/长度已知，写 blob 之前判定）。
	if _, quotaErr := h.admissionFor(repoName, pkg, int64(len(out))); quotaErr != nil {
		h.auditRejected(c, "npm.packument.put", repoName, pkg, publishRejectionDetail(quotaErr))
		writePublishErr(c, quotaErr)
		return false
	}
	if _, err := h.assets.Put(repoName, pkg, bytes.NewReader(out), "application/json"); err != nil {
		writeAssetErr(c, err)
		return false
	}
	return true
}

// wantsAbbreviated 判断客户端是否要求 abbreviated packument（install 加速）。
func wantsAbbreviated(c *gin.Context) bool {
	return strings.Contains(c.GetHeader("Accept"), npmInstallMediaType)
}

// abbreviatedVersionFields 是 abbreviated packument 每个 version 保留的字段白名单
// （npm install 解析依赖所需的最小集合）。
var abbreviatedVersionFields = []string{
	"name", "version", "dependencies", "optionalDependencies", "devDependencies",
	"peerDependencies", "peerDependenciesMeta", "bundleDependencies", "bundledDependencies",
	"bin", "directories", "dist", "engines", "deprecated", "hasInstallScript",
	"os", "cpu", "funding", "_hasShrinkwrap", "acceptDependencies",
}

// abbreviatePackument 按白名单裁剪 packument：顶层保留 name/dist-tags/modified/versions，
// version 级仅保留 install 所需字段。
func abbreviatePackument(doc map[string]any) map[string]any {
	out := map[string]any{
		"name":      doc["name"],
		"dist-tags": doc["dist-tags"],
	}
	if m, ok := subMap(doc, "time")["modified"]; ok {
		out["modified"] = m
	}
	versions := map[string]any{}
	for v, raw := range subMap(doc, "versions") {
		vm, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		slim := map[string]any{}
		for _, f := range abbreviatedVersionFields {
			if val, exists := vm[f]; exists {
				slim[f] = val
			}
		}
		versions[v] = slim
	}
	out["versions"] = versions
	return out
}

// clampAtoi 解析十进制参数并夹取到 [min, max]；解析失败返回 def。
func clampAtoi(s string, def, min, max int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	if n < min {
		return min
	}
	if n > max {
		return max
	}
	return n
}
