package httpserver

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/wcpe/jianartifact/apps/server/internal/api"
)

// landingFakeHandlers 只提供着陆页需要的最小取数能力：嵌入未实现的 api.ServerInterface，
// 免去实现全部契约方法（本文件用例只访问根路径与 /llms.txt，不会触达任何契约端点）。
type landingFakeHandlers struct {
	api.ServerInterface
	list    api.PublicRepositoryList
	enabled bool
	err     error
}

// PublicRepositorySnapshot 返回预设的公开仓库快照、匿名访问开关与错误。
func (f *landingFakeHandlers) PublicRepositorySnapshot() (api.PublicRepositoryList, bool, error) {
	return f.list, f.enabled, f.err
}

// landingTestRepo 构造一个契约仓库：只填着陆页展示用的字段（名称 / 格式 / 类型 / 制品数）。
func landingTestRepo(name, format, repoType string, artifactCount int) api.Repository {
	count := artifactCount
	return api.Repository{
		Name:          name,
		Format:        api.RepositoryFormat(format),
		Type:          api.RepositoryType(repoType),
		ArtifactCount: &count,
	}
}

// doLandingRequest 发起一次着陆页相关请求；accept 为空表示不设置 Accept 头。
func doLandingRequest(h http.Handler, method, path, accept string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// Accept 三态判定：显式 HTML 优先，其次显式 JSON，其余（含 */* 与缺失）落文本。
func TestAcceptKind(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		accept string
		want   landingKind
	}{
		{name: "缺失Accept头落文本", accept: "", want: landingText},
		{name: "通配符落文本", accept: "*/*", want: landingText},
		{name: "text/plain落文本", accept: "text/plain", want: landingText},
		{name: "text/html走HTML", accept: "text/html", want: landingHTML},
		{name: "xhtml走HTML", accept: "application/xhtml+xml", want: landingHTML},
		{name: "浏览器Accept头走HTML", accept: "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8", want: landingHTML},
		{name: "application/json走JSON", accept: "application/json", want: landingJSON},
		{name: "带参数JSON仍走JSON", accept: "application/json; charset=utf-8", want: landingJSON},
		{name: "HTML优先于JSON", accept: "application/json, text/html;q=0.1", want: landingHTML},
		{name: "显式JSON优先于通配符", accept: "*/*, application/json", want: landingJSON},
		{name: "大小写与空白不影响判定", accept: "  APPLICATION/JSON , text/plain ", want: landingJSON},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := acceptKind(tt.accept); got != tt.want {
				t.Errorf("acceptKind(%q) = %d，期望 %d", tt.accept, got, tt.want)
			}
		})
	}
}

