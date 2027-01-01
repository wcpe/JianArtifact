# 功能规格：根路径内容协商着陆页与 /llms.txt

> 状态：开发完成，验收通过，待发版（2027-01-01 用户确认）　·　关联 PRD：FR-183　·　分支：feat/agent-friendly-landing

## 1. 背景与目标

`curl https://<实例>/` 与浏览器一样拿到 491 字节的 SPA `index.html` 骨架（`Accept: */*` 也照样回 HTML）：脚本执行前零信息量，AI agent 与自动化看不到仓库列表，也看不到该用哪些接口。而匿名可用的 `GET /api/v1/public/repositories` 与各格式协议路径（`/repository/{repo}/{path}` 等）早已存在，只是没有任何「入口发现」机制把调用方带过去。

目标：`GET /` 按 `Accept` 头做内容协商——浏览器（显式 `text/html`）继续拿 SPA 页；非浏览器（`curl` 默认 `*/*`）拿一份可读的纯文本着陆页，列出匿名可读仓库与协议 / 接口入口；显式 `Accept: application/json` 拿同内容的 JSON；另提供 `/llms.txt`（llmstxt.org 约定的 Markdown 入口）与 `Link` 响应头。属于 P2（与 FR-178 / FR-179 同一条「面向 AI agent」主题线）。

## 2. 需求（要什么）

- **R1 根路径按 `Accept` 内容协商（仅 `/`）**：
  - `Accept` 显式含 `text/html` 或 `application/xhtml+xml` → 现状不变：SPA `index.html`；
  - 否则 `Accept` 显式含 `application/json` → JSON 着陆页；
  - 其余（`*/*`、`text/plain`、缺失、其它）→ `text/plain` 着陆页。
  - 三者均带 `Vary: Accept`（同一 URL 的内容随 `Accept` 变）与 `Cache-Control: no-cache`（与 index 一致）。
- **R2 着陆页内容**（文本与 JSON 同源）：
  - 说明这是 JianArtifact 制品仓库；
  - 公开仓库列表（`name` / `format` / `type` / `artifactCount`）——口径与 `GET /api/v1/public/repositories` 完全一致（public ∪ 匿名主体被授 read；置顶优先）。**全局匿名访问开关关闭时两个入口都不得列出任何仓库名**，并明确提示「匿名访问已关闭，需凭据」；
  - 协议入口模板：Maven / Raw `/repository/{repo}/{path}`、npm `/npm/{repo}/{package}`、PyPI `/pypi/{repo}/simple/{project}/`、Go `/go/{repo}/{module}/@v/list`、Cargo `/cargo/{repo}/config.json`、NuGet `/nuget/{repo}/v3/index.json`、OCI `/v2/{repo}/{image}/manifests/{reference}`；
  - 常用接口：`/api/v1/public/repositories`、`/llms.txt`、`/healthz`、`/readyz`；认证方式（`Authorization: Bearer <令牌>` 或 Basic）；CLI 提示（`jianartifact query repos --server <实例地址>`，见 FR-179）；
  - **不含版本号**：匿名响应不暴露版本，遵循既有 `versionFor` 口径（匿名恒为空串）。
- **R3 JSON 着陆页**：稳定字段名，便于程序消费（见 §3.3）。
- **R4 `/llms.txt`**：Markdown 文本，`text/plain; charset=utf-8`，与着陆页同源数据（含当前公开仓库列表）。
- **R5 发现机制**：根响应的 `Link` 头声明 `</llms.txt>; rel="describedby"` 与 `</api/v1/public/repositories>; rel="alternate"; type="application/json"`（HTML 响应也算上，非破坏性）。
- **不做（范围外）**：不按 `User-Agent` 嗅探（脆弱、可伪造）；不改 `/api/v1/public/repositories` 的响应结构；不改其它前端路由的 SPA 回退；不做 `/.well-known/api-catalog` 与 OpenAPI 托管；不加缓存层（每次 `/` 的查询成本与 `GET /api/v1/public/repositories` 相同）。

## 3. 设计（怎么做）

### 3.1 判定与位置（`internal/httpserver`）

- 改 `mountStatic` 的 `NoRoute`：根分支（`name == ""`）由「无条件 `serveIndex`」改为按 `Accept` 协商；其余路径（静态资源命中、前端路由白名单、404 JSON、协议前缀拒绝）行为原样。
- `Accept` 解析写成一个纯函数（`acceptKind(accept string) landingKind`）：按逗号拆分、去参数（`;q=…` 等），`text/html` 或 `application/xhtml+xml` 存在即 HTML（显式偏好优先）；否则 `application/json` 存在即 JSON；否则文本。`*/*` 与缺失头都落文本。
- `/llms.txt` 走 `NoRoute` 的显式分支（不登记进 `spaRoutePrefixes`）：命中即输出 Markdown，`Cache-Control: no-cache`。它必须优先于静态资源查找（避免未来 `public/llms.txt` 把动态版本盖掉），但仍在协议前缀拒绝之后。
- 根路径与 `/llms.txt` 的 `HEAD` 与 `GET` 同行为（响应头一致、无体）。

