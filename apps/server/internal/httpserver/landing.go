package httpserver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/api"
)

// 本文件实现根路径的内容协商着陆页与 /llms.txt 入口。
//
// 浏览器（显式 Accept: text/html 或 application/xhtml+xml）仍拿现有 SPA 首页；
// 脚本与 AI agent（curl 默认 Accept: */*）拿可读的纯文本着陆页；显式
// Accept: application/json 拿同一份内容的 JSON 着陆页。文本与 JSON 同源：
// 三个渲染函数（renderLandingText / renderLandingJSON / renderLLMsTxt）都只依赖
// landingData，不携带版本号——匿名响应不暴露版本，遵循 versionFor 的口径。

// landingLLMsTxtPath 是 Markdown 入口的规范路径。
const landingLLMsTxtPath = "/llms.txt"

// landingPublicRepositoriesPath 是公开仓库列表端点路径（匿名可读）。
const landingPublicRepositoriesPath = "/api/v1/public/repositories"

// landingHealthzPath 与 landingReadyzPath 是存活 / 就绪探针路径。
const (
	landingHealthzPath = "/healthz"
	landingReadyzPath  = "/readyz"
)

// landingContentTypeText 是文本着陆页与 /llms.txt 的响应类型。
const landingContentTypeText = "text/plain; charset=utf-8"

// landingContentTypeJSON 是 JSON 着陆页的响应类型。
const landingContentTypeJSON = "application/json; charset=utf-8"

// landingServiceName 是 JSON 着陆页的 service 字段值。
const landingServiceName = "jianartifact"

// landingAuthHint 是认证方式提示（文本与 Markdown 共用）。
const landingAuthHint = "Authorization: Bearer <令牌> 或 Basic"

// landingCLIHint 是 CLI 提示（文本与 Markdown 共用）。
const landingCLIHint = "jianartifact query repos --server <实例地址>"

// landingLinkHeader 声明两个发现入口：/llms.txt 的入口说明与公开仓库 JSON 的机读替身。
// 根路径的三种响应与 /llms.txt 自身都携带。
const landingLinkHeader = `</llms.txt>; rel="describedby", </api/v1/public/repositories>; rel="alternate"; type="application/json"`

// 协议入口模板：文本与 /llms.txt 用 label 排版，JSON 的 protocols 字段值与这些常量
// 单点维护（字段名见 landingProtocolsJSON）。
const (
	landingTemplateMaven = "/repository/{repo}/{path}"
	landingTemplateNpm   = "/npm/{repo}/{package}"
	landingTemplatePyPI  = "/pypi/{repo}/simple/{project}/"
	landingTemplateGo    = "/go/{repo}/{module}/@v/list"
	landingTemplateCargo = "/cargo/{repo}/config.json"
	landingTemplateNuget = "/nuget/{repo}/v3/index.json"
	landingTemplateOCI   = "/v2/{repo}/{image}/manifests/{reference}"
)

// landingKind 是根路径按 Accept 协商得到的响应形态。
type landingKind int

const (
	// landingText 纯文本着陆页：*/*、text/plain、缺失 Accept 头与其它未显式声明的类型都落这里。
	landingText landingKind = iota
	// landingHTML 现有前端 SPA 首页：仅显式 Accept: text/html 或 application/xhtml+xml。
	landingHTML
	// landingJSON JSON 着陆页：显式 Accept: application/json。
	landingJSON
)

// acceptKind 按 Accept 头判定根路径的响应形态：
//   - 显式含 text/html 或 application/xhtml+xml → HTML（显式偏好优先）；
//   - 否则显式含 application/json → JSON；
//   - 其余（含 */*、text/plain、缺失、其它类型）→ 文本。
//
// 解析只做「按逗号拆分 + 去掉分号参数（;q=… 等）+ 去空白 + 小写」，不比较权重：
// 按媒体类型的「存在」判定即可区分浏览器与脚本，不按 User-Agent 嗅探（可伪造）。
func acceptKind(accept string) landingKind {
	hasHTML, hasJSON := false, false
	for _, part := range strings.Split(accept, ",") {
		mediaType := strings.ToLower(strings.TrimSpace(strings.SplitN(part, ";", 2)[0]))
		switch mediaType {
		case "text/html", "application/xhtml+xml":
			hasHTML = true
		case "application/json":
			hasJSON = true
		}
	}
	switch {
	case hasHTML:
		return landingHTML
	case hasJSON:
		return landingJSON
	default:
		return landingText
	}
}