// 根路径三态：Accept 决定 HTML / JSON / 文本，三种都带 Vary: Accept 与 Link 发现头，
// 且都不暴露版本号。无数据源（未注入处理器）时仍 200 渲染，不回退 HTML、不 500。
func TestRootContentNegotiation(t *testing.T) {
	t.Parallel()
	h := New("9.9.9").Handler(spaTestAssets())
	tests := []struct {
		name       string
		accept     string
		wantType   string
		wantIndex  bool
		bodyChecks []string
	}{
		{
			name:       "缺失Accept拿文本着陆页",
			accept:     "",
			wantType:   landingContentTypeText,
			bodyChecks: []string{"JianArtifact 制品仓库", "公开仓库：当前未接入仓库数据源", "协议入口（{repo} 为仓库名）：", "常用接口：", "/llms.txt", "/api/v1/public/repositories"},
		},
		{
			name:       "通配符拿文本着陆页",
			accept:     "*/*",
			wantType:   landingContentTypeText,
			bodyChecks: []string{"JianArtifact 制品仓库", "公开仓库：当前未接入仓库数据源"},
		},
		{
			name:       "text/plain拿文本着陆页",
			accept:     "text/plain",
			wantType:   landingContentTypeText,
			bodyChecks: []string{"JianArtifact 制品仓库"},
		},
		{
			name:      "text/html拿SPA首页",
			accept:    "text/html",
			wantType:  "text/html; charset=utf-8",
			wantIndex: true,
		},
		{
			name:      "xhtml拿SPA首页",
			accept:    "application/xhtml+xml",
			wantType:  "text/html; charset=utf-8",
			wantIndex: true,
		},
		{
			name:       "application/json拿JSON着陆页",
			accept:     "application/json",
			wantType:   landingContentTypeJSON,
			bodyChecks: []string{`"service": "jianartifact"`, `"anonymousAccess": false`, `"repositories": null`, `"endpoints"`, `"protocols"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec := doLandingRequest(h, http.MethodGet, "/", tt.accept)
			if rec.Code != http.StatusOK {
				t.Fatalf("状态码 = %d，期望 200（体：%s）", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); got != tt.wantType {
				t.Errorf("Content-Type = %q，期望 %q", got, tt.wantType)
			}
			if got := rec.Header().Get("Vary"); got != "Accept" {
				t.Errorf("Vary = %q，期望 Accept", got)
			}
			if got := rec.Header().Get("Link"); got != landingLinkHeader {
				t.Errorf("Link = %q，期望 %q", got, landingLinkHeader)
			}
			for _, fragment := range []string{`</llms.txt>; rel="describedby"`, `</api/v1/public/repositories>; rel="alternate"; type="application/json"`} {
				if !strings.Contains(rec.Header().Get("Link"), fragment) {
					t.Errorf("Link 头缺少 %q：%q", fragment, rec.Header().Get("Link"))
				}
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
				t.Errorf("Cache-Control = %q，期望 no-cache", got)
			}
			body := rec.Body.String()
			if strings.Contains(body, "9.9.9") {
				t.Errorf("匿名着陆页不得暴露版本号：%s", body)
			}
			if tt.wantIndex {
				if body != spaTestIndex {
					t.Errorf("体 = %q，期望 SPA index 内容", body)
				}
				return
			}
			if strings.Contains(body, "<!doctype html>") || body == spaTestIndex {
				t.Errorf("正常着陆页不得回退 SPA 首页：%s", body)
			}
			for _, want := range tt.bodyChecks {
				if !strings.Contains(body, want) {
					t.Errorf("响应体缺少 %q：\n%s", want, body)
				}
			}
		})
	}
}

// 匿名开启且有公开仓库：文本着陆页逐仓对齐列出（置顶优先、其余按名称升序），
// 协议入口、常用接口与认证提示齐全；整段文本与规格样例排版一致。
func TestRootLandingTextWithRepositories(t *testing.T) {
	t.Parallel()
	fake := &landingFakeHandlers{
		enabled: true,
		list: api.PublicRepositoryList{
			Items: []api.Repository{
				landingTestRepo("zeta", "npm", "hosted", 36),
				landingTestRepo("alpha", "maven", "hosted", 340),
				landingTestRepo("beta", "maven", "proxy", 7),
			},
			Total:       3,
			PinnedNames: []string{"zeta"},
		},
	}
	h := New("9.9.9", WithHandlers(fake)).Handler(spaTestAssets())

	rec := doLandingRequest(h, http.MethodGet, "/", "*/*")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（体：%s）", rec.Code, rec.Body.String())
	}
	want := "JianArtifact 制品仓库\n\n" +
		"公开仓库（匿名可读，GET /api/v1/public/repositories）：\n" +
		"  zeta    npm    hosted  36 artifacts\n" +
		"  alpha   maven  hosted  340 artifacts\n" +
		"  beta    maven  proxy   7 artifacts\n" +
		"\n协议入口（{repo} 为仓库名）：\n" +
		"  Maven / Raw   /repository/{repo}/{path}\n" +
		"  npm           /npm/{repo}/{package}\n" +
		"  PyPI          /pypi/{repo}/simple/{project}/\n" +
		"  Go            /go/{repo}/{module}/@v/list\n" +
		"  Cargo         /cargo/{repo}/config.json\n" +
		"  NuGet         /nuget/{repo}/v3/index.json\n" +
		"  OCI           /v2/{repo}/{image}/manifests/{reference}\n" +
		"\n常用接口：\n" +
		"  GET /api/v1/public/repositories   公开仓库列表（JSON）\n" +
		"  GET /llms.txt                     本说明的 Markdown 版\n" +
		"  GET /healthz  GET /readyz         存活 / 就绪探针\n" +
		"\n认证：Authorization: Bearer <令牌> 或 Basic；CLI：jianartifact query repos --server <实例地址>\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("文本着陆页与期望不一致：\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	if strings.Contains(rec.Body.String(), "9.9.9") {
		t.Error("文本着陆页不得暴露版本号")
	}
}

// JSON 着陆页：字段齐全且稳定；items 与公开列表端点同形（含 artifactCount），
// 按置顶优先、其余按名称升序排列。
func TestRootLandingJSONWithRepositories(t *testing.T) {
	t.Parallel()
	fake := &landingFakeHandlers{
		enabled: true,
		list: api.PublicRepositoryList{
			Items: []api.Repository{
				landingTestRepo("zeta", "npm", "hosted", 36),
				landingTestRepo("alpha", "maven", "hosted", 340),
				landingTestRepo("beta", "maven", "proxy", 7),
			},
			Total:       3,
			PinnedNames: []string{"zeta"},
		},
	}
	h := New("9.9.9", WithHandlers(fake)).Handler(spaTestAssets())

	rec := doLandingRequest(h, http.MethodGet, "/", "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（体：%s）", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != landingContentTypeJSON {
		t.Fatalf("Content-Type = %q，期望 %q", got, landingContentTypeJSON)
	}
	var got struct {
		Service         string `json:"service"`
		AnonymousAccess bool   `json:"anonymousAccess"`
		Repositories    *struct {
			Items       []api.Repository `json:"items"`
			Total       int              `json:"total"`
			PinnedNames []string         `json:"pinnedNames"`
		} `json:"repositories"`
		Endpoints map[string]string `json:"endpoints"`
		Protocols map[string]string `json:"protocols"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析 JSON 着陆页失败：%v（体：%s）", err, rec.Body.String())
	}
	if got.Service != "jianartifact" {
		t.Errorf("service = %q，期望 jianartifact", got.Service)
	}
	if !got.AnonymousAccess {
		t.Error("anonymousAccess 应为 true")
	}
	if got.Repositories == nil {
		t.Fatal("repositories 不应为 null")
	}
	if got.Repositories.Total != 3 || len(got.Repositories.Items) != 3 {
		t.Fatalf("repositories 应含 3 个仓库，得 total=%d items=%d", got.Repositories.Total, len(got.Repositories.Items))
	}
	wantOrder := []string{"zeta", "alpha", "beta"}
	for i, name := range wantOrder {
		if got.Repositories.Items[i].Name != name {
			t.Errorf("items[%d].name = %q，期望 %q（置顶优先、其余按名称升序）", i, got.Repositories.Items[i].Name, name)
		}
		if got.Repositories.Items[i].ArtifactCount == nil {
			t.Errorf("items[%d] 缺 artifactCount（应与公开列表同形）", i)
		}
	}
	if len(got.Repositories.PinnedNames) != 1 || got.Repositories.PinnedNames[0] != "zeta" {
		t.Errorf("pinnedNames = %v，期望 [zeta]", got.Repositories.PinnedNames)
	}
	wantEndpoints := map[string]string{
		"publicRepositories": "/api/v1/public/repositories",
		"llmsTxt":            "/llms.txt",
		"healthz":            "/healthz",
		"readyz":             "/readyz",
	}
	if len(got.Endpoints) != len(wantEndpoints) {
		t.Errorf("endpoints 字段数 = %d，期望 %d：%v", len(got.Endpoints), len(wantEndpoints), got.Endpoints)
	}
	for key, want := range wantEndpoints {
		if got.Endpoints[key] != want {
			t.Errorf("endpoints[%q] = %q，期望 %q", key, got.Endpoints[key], want)
		}
	}
	wantProtocols := map[string]string{
		"maven": "/repository/{repo}/{path}",
		"npm":   "/npm/{repo}/{package}",
		"pypi":  "/pypi/{repo}/simple/{project}/",
		"go":    "/go/{repo}/{module}/@v/list",
		"cargo": "/cargo/{repo}/config.json",
		"nuget": "/nuget/{repo}/v3/index.json",
		"oci":   "/v2/{repo}/{image}/manifests/{reference}",
	}
	if len(got.Protocols) != len(wantProtocols) {
		t.Errorf("protocols 字段数 = %d，期望 %d：%v", len(got.Protocols), len(wantProtocols), got.Protocols)
	}
	for key, want := range wantProtocols {
		if got.Protocols[key] != want {
			t.Errorf("protocols[%q] = %q，期望 %q", key, got.Protocols[key], want)
		}
	}
	if strings.Contains(rec.Body.String(), "9.9.9") {
		t.Error("JSON 着陆页不得暴露版本号")
	}
}

// /llms.txt：200 + Markdown，列公开仓库（置顶优先）与入口链接，响应头符合规格。
func TestLLMsTxtEndpoint(t *testing.T) {
	t.Parallel()
	fake := &landingFakeHandlers{
		enabled: true,
		list: api.PublicRepositoryList{
			Items: []api.Repository{
				landingTestRepo("zeta", "npm", "hosted", 36),
				landingTestRepo("alpha", "maven", "hosted", 340),
				landingTestRepo("beta", "maven", "proxy", 7),
			},
			Total:       3,
			PinnedNames: []string{"zeta"},
		},
	}
	h := New("9.9.9", WithHandlers(fake)).Handler(spaTestAssets())

	rec := doLandingRequest(h, http.MethodGet, "/llms.txt", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（体：%s）", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != landingContentTypeText {
		t.Errorf("Content-Type = %q，期望 %q", got, landingContentTypeText)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("Cache-Control = %q，期望 no-cache", got)
	}
	if got := rec.Header().Get("Link"); got != landingLinkHeader {
		t.Errorf("Link = %q，期望 %q", got, landingLinkHeader)
	}
	body := rec.Body.String()
	if !strings.HasPrefix(body, "# JianArtifact\n\n> ") {
		t.Errorf("应遵循 llmstxt.org 结构（# 标题 + > 摘要）：\n%s", body)
	}
	for _, want := range []string{
		"## 公开仓库",
		"## 协议入口",
		"## 常用接口",
		"## 认证",
		"- `zeta` — npm hosted，36 artifacts",
		"- `alpha` — maven hosted，340 artifacts",
		"- `beta` — maven proxy，7 artifacts",
		"[`GET /api/v1/public/repositories`](/api/v1/public/repositories)",
		"`/repository/{repo}/{path}`",
		"jianartifact query repos --server <实例地址>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/llms.txt 缺少 %q：\n%s", want, body)
		}
	}
	// 置顶优先：zeta 在 alpha 之前，alpha 在 beta 之前。
	if !(strings.Index(body, "- `zeta`") < strings.Index(body, "- `alpha`") && strings.Index(body, "- `alpha`") < strings.Index(body, "- `beta`")) {
		t.Errorf("公开仓库顺序应为置顶优先、其余按名称升序：\n%s", body)
	}
	if strings.Contains(body, "9.9.9") {
		t.Error("/llms.txt 不得暴露版本号")
	}
}