### 3.2 数据来源（`internal/api`）

- 把 `ListPublicRepositories` 的计算部分提取为私有方法 `publicRepositoryList() (PublicRepositoryList, error)`（`listAllRepositories` + `ReadableRepoIDs(rows, AnonymousSubject())` + `globalPinnedNames`），`ListPublicRepositories` 改为先过 `anonymousAllowed` 再调用它——行为逐字不变。
- 新增方法 `PublicRepositorySnapshot() (PublicRepositoryList, bool, error)`：`bool` 表示匿名访问开关是否开启；关闭时返回零值列表与 `false`，不查仓库；查询失败返回错误。
- `httpserver` 侧以小型接口做类型断言（`PublicRepositorySnapshot() (api.PublicRepositoryList, bool, error)`），不新增 `Option` 接线；`ServerInterface` 为 nil 或不实现该接口（测试装配）时，着陆页仍能渲染（仓库段省略并给一句说明），不 500、不回退 HTML。
- 仓库列表查询失败：着陆页仍 200，仓库段降级为「仓库列表暂时不可用」+ 指向 `/api/v1/public/repositories`。

### 3.3 渲染（`internal/httpserver/landing.go`）

三个纯函数（入参为 `landingData`：版本不参与、公开仓库快照、匿名开关）：`renderLandingText` / `renderLandingJSON` / `renderLLMsTxt`。

**文本着陆页（`text/plain; charset=utf-8`）示例：**

```
JianArtifact 制品仓库

公开仓库（匿名可读，GET /api/v1/public/repositories）：
  maven-releases    maven  hosted  340 artifacts
  maven-snapshots   maven  hosted  127752 artifacts
  npm-releases      npm    hosted  36 artifacts

协议入口（{repo} 为仓库名）：
  Maven / Raw   /repository/{repo}/{path}
  npm           /npm/{repo}/{package}
  PyPI          /pypi/{repo}/simple/{project}/
  Go            /go/{repo}/{module}/@v/list
  Cargo         /cargo/{repo}/config.json
  NuGet         /nuget/{repo}/v3/index.json
  OCI           /v2/{repo}/{image}/manifests/{reference}

常用接口：
  GET /api/v1/public/repositories   公开仓库列表（JSON）
  GET /llms.txt                     本说明的 Markdown 版
  GET /healthz  GET /readyz         存活 / 就绪探针

认证：Authorization: Bearer <令牌> 或 Basic；CLI：jianartifact query repos --server <实例地址>
```

匿名访问关闭时，仓库段换成一行说明（不含任何仓库名）：

```
公开仓库：匿名访问已关闭，请携带凭据访问 /api/v1/...
```

**JSON 着陆页（`application/json; charset=utf-8`）：**

```json
{
  "service": "jianartifact",
  "anonymousAccess": true,
  "repositories": {
    "items": [
      { "name": "maven-releases", "format": "maven", "type": "hosted", "artifactCount": 340 }
    ],
    "total": 1,
    "pinnedNames": ["maven-releases"]
  },
  "endpoints": {
    "publicRepositories": "/api/v1/public/repositories",
    "llmsTxt": "/llms.txt",
    "healthz": "/healthz",
    "readyz": "/readyz"
  },
  "protocols": {
    "maven": "/repository/{repo}/{path}",
    "npm": "/npm/{repo}/{package}",
    "pypi": "/pypi/{repo}/simple/{project}/",
    "go": "/go/{repo}/{module}/@v/list",
    "cargo": "/cargo/{repo}/config.json",
    "nuget": "/nuget/{repo}/v3/index.json",
    "oci": "/v2/{repo}/{image}/manifests/{reference}"
  }
}
```

- `repositories.items` 复用 `api.Repository` 的既有 JSON 形状（字段与 `/api/v1/public/repositories` 一致，不裁剪、不改名）；`pinnedNames` 同该端点语义。
- 匿名访问关闭时 `anonymousAccess=false` 且 `repositories` 为 `null`（与「开关开启但列表为空」的 `items: []` 区分开）。
- 文本用 `bytes.Buffer` 排版；`repositories` 按「置顶优先、其余按名称升序」渲染（与 `PublicRepositoryList` 的 pinnedNames 语义一致）。