// landingRepoStatus 描述着陆页仓库段的取数结果。
type landingRepoStatus int

const (
	// landingReposUnavailable 没有可用的仓库数据源（零值：未采集数据时按最保守的降级渲染）。
	landingReposUnavailable landingRepoStatus = iota
	// landingReposListed 正常拿到公开仓库快照（可能为空列表）。
	landingReposListed
	// landingReposAnonymousDisabled 匿名访问全局开关关闭：不列任何仓库名，提示需凭据。
	landingReposAnonymousDisabled
	// landingReposFailed 仓库列表查询失败：降级提示并指向公开列表接口。
	landingReposFailed
)

// landingData 是三个渲染函数的统一输入：公开仓库快照、匿名访问开关与仓库段状态。
// 版本不参与——匿名响应不暴露版本号。
type landingData struct {
	// repositories 公开仓库快照；只有 status 为 landingReposListed 时有效。
	repositories api.PublicRepositoryList
	// anonymous 匿名访问全局开关是否开启；关闭时任何输出都不得出现仓库名。
	anonymous bool
	// status 仓库段取数结果，决定提示文案与 JSON 的 repositories 取值。
	status landingRepoStatus
}

// publicRepositorySource 是着陆页需要的最小取数能力，由 api.Handlers 结构化满足。
// 刻意不加入 api.ServerInterface：契约生成物与既有测试装配都无需跟着改；
// 未实现该接口时按「无数据源」降级渲染，不 500、不回退 HTML。
type publicRepositorySource interface {
	PublicRepositorySnapshot() (api.PublicRepositoryList, bool, error)
}

// collectLandingData 采集着陆页数据：以类型断言向处理器索取公开仓库快照。
//   - 未注入处理器或不实现快照接口 → 无数据源状态（仓库段给一句说明）；
//   - 查询失败 → 降级状态（「仓库列表暂时不可用」+ 指向公开列表接口）；
//   - 匿名访问关闭 → 不列任何仓库名，提示需凭据。
func (s *Server) collectLandingData() landingData {
	source, ok := s.ServerInterface.(publicRepositorySource)
	if !ok {
		return landingData{status: landingReposUnavailable}
	}
	list, enabled, err := source.PublicRepositorySnapshot()
	if err != nil {
		return landingData{anonymous: enabled, status: landingReposFailed}
	}
	if !enabled {
		return landingData{status: landingReposAnonymousDisabled}
	}
	return landingData{repositories: list, anonymous: true, status: landingReposListed}
}

// serveLanding 处理根路径（"/"）的内容协商。
// HTML 分支保持改动前行为（直接回 SPA 首页，不查仓库）；文本与 JSON 共用同一份 landingData。
// 三种响应都带 Vary: Accept（同一 URL 的内容随 Accept 变）与 Link 发现头；
// Cache-Control 与 index 一致为 no-cache。
func (s *Server) serveLanding(c *gin.Context, serveIndex func(*gin.Context)) {
	c.Header("Vary", "Accept")
	c.Header("Link", landingLinkHeader)
	kind := acceptKind(c.GetHeader("Accept"))
	if kind == landingHTML {
		serveIndex(c)
		return
	}
	data := s.collectLandingData()
	if kind == landingJSON {
		if body, err := renderLandingJSON(data); err == nil {
			writeLandingBody(c, landingContentTypeJSON, body)
			return
		}
		// JSON 序列化失败（结构体字段均可序列化，正常不会发生）按文本降级：
		// 宁可给出同内容的文本，也不把内部错误暴露成 500。
	}
	writeLandingBody(c, landingContentTypeText, renderLandingText(data))
}

// serveLLMsTxt 输出 /llms.txt（llmstxt.org 约定的 Markdown 入口），与着陆页同源数据。
// 它不参与 Accept 协商（内容恒为 Markdown），因此不带 Vary: Accept。
func (s *Server) serveLLMsTxt(c *gin.Context) {
	c.Header("Link", landingLinkHeader)
	writeLandingBody(c, landingContentTypeText, renderLLMsTxt(s.collectLandingData()))
}