// 匿名访问关闭：文本 / JSON / /llms.txt 都不得出现任何仓库名（即使数据源误回列表），
// 并明确提示需凭据；JSON 用 repositories: null 与「开关开启但列表为空」区分。
func TestLandingAnonymousDisabledDoesNotLeakRepositories(t *testing.T) {
	t.Parallel()
	fake := &landingFakeHandlers{
		enabled: false,
		// 故意带上仓库名：渲染层必须按匿名开关丢弃，而不是照单全收。
		list: api.PublicRepositoryList{
			Items: []api.Repository{
				landingTestRepo("leak-maven-repo", "maven", "hosted", 1),
				landingTestRepo("leak-npm-repo", "npm", "hosted", 2),
			},
			Total:       2,
			PinnedNames: []string{"leak-maven-repo"},
		},
	}
	h := New("v", WithHandlers(fake)).Handler(spaTestAssets())

	for _, accept := range []string{"", "*/*", "application/json"} {
		rec := doLandingRequest(h, http.MethodGet, "/", accept)
		if rec.Code != http.StatusOK {
			t.Fatalf("Accept=%q 时状态码 = %d，期望 200（体：%s）", accept, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		for _, leaked := range []string{"leak-maven-repo", "leak-npm-repo"} {
			if strings.Contains(body, leaked) {
				t.Errorf("Accept=%q 时匿名访问关闭却泄漏仓库名 %q：\n%s", accept, leaked, body)
			}
		}
		if accept == "application/json" {
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
				t.Fatalf("解析 JSON 着陆页失败：%v", err)
			}
			if got := string(raw["anonymousAccess"]); got != "false" {
				t.Errorf("anonymousAccess = %s，期望 false", got)
			}
			if got := string(raw["repositories"]); got != "null" {
				t.Errorf("repositories = %s，期望 null", got)
			}
		} else if !strings.Contains(body, "匿名访问已关闭，请携带凭据") {
			t.Errorf("Accept=%q 时文本应提示匿名访问已关闭：\n%s", accept, body)
		}
	}

	rec := doLandingRequest(h, http.MethodGet, "/llms.txt", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("/llms.txt 状态码 = %d，期望 200（体：%s）", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, "匿名访问已关闭，请携带凭据") || strings.Contains(body, "leak-") {
		t.Errorf("匿名访问关闭时 /llms.txt 应提示需凭据且不含仓库名：\n%s", body)
	}
}

// 开关开启但列表为空：JSON 应给 items: []（不是 null），文本给一句说明。
func TestLandingAnonymousEnabledEmptyList(t *testing.T) {
	t.Parallel()
	fake := &landingFakeHandlers{
		enabled: true,
		list:    api.PublicRepositoryList{Items: []api.Repository{}, Total: 0, PinnedNames: []string{}},
	}
	h := New("v", WithHandlers(fake)).Handler(spaTestAssets())

	rec := doLandingRequest(h, http.MethodGet, "/", "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200", rec.Code)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("解析 JSON 着陆页失败：%v", err)
	}
	if !strings.Contains(string(raw["repositories"]), `"items": []`) {
		t.Errorf("repositories 应为 items: []，得 %s", raw["repositories"])
	}
	if !strings.Contains(string(raw["repositories"]), `"pinnedNames": []`) {
		t.Errorf("pinnedNames 应为 []，得 %s", raw["repositories"])
	}

	rec = doLandingRequest(h, http.MethodGet, "/", "")
	if body := rec.Body.String(); !strings.Contains(body, "暂无匿名可读的仓库") {
		t.Errorf("空列表时文本应说明暂无仓库：\n%s", body)
	}
}

// 查询失败降级：仍 200，仓库段提示「仓库列表暂时不可用」并指向公开列表接口；不得泄漏仓库名。
func TestLandingRepositoryQueryFailureDegrades(t *testing.T) {
	t.Parallel()
	fake := &landingFakeHandlers{
		enabled: true,
		err:     errors.New("数据库不可用"),
	}
	h := New("v", WithHandlers(fake)).Handler(spaTestAssets())

	rec := doLandingRequest(h, http.MethodGet, "/", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（体：%s）", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != landingContentTypeText {
		t.Errorf("Content-Type = %q，期望 %q", got, landingContentTypeText)
	}
	body := rec.Body.String()
	for _, want := range []string{"仓库列表暂时不可用", "/api/v1/public/repositories", "协议入口（{repo} 为仓库名）："} {
		if !strings.Contains(body, want) {
			t.Errorf("降级文本缺少 %q：\n%s", want, body)
		}
	}
	if strings.Contains(body, "<!doctype html>") {
		t.Error("降级时不得回退 HTML")
	}

	rec = doLandingRequest(h, http.MethodGet, "/", "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("JSON 降级状态码 = %d，期望 200", rec.Code)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("解析 JSON 着陆页失败：%v", err)
	}
	if got := string(raw["repositories"]); got != "null" {
		t.Errorf("查询失败时 repositories 应为 null，得 %s", got)
	}

	rec = doLandingRequest(h, http.MethodGet, "/llms.txt", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "仓库列表暂时不可用") {
		t.Errorf("/llms.txt 应 200 并降级提示：%d %s", rec.Code, rec.Body.String())
	}
}

// 无数据源（未注入处理器）：着陆页仍能渲染，仓库段省略并给一句说明，不 500、不回退 HTML。
func TestLandingWithoutDataSourceStillRenders(t *testing.T) {
	t.Parallel()
	h := New("v").Handler(spaTestAssets())

	rec := doLandingRequest(h, http.MethodGet, "/", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（体：%s）", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "公开仓库：当前未接入仓库数据源") {
		t.Errorf("无数据源时文本应说明未接入：\n%s", body)
	}
	if strings.Contains(body, "<!doctype html>") {
		t.Error("无数据源时不得回退 HTML")
	}

	rec = doLandingRequest(h, http.MethodGet, "/", "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("JSON 状态码 = %d，期望 200", rec.Code)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("解析 JSON 着陆页失败：%v", err)
	}
	if got := string(raw["repositories"]); got != "null" {
		t.Errorf("无数据源时 repositories 应为 null，得 %s", got)
	}
	if got := string(raw["anonymousAccess"]); got != "false" {
		t.Errorf("无数据源时 anonymousAccess 应为 false，得 %s", got)
	}

	rec = doLandingRequest(h, http.MethodGet, "/llms.txt", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "当前未接入仓库数据源") {
		t.Errorf("/llms.txt 无数据源时应 200 并说明：%d %s", rec.Code, rec.Body.String())
	}
}

// HEAD 与 GET 响应头一致且无响应体（根路径三态与 /llms.txt 都成立）。
func TestLandingHeadMatchesGet(t *testing.T) {
	t.Parallel()
	h := New("v").Handler(spaTestAssets())
	cases := []struct {
		name   string
		path   string
		accept string
	}{
		{name: "根路径文本", path: "/", accept: "*/*"},
		{name: "根路径JSON", path: "/", accept: "application/json"},
		{name: "根路径HTML", path: "/", accept: "text/html"},
		{name: "llms.txt", path: "/llms.txt", accept: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			get := doLandingRequest(h, http.MethodGet, tc.path, tc.accept)
			head := doLandingRequest(h, http.MethodHead, tc.path, tc.accept)
			if head.Code != http.StatusOK || get.Code != http.StatusOK {
				t.Fatalf("GET=%d HEAD=%d，期望均为 200", get.Code, head.Code)
			}
			if head.Body.Len() != 0 {
				t.Errorf("HEAD 不应返回响应体：%q", head.Body.String())
			}
			for _, header := range []string{"Content-Type", "Cache-Control", "Vary", "Link"} {
				if got, want := head.Header().Get(header), get.Header().Get(header); got != want {
					t.Errorf("HEAD 的 %s = %q，与 GET 的 %q 不一致", header, got, want)
				}
			}
		})
	}
}