**`/llms.txt`（Markdown，`text/plain; charset=utf-8`）**：llmstxt.org 约定结构——`# JianArtifact` 标题、一句 `>` 摘要、`## 公开仓库`（列当前仓库与 `/api/v1/public/repositories` 链接）、`## 协议入口`、`## 常用接口`、`## 认证` 小节。

### 3.4 响应头

| 响应        | Content-Type                      | 其它                                                                                   |
| ----------- | --------------------------------- | -------------------------------------------------------------------------------------- |
| `/` → HTML  | `text/html; charset=utf-8`        | `Vary: Accept`、`Link`、`Cache-Control: no-cache`（新增 `Vary` 与 `Link`，其余同现状） |
| `/` → 文本  | `text/plain; charset=utf-8`       | `Vary: Accept`、`Link`、`Cache-Control: no-cache`                                      |
| `/` → JSON  | `application/json; charset=utf-8` | `Vary: Accept`、`Link`、`Cache-Control: no-cache`                                      |
| `/llms.txt` | `text/plain; charset=utf-8`       | `Link`、`Cache-Control: no-cache`                                                      |

### 3.5 受影响的既有断言

- FR-178 的用例把 `/llms.txt` 当作「必须 404 JSON」的样例（`server_test.go` 的 `TestUnknownPathReturnsJSONNotFound`）：本 FR 后它是真实端点，从 404 列表移出并补 200 用例；`docs/specs/agent-friendly-query.md` 的验收行与 PRD FR-178 行加一句「`/llms.txt` 的 404 断言自 FR-183 起改为真实端点」的注记（历史正文不改写）。
- 直接请求 `/` 且未设 `Accept` 头的既有用例（`TestStaticAndSPAFallback`、`TestWhitelistedFrontendRoutesFallbackToIndex` 等）改为显式带 `Accept: text/html`，并新增「无 Accept / `*/*` → 文本」「`application/json` → JSON」用例。

## 4. 任务拆分

- [x] `internal/api`：提取 `publicRepositoryList`；新增 `PublicRepositorySnapshot()`；单元测试（匿名开 / 关、查询失败）
- [x] `internal/httpserver`：`landing.go`（Accept 判定 + 三种渲染）与 `mountStatic` 根分支协商、`/llms.txt` 分支、`Vary` / `Link` 头
- [x] 测试：Accept 三态、匿名开 / 关不泄漏仓库名、无数据源、查询失败降级、HEAD、`/llms.txt`、404 列表修订
- [x] 文档同步：PRD FR-183 行、specs/README 表、ARCHITECTURE、API.md、CHANGELOG 未发布段、FR-178 相关注记
- [x] 质量门全绿 + 部署后实机 `curl` 复验（用户确认）

## 5. 验收标准

- `curl <实例地址>/`（默认 `Accept: */*`）→ 200 `text/plain` 着陆页：含匿名可读仓库列表、协议入口、常用接口与 `/llms.txt` 指向；不含 HTML 骨架、不含版本号。
- `curl -H 'Accept: text/html' <实例地址>/` → 200 `text/html`，内容与现状 SPA index 一致（浏览器无感）。
- `curl -H 'Accept: application/json' <实例地址>/` → 200 JSON：`service` / `anonymousAccess` / `repositories` / `endpoints` / `protocols` 字段齐全，`repositories.items` 与 `/api/v1/public/repositories` 同形。
- `curl <实例地址>/llms.txt` → 200 `text/plain`（Markdown），含公开仓库列表与入口链接。
- 三种根响应均带 `Vary: Accept` 与 `Link`；`/llms.txt` 带 `Cache-Control: no-cache`。
- 匿名访问关闭时：`/`（文本与 JSON）与 `/llms.txt` 均不出现任何仓库名，提示需凭据；`/api/v1/public/repositories` 仍 401（不变）。
- 白名单前端路由（`/repositories` 等）与静态资源行为不变；其它未知路径仍 404 JSON。
- 质量门（Go 后端与前端）全绿；部署后实机三条 `curl` 复验通过须用户确认。

## 6. 风险 / 待定

- `Accept: */*` 的通用探测（链接预览、uptime 监控）从此拿到纯文本而非 HTML 首页。浏览器与爬虫恒显式带 `text/html`，不受影响；可接受。
- 着陆页每次请求会查一次仓库列表（与 `GET /api/v1/public/repositories` 同成本）。若成为热点，后续可加短 TTL 缓存（本期不做）。
- 协议入口模板为静态清单：`JIAN_ENABLED_FORMATS` 里被停用的格式访问会 404（与 `/api/v1/public/repositories` 目前不按格式过滤的做法一致，本期不额外标注）。