// writeLandingBody 统一写着陆页与 /llms.txt 的响应：Cache-Control 与 index 一致为 no-cache；
// HEAD 与 GET 响应头一致且不写响应体。
func writeLandingBody(c *gin.Context, contentType string, body []byte) {
	c.Header("Cache-Control", "no-cache")
	c.Header("Content-Type", contentType)
	if c.Request.Method == http.MethodHead {
		// gin 会在处理链结束时落地状态与响应头；这里只需不写响应体。
		c.Status(http.StatusOK)
		return
	}
	c.Data(http.StatusOK, contentType, body)
}

// landingProtocol 是一条协议入口：label 为排版用名称，template 为入口模板。
type landingProtocol struct {
	label    string
	template string
}

// landingProtocols 是协议入口模板清单。文本与 /llms.txt 按此顺序渲染；
// JSON 的 protocols 字段值与这些条目同源（见 landingProtocolsJSON）。
var landingProtocols = []landingProtocol{
	{label: "Maven / Raw", template: landingTemplateMaven},
	{label: "npm", template: landingTemplateNpm},
	{label: "PyPI", template: landingTemplatePyPI},
	{label: "Go", template: landingTemplateGo},
	{label: "Cargo", template: landingTemplateCargo},
	{label: "NuGet", template: landingTemplateNuget},
	{label: "OCI", template: landingTemplateOCI},
}

// landingEndpointRow 是文本着陆页里「常用接口」的一行。
type landingEndpointRow struct {
	label       string
	description string
}

// landingEndpointRows 是文本着陆页「常用接口」的行表。
func landingEndpointRows() []landingEndpointRow {
	return []landingEndpointRow{
		{label: "GET " + landingPublicRepositoriesPath, description: "公开仓库列表（JSON）"},
		{label: "GET " + landingLLMsTxtPath, description: "本说明的 Markdown 版"},
		{label: "GET " + landingHealthzPath + "  GET " + landingReadyzPath, description: "存活 / 就绪探针"},
	}
}

// landingJSONBody 是 JSON 着陆页的稳定字段形状。
type landingJSONBody struct {
	Service         string               `json:"service"`
	AnonymousAccess bool                 `json:"anonymousAccess"`
	Repositories    *landingRepoSection  `json:"repositories"`
	Endpoints       landingEndpointsJSON `json:"endpoints"`
	Protocols       landingProtocolsJSON `json:"protocols"`
}

// landingRepoSection 是 JSON 着陆页的仓库段：items 复用 api.Repository 的既有 JSON 形状
// （字段与 /api/v1/public/repositories 一致，不裁剪、不改名）；pinnedNames 同该端点语义。
type landingRepoSection struct {
	Items       []api.Repository `json:"items"`
	Total       int              `json:"total"`
	PinnedNames []string         `json:"pinnedNames"`
}

// landingEndpointsJSON 是 JSON 着陆页 endpoints 字段的稳定形状。
type landingEndpointsJSON struct {
	PublicRepositories string `json:"publicRepositories"`
	LlmsTxt            string `json:"llmsTxt"`
	Healthz            string `json:"healthz"`
	Readyz             string `json:"readyz"`
}

// landingProtocolsJSON 是 JSON 着陆页 protocols 字段的稳定形状（键名为协议名）。
type landingProtocolsJSON struct {
	Maven string `json:"maven"`
	Npm   string `json:"npm"`
	Pypi  string `json:"pypi"`
	Go    string `json:"go"`
	Cargo string `json:"cargo"`
	Nuget string `json:"nuget"`
	Oci   string `json:"oci"`
}

// renderLandingText 渲染纯文本着陆页（text/plain）。
// 仓库段按「置顶优先、其余按名称升序」排列并做列对齐，便于终端里扫读。
func renderLandingText(data landingData) []byte {
	var buf bytes.Buffer
	buf.WriteString("JianArtifact 制品仓库\n\n")
	writeLandingTextRepositories(&buf, data)

	buf.WriteString("\n协议入口（{repo} 为仓库名）：\n")
	labelWidth := 0
	for _, p := range landingProtocols {
		labelWidth = max(labelWidth, utf8.RuneCountInString(p.label))
	}
	for _, p := range landingProtocols {
		buf.WriteString("  " + padRight(p.label, labelWidth+3) + p.template + "\n")
	}

	buf.WriteString("\n常用接口：\n")
	rows := landingEndpointRows()
	rowWidth := 0
	for _, row := range rows {
		rowWidth = max(rowWidth, utf8.RuneCountInString(row.label))
	}
	for _, row := range rows {
		buf.WriteString("  " + padRight(row.label, rowWidth+3) + row.description + "\n")
	}

	buf.WriteString("\n认证：" + landingAuthHint + "；CLI：" + landingCLIHint + "\n")
	return buf.Bytes()
}