// /llms.txt 优先于同名静态资源：即使构建产物里出现 llms.txt，也必须输出动态版本。
func TestLLMsTxtTakesPrecedenceOverStaticAsset(t *testing.T) {
	t.Parallel()
	assets := spaTestAssets()
	assets["llms.txt"] = &fstest.MapFile{Data: []byte("静态产物不应被返回")}
	h := New("v").Handler(assets)

	rec := doLandingRequest(h, http.MethodGet, "/llms.txt", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（体：%s）", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "静态产物不应被返回") {
		t.Errorf("同名的静态文件不得盖掉动态 /llms.txt：\n%s", body)
	}
	if !strings.HasPrefix(body, "# JianArtifact") {
		t.Errorf("应输出动态生成的 Markdown：\n%s", body)
	}
}

// 纯函数层的防御性约束：即使输入状态声称「已列出仓库」但匿名开关关闭，三个渲染函数
// 也都不得输出仓库名（JSON 的 repositories 必须为 null）。
func TestLandingRenderNeverLeaksRepositoriesWhenAnonymousDisabled(t *testing.T) {
	t.Parallel()
	data := landingData{
		repositories: api.PublicRepositoryList{
			Items:       []api.Repository{landingTestRepo("secret-repo-x", "maven", "hosted", 5)},
			Total:       1,
			PinnedNames: []string{"secret-repo-x"},
		},
		anonymous: false,
		status:    landingReposListed,
	}
	jsonBody, err := renderLandingJSON(data)
	if err != nil {
		t.Fatalf("渲染 JSON 失败：%v", err)
	}
	outputs := map[string]string{
		"text": string(renderLandingText(data)),
		"json": string(jsonBody),
		"llms": string(renderLLMsTxt(data)),
	}
	for name, out := range outputs {
		if strings.Contains(out, "secret-repo-x") {
			t.Errorf("%s 渲染在匿名关闭时泄漏仓库名：\n%s", name, out)
		}
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(jsonBody, &raw); err != nil {
		t.Fatalf("解析 JSON 着陆页失败：%v", err)
	}
	if got := string(raw["repositories"]); got != "null" {
		t.Errorf("匿名关闭时 repositories 应为 null，得 %s", got)
	}
}

// 只有根路径做 Accept 协商：其它前端路由（带 Accept: application/json 也一样）仍回退
// SPA 首页；未知路径仍 404 JSON，不会被当成着陆页。
func TestAcceptNegotiationOnlyOnRootPath(t *testing.T) {
	t.Parallel()
	h := New("v").Handler(spaTestAssets())

	rec := doLandingRequest(h, http.MethodGet, "/repositories", "application/json")
	if rec.Code != http.StatusOK || rec.Body.String() != spaTestIndex {
		t.Errorf("/repositories 仍应回退 SPA 首页：%d %q", rec.Code, rec.Body.String())
	}

	rec = doLandingRequest(h, http.MethodGet, "/api/v1/nonexistent", "application/json")
	assertJSONNotFound(t, rec, "/api/v1/nonexistent")
}