// landingRepositoryStatus 归一仓库段状态：状态声称已列出仓库、但匿名访问开关关闭
// （不一致的输入）时按「匿名访问已关闭」处理，保证任何情况下都不会泄漏仓库名。
func landingRepositoryStatus(data landingData) landingRepoStatus {
	if data.status == landingReposListed && !data.anonymous {
		return landingReposAnonymousDisabled
	}
	return data.status
}

// writeLandingTextRepositories 写文本着陆页的仓库段：正常时逐仓列一行，其余状态各给一句
// 说明（匿名访问关闭时不出现任何仓库名）。
func writeLandingTextRepositories(buf *bytes.Buffer, data landingData) {
	switch landingRepositoryStatus(data) {
	case landingReposAnonymousDisabled:
		buf.WriteString("公开仓库：匿名访问已关闭，请携带凭据访问 /api/v1/...\n")
	case landingReposUnavailable:
		buf.WriteString("公开仓库：当前未接入仓库数据源，请直接访问 " + landingPublicRepositoriesPath + "\n")
	case landingReposFailed:
		buf.WriteString("公开仓库：仓库列表暂时不可用，请稍后重试或直接访问 " + landingPublicRepositoriesPath + "\n")
	default:
		buf.WriteString("公开仓库（匿名可读，GET " + landingPublicRepositoriesPath + "）：\n")
		items := orderedLandingRepositories(data.repositories)
		if len(items) == 0 {
			buf.WriteString("  （暂无匿名可读的仓库）\n")
			return
		}
		nameWidth, formatWidth, typeWidth := 0, 0, 0
		for i := range items {
			nameWidth = max(nameWidth, utf8.RuneCountInString(items[i].Name))
			formatWidth = max(formatWidth, utf8.RuneCountInString(string(items[i].Format)))
			typeWidth = max(typeWidth, utf8.RuneCountInString(string(items[i].Type)))
		}
		for i := range items {
			item := &items[i]
			buf.WriteString("  ")
			buf.WriteString(padRight(item.Name, nameWidth+3))
			buf.WriteString(padRight(string(item.Format), formatWidth+2))
			buf.WriteString(padRight(string(item.Type), typeWidth+2))
			buf.WriteString(strconv.Itoa(landingArtifactCount(item)))
			buf.WriteString(" artifacts\n")
		}
	}
}

// renderLandingJSON 渲染 JSON 着陆页：字段名稳定，便于程序消费。
// 匿名访问关闭（以及无数据源 / 查询失败）时 repositories 为 null，
// 与「开关开启但列表为空」的 items: [] 区分开。
func renderLandingJSON(data landingData) ([]byte, error) {
	body := landingJSONBody{
		Service:         landingServiceName,
		AnonymousAccess: data.anonymous,
		Endpoints: landingEndpointsJSON{
			PublicRepositories: landingPublicRepositoriesPath,
			LlmsTxt:            landingLLMsTxtPath,
			Healthz:            landingHealthzPath,
			Readyz:             landingReadyzPath,
		},
		Protocols: landingProtocolsJSON{
			Maven: landingTemplateMaven,
			Npm:   landingTemplateNpm,
			Pypi:  landingTemplatePyPI,
			Go:    landingTemplateGo,
			Cargo: landingTemplateCargo,
			Nuget: landingTemplateNuget,
			Oci:   landingTemplateOCI,
		},
	}
	if landingRepositoryStatus(data) == landingReposListed {
		items := orderedLandingRepositories(data.repositories)
		body.Repositories = &landingRepoSection{
			Items:       items,
			Total:       len(items),
			PinnedNames: nonNilStrings(data.repositories.PinnedNames),
		}
	}
	out, err := json.MarshalIndent(body, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// renderLLMsTxt 渲染 /llms.txt：llmstxt.org 约定的 Markdown 入口（标题、> 摘要、
// 公开仓库、协议入口、常用接口、认证），与着陆页同源数据。
func renderLLMsTxt(data landingData) []byte {
	var buf bytes.Buffer
	buf.WriteString("# JianArtifact\n\n")
	buf.WriteString("> JianArtifact 制品仓库：匿名可读仓库、协议入口与常用接口的一页式说明；根路径 `/` 按 Accept 协商给出同一份内容。\n\n")
	buf.WriteString("## 公开仓库\n\n")
	writeLLMsTxtRepositories(&buf, data)
	buf.WriteString("\n## 协议入口\n\n")
	buf.WriteString("`{repo}` 为仓库名：\n\n")
	for _, p := range landingProtocols {
		buf.WriteString("- " + p.label + "：`" + p.template + "`\n")
	}
	buf.WriteString("\n## 常用接口\n\n")
	buf.WriteString("- `GET " + landingPublicRepositoriesPath + "`：公开仓库列表（JSON）\n")
	buf.WriteString("- `GET " + landingLLMsTxtPath + "`：本说明的 Markdown 版\n")
	buf.WriteString("- `GET " + landingHealthzPath + "`：存活探针\n")
	buf.WriteString("- `GET " + landingReadyzPath + "`：就绪探针\n")
	buf.WriteString("\n## 认证\n\n")
	buf.WriteString("`" + landingAuthHint + "`；CLI：`" + landingCLIHint + "`。\n")
	return buf.Bytes()
}

// writeLLMsTxtRepositories 写 /llms.txt 的公开仓库段：正常时逐仓一行并给出完整列表链接，
// 其余状态只给一句说明（匿名访问关闭时不出现任何仓库名）。
func writeLLMsTxtRepositories(buf *bytes.Buffer, data landingData) {
	switch landingRepositoryStatus(data) {
	case landingReposAnonymousDisabled:
		buf.WriteString("匿名访问已关闭，请携带凭据访问 `/api/v1/...`。\n")
	case landingReposUnavailable:
		buf.WriteString("当前未接入仓库数据源，请直接访问 `" + landingPublicRepositoriesPath + "`。\n")
	case landingReposFailed:
		buf.WriteString("仓库列表暂时不可用，请稍后重试或直接访问 `" + landingPublicRepositoriesPath + "`。\n")
	default:
		items := orderedLandingRepositories(data.repositories)
		if len(items) == 0 {
			buf.WriteString("当前没有匿名可读的仓库。\n")
		} else {
			for i := range items {
				item := &items[i]
				buf.WriteString("- `" + item.Name + "` — " + string(item.Format) + " " + string(item.Type) +
					"，" + strconv.Itoa(landingArtifactCount(item)) + " artifacts\n")
			}
			buf.WriteString("\n")
		}
		buf.WriteString("完整列表：[`GET " + landingPublicRepositoriesPath + "`](" + landingPublicRepositoriesPath + ")\n")
	}
}

// orderedLandingRepositories 复制一份按「置顶优先、其余按名称升序」排列的仓库列表，
// 与 PublicRepositoryList.PinnedNames 的语义一致（置顶顺序即 pinnedNames 的顺序）。
// 不改写入参切片，保证 landingData 作为纯函数输入不被渲染过程修改。
func orderedLandingRepositories(list api.PublicRepositoryList) []api.Repository {
	items := make([]api.Repository, len(list.Items))
	copy(items, list.Items)
	pinnedOrder := make(map[string]int, len(list.PinnedNames))
	for i, name := range list.PinnedNames {
		if _, dup := pinnedOrder[name]; !dup {
			pinnedOrder[name] = i
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		pi, iRanked := pinnedOrder[items[i].Name]
		pj, jRanked := pinnedOrder[items[j].Name]
		switch {
		case iRanked && jRanked:
			return pi < pj
		case iRanked:
			return true
		case jRanked:
			return false
		default:
			return items[i].Name < items[j].Name
		}
	})
	return items
}

// landingArtifactCount 取仓库制品数快照；缺失时按 0 计（与统计口径一致）。
func landingArtifactCount(item *api.Repository) int {
	if item.ArtifactCount == nil {
		return 0
	}
	return *item.ArtifactCount
}

// nonNilStrings 把 nil 切片归一为空切片，确保 JSON 渲染为 [] 而不是 null。
func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// padRight 用空格把 s 补齐到 width 个字符；已超宽时原样返回（不截断）。
// 按 rune 计数，避免多字节字符被拆坏。
func padRight(s string, width int) string {
	if gap := width - utf8.RuneCountInString(s); gap > 0 {
		return s + strings.Repeat(" ", gap)
	}
	return s
}
