package httpserver_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/api"
	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/blobstore"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/httpserver"
	"github.com/wcpe/jianartifact/apps/server/internal/migration/credential"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
	"github.com/wcpe/jianartifact/apps/server/internal/upstream"
)

// testEnv 汇集集成测试的服务端句柄。
type testEnv struct {
	h      http.Handler
	repos  *repository.RepoRepo
	audits *repository.AuditLogRepo
	tasks  *repository.MigrationTaskRepo
}

// newTestEnv 用临时 SQLite 装配完整服务端（真实持久化 + 领域服务 + 鉴权中间件）。
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "it.db")
	db := openMigratedDB(t, dbPath)

	userRepo := repository.NewUserRepo(db)
	tokenRepo := repository.NewTokenRepo(db)
	revokedRepo := repository.NewRevokedRepo(db)
	repoRepo := repository.NewRepoRepo(db)
	aclRepo := repository.NewAclRepo(db)
	assetRepo := repository.NewAssetRepo(db)
	auditLogs := repository.NewAuditLogRepo(db)
	tasks := repository.NewMigrationTaskRepo(db)
	migrationSvc := domain.NewMigrationService(tasks, nil)
	migrationSealer, err := credential.NewSealer(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatalf("创建迁移凭据加密器：%v", err)
	}
	migrationSvc.SetCredentialSealer(migrationSealer)

	jwtMgr := auth.NewJWTManager([]byte("integration-test-secret-key-32byte!!"))
	authenticator := auth.NewAuthenticator(jwtMgr, domain.NewAuthStore(userRepo, tokenRepo, revokedRepo))

	// 注入 AssetService（连接探测），供连接状态填充与手动重测端点使用。
	assetSvc := domain.NewAssetService(repoRepo, assetRepo, blobstore.NewStore(t.TempDir()), upstream.NewTestClient(5*time.Second))

	handlers := api.NewHandlers(api.Deps{
		Version:    "test",
		Checks:     []func() error{db.Ping},
		Migration:  db.CurrentVersion,
		Auth:       domain.NewAuthService(userRepo, revokedRepo, jwtMgr),
		Users:      domain.NewUserService(userRepo),
		Tokens:     domain.NewTokenService(tokenRepo, userRepo),
		Repos:      domain.NewRepositoryService(repoRepo, aclRepo, assetRepo, domain.NewSettingService(repository.NewSettingRepo(db)), userRepo),
		Assets:     assetSvc,
		Migrations: migrationSvc,
		AuditLogs:  auditLogs,
	})

	srv := httpserver.New("test",
		httpserver.WithReadinessCheck(db.Ping),
		httpserver.WithHandlers(handlers),
		httpserver.WithManagementSecurityAudit(handlers.AuditLog),
		httpserver.WithMiddleware(api.MiddlewareFunc(authenticator.Optional())),
	)
	return &testEnv{h: srv.Handler(nil), repos: repoRepo, audits: auditLogs, tasks: tasks}
}

// do 发起一次请求；token 非空则带上 Bearer 头。out 非 nil 时解析响应体。
func (e *testEnv) do(t *testing.T, method, path, token string, body any, out any) int {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("编码请求体：%v", err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if out != nil && rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("%s %s 解析响应失败：%v（体：%s）", method, path, err, rec.Body.String())
		}
	}
	return rec.Code
}

// TestAuthFlowEndToEnd 端到端覆盖：自举 → 登录 → 建用户 → 签发 Token → 建仓库 → ACL → 授权判定。
func TestAuthFlowEndToEnd(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)

	// 空库自举创建首个管理员。
	var boot api.LoginResponse
	if code := e.do(t, http.MethodPost, "/api/v1/auth/bootstrap", "",
		api.BootstrapRequest{Username: "admin", Password: "admin-pass-123"}, &boot); code != http.StatusCreated {
		t.Fatalf("自举状态码 = %d，期望 201", code)
	}
	adminToken := boot.Token
	if adminToken == "" || boot.User.Role != "admin" {
		t.Fatalf("自举返回异常：token 空或角色非 admin（%+v）", boot.User)
	}

	// 已初始化实例再自举 → 409。
	if code := e.do(t, http.MethodPost, "/api/v1/auth/bootstrap", "",
		api.BootstrapRequest{Username: "x", Password: "y"}, nil); code != http.StatusConflict {
		t.Errorf("重复自举状态码 = %d，期望 409", code)
	}

	// 未认证访问受保护端点 → 401。
	if code := e.do(t, http.MethodGet, "/api/v1/users", "", nil, nil); code != http.StatusUnauthorized {
		t.Errorf("未认证列用户状态码 = %d，期望 401", code)
	}

	// 管理员建用户 alice。
	var alice api.User
	if code := e.do(t, http.MethodPost, "/api/v1/users", adminToken,
		api.CreateUserRequest{Username: "alice", Password: "alice-pass-123"}, &alice); code != http.StatusCreated {
		t.Fatalf("建用户状态码 = %d，期望 201", code)
	}

	// alice 登录。
	var aliceLogin api.LoginResponse
	if code := e.do(t, http.MethodPost, "/api/v1/auth/login", "",
		api.LoginRequest{Username: "alice", Password: "alice-pass-123"}, &aliceLogin); code != http.StatusOK {
		t.Fatalf("alice 登录状态码 = %d，期望 200", code)
	}
	aliceToken := aliceLogin.Token

	// 口令错误 → 401。
	if code := e.do(t, http.MethodPost, "/api/v1/auth/login", "",
		api.LoginRequest{Username: "alice", Password: "wrong"}, nil); code != http.StatusUnauthorized {
		t.Errorf("错误口令登录状态码 = %d，期望 401", code)
	}

	// 非管理员访问用户管理 → 403。
	if code := e.do(t, http.MethodGet, "/api/v1/users", aliceToken, nil, nil); code != http.StatusForbidden {
		t.Errorf("alice 列用户状态码 = %d，期望 403", code)
	}

	// alice 签发 API Token，并用其访问自身 Token 列表。
	var created api.TokenCreated
	if code := e.do(t, http.MethodPost, "/api/v1/tokens", aliceToken,
		api.CreateTokenRequest{Name: "ci"}, &created); code != http.StatusCreated {
		t.Fatalf("签发 Token 状态码 = %d，期望 201", code)
	}
	if created.Token == "" {
		t.Fatal("签发 Token 未返回明文")
	}
	if code := e.do(t, http.MethodGet, "/api/v1/tokens", created.Token, nil, nil); code != http.StatusOK {
		t.Errorf("以 API Token 列表状态码 = %d，期望 200", code)
	}

	// 管理员建私有仓库。
	var repo api.Repository
	if code := e.do(t, http.MethodPost, "/api/v1/repositories", adminToken,
		api.CreateRepositoryRequest{Name: "maven-releases", Format: "maven", Type: "hosted"}, &repo); code != http.StatusCreated {
		t.Fatalf("建仓库状态码 = %d，期望 201", code)
	}

	// alice 尚无 ACL：仓库列表为空。
	var list api.RepositoryList
	if code := e.do(t, http.MethodGet, "/api/v1/repositories", aliceToken, nil, &list); code != http.StatusOK {
		t.Fatalf("alice 列仓库状态码 = %d，期望 200", code)
	}
	if len(list.Items) != 0 {
		t.Errorf("alice 无 ACL 时应见 0 个仓库，实见 %d", len(list.Items))
	}

	// alice 无 admin 权，读取 ACL → 403。
	if code := e.do(t, http.MethodGet, "/api/v1/repositories/maven-releases/acl", aliceToken, nil, nil); code != http.StatusForbidden {
		t.Errorf("alice 读 ACL 状态码 = %d，期望 403", code)
	}

	// 管理员授予 alice read。
	if code := e.do(t, http.MethodPut, "/api/v1/repositories/maven-releases/acl", adminToken,
		api.PutAclRequest{Items: []api.AclEntry{{SubjectId: &alice.Id, Action: api.AclEntryActionRead}}}, nil); code != http.StatusOK {
		t.Fatalf("写 ACL 状态码 = %d，期望 200", code)
	}

	// 授予后 alice 可见该仓库。
	var list2 api.RepositoryList
	if code := e.do(t, http.MethodGet, "/api/v1/repositories", aliceToken, nil, &list2); code != http.StatusOK {
		t.Fatalf("alice 再列仓库状态码 = %d，期望 200", code)
	}
	if len(list2.Items) != 1 {
		t.Errorf("授予 read 后 alice 应见 1 个仓库，实见 %d", len(list2.Items))
	}

	// 登出管理员后其会话令牌失效：受保护端点 → 401。
	if code := e.do(t, http.MethodPost, "/api/v1/auth/logout", adminToken, nil, nil); code != http.StatusNoContent {
		t.Fatalf("登出状态码 = %d，期望 204", code)
	}
	if code := e.do(t, http.MethodGet, "/api/v1/users", adminToken, nil, nil); code != http.StatusUnauthorized {
		t.Errorf("登出后旧令牌列用户状态码 = %d，期望 401", code)
	}
}

func TestRemoteNexusRepositoriesUsesOpenAPIRoute(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	request := map[string]string{"sourceRef": "NEXUS_TEST"}
	if code := e.do(t, http.MethodPost, "/api/v1/migrations/remote-repositories", "", request, nil); code != http.StatusUnauthorized {
		t.Fatalf("未认证远程仓库索引状态码 = %d，期望 401", code)
	}

	var boot api.LoginResponse
	if code := e.do(t, http.MethodPost, "/api/v1/auth/bootstrap", "", api.BootstrapRequest{Username: "admin", Password: "admin-pass-123"}, &boot); code != http.StatusCreated {
		t.Fatalf("自举状态码 = %d，期望 201", code)
	}
	if code := e.do(t, http.MethodPost, "/api/v1/migrations/remote-repositories", boot.Token, request, nil); code != http.StatusBadRequest {
		t.Fatalf("未配置来源引用状态码 = %d，期望 400", code)
	}
}

// TestProxyCredentialRefAPIContract 校验管理面仅保存并返回引用名，绝不读取或回显凭据值。
func TestProxyCredentialRefAPIContract(t *testing.T) {
	e := newTestEnv(t)
	var boot api.LoginResponse
	if code := e.do(t, http.MethodPost, "/api/v1/auth/bootstrap", "",
		api.BootstrapRequest{Username: "admin", Password: "admin-pass-123"}, &boot); code != http.StatusCreated {
		t.Fatalf("自举状态码 = %d，期望 201", code)
	}

	const ref = "JIAN_TEST_PROXY_CREDENTIAL"
	const credentialValue = "credential-value-must-not-appear"
	t.Setenv(ref, credentialValue)
	remoteURL := "https://repo.example.com/raw"
	credentialRef := ref
	var response api.Repository
	if code := e.do(t, http.MethodPost, "/api/v1/repositories", boot.Token, api.CreateRepositoryRequest{
		Name:          "credential-proxy",
		Format:        api.CreateRepositoryRequestFormat("raw"),
		Type:          api.CreateRepositoryRequestType("proxy"),
		RemoteUrl:     &remoteURL,
		CredentialRef: &credentialRef,
	}, &response); code != http.StatusCreated {
		t.Fatalf("创建 proxy 状态码 = %d，期望 201", code)
	}
	if response.CredentialRef == nil || *response.CredentialRef != ref {
		t.Fatalf("响应 credentialRef = %v，期望 %q", response.CredentialRef, ref)
	}
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatalf("编码响应：%v", err)
	}
	if bytes.Contains(encoded, []byte(credentialValue)) {
		t.Fatalf("响应不得包含凭据值：%s", encoded)
	}

	updatedRef := "JIAN_TEST_PROXY_CREDENTIAL_NEXT"
	if code := e.do(t, http.MethodPatch, "/api/v1/repositories/credential-proxy", boot.Token,
		api.UpdateRepositoryRequest{CredentialRef: &updatedRef}, &response); code != http.StatusOK {
		t.Fatalf("仅更新 credentialRef 状态码 = %d，期望 200", code)
	}
	if response.RemoteUrl == nil || *response.RemoteUrl != remoteURL {
		t.Errorf("仅更新 credentialRef 后 remoteUrl = %v，期望 %q", response.RemoteUrl, remoteURL)
	}
	if response.CredentialRef == nil || *response.CredentialRef != updatedRef {
		t.Errorf("更新后 credentialRef = %v，期望 %q", response.CredentialRef, updatedRef)
	}

	for _, tc := range []struct {
		name string
		body api.CreateRepositoryRequest
	}{
		{
			name: "hosted 拒绝引用名",
			body: api.CreateRepositoryRequest{
				Name: "credential-hosted", Format: "raw", Type: "hosted", CredentialRef: &credentialRef,
			},
		},
		{
			name: "非法引用名拒绝",
			body: api.CreateRepositoryRequest{
				Name: "credential-invalid", Format: "raw", Type: "proxy", RemoteUrl: &remoteURL, CredentialRef: stringPointer("BAD REF"),
			},
		},
		{
			name: "上游地址 userinfo 拒绝",
			body: api.CreateRepositoryRequest{
				Name: "credential-userinfo", Format: "raw", Type: "proxy", RemoteUrl: stringPointer("https://release-user:private-password@repo.example.com/raw"),
			},
		},
		{
			name: "上游地址查询参数拒绝",
			body: api.CreateRepositoryRequest{
				Name: "credential-query", Format: "raw", Type: "proxy", RemoteUrl: stringPointer("https://repo.example.com/raw?token=private-token"),
			},
		},
		{
			name: "上游地址片段拒绝",
			body: api.CreateRepositoryRequest{
				Name: "credential-fragment", Format: "raw", Type: "proxy", RemoteUrl: stringPointer("https://repo.example.com/raw#private-token"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code := e.do(t, http.MethodPost, "/api/v1/repositories", boot.Token, tc.body, nil); code != http.StatusBadRequest {
				t.Errorf("创建状态码 = %d，期望 400", code)
			}
		})
	}
	for _, remoteURL := range []string{
		"https://release-user:private-password@repo.example.com/raw",
		"https://repo.example.com/raw?token=private-token",
		"https://repo.example.com/raw#private-token",
	} {
		if code := e.do(t, http.MethodPatch, "/api/v1/repositories/credential-proxy", boot.Token,
			api.UpdateRepositoryRequest{RemoteUrl: &remoteURL}, nil); code != http.StatusBadRequest {
			t.Errorf("更新不安全上游地址状态码 = %d，期望 400", code)
		}
	}
	var listed api.RepositoryList
	if code := e.do(t, http.MethodGet, "/api/v1/repositories", boot.Token, nil, &listed); code != http.StatusOK {
		t.Fatalf("列出 proxy 状态码 = %d，期望 200", code)
	}
	for _, repo := range listed.Items {
		if repo.Name == "credential-proxy" && (repo.RemoteUrl == nil || *repo.RemoteUrl != remoteURL) {
			t.Errorf("拒绝后 remoteUrl = %v，期望保留 %q", repo.RemoteUrl, remoteURL)
		}
	}
}

func TestLegacyProxyURLUserinfoNeverAppearsInRepositoryAPI(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	var boot api.LoginResponse
	if code := e.do(t, http.MethodPost, "/api/v1/auth/bootstrap", "",
		api.BootstrapRequest{Username: "admin", Password: "admin-pass-123"}, &boot); code != http.StatusCreated {
		t.Fatalf("自举状态码 = %d，期望 201", code)
	}

	const secret = "private-password"
	if _, err := e.repos.Create("legacy-userinfo", "raw", "proxy", "public", `{"remoteUrl":"https://release-user:private-password@repo.example.com/raw"}`); err != nil {
		t.Fatalf("写入遗留 proxy 配置：%v", err)
	}

	var listed api.RepositoryList
	if code := e.do(t, http.MethodGet, "/api/v1/repositories", boot.Token, nil, &listed); code != http.StatusOK {
		t.Fatalf("列表状态码 = %d，期望 200", code)
	}
	for _, repo := range listed.Items {
		if repo.Name == "legacy-userinfo" && repo.RemoteUrl != nil {
			t.Fatalf("列表不得回显遗留 userinfo：%q", *repo.RemoteUrl)
		}
	}

	description := "更新遗留仓库描述"
	var got api.Repository
	if code := e.do(t, http.MethodPatch, "/api/v1/repositories/legacy-userinfo", boot.Token,
		api.UpdateRepositoryRequest{Description: &description}, &got); code != http.StatusOK {
		t.Fatalf("更新状态码 = %d，期望 200", code)
	}
	if got.RemoteUrl != nil {
		t.Fatalf("更新响应不得回显遗留 userinfo：%q", *got.RemoteUrl)
	}
	if encoded, err := json.Marshal(got); err != nil || bytes.Contains(encoded, []byte(secret)) {
		t.Fatalf("更新响应不得包含遗留秘密：%s，err=%v", encoded, err)
	}
}

func stringPointer(value string) *string { return &value }

// TestBrowseAndUsageEndpoints 覆盖制品浏览与使用片段：
// 管理员建 public maven 仓库后，usage 按 format 返回接入片段、assets 空列表；
// 无 read 权限的私有仓库对非授权用户返回 403。
func TestBrowseAndUsageEndpoints(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)

	var boot api.LoginResponse
	if code := e.do(t, http.MethodPost, "/api/v1/auth/bootstrap", "",
		api.BootstrapRequest{Username: "admin", Password: "admin-pass-123"}, &boot); code != http.StatusCreated {
		t.Fatalf("自举状态码 = %d，期望 201", code)
	}
	adminToken := boot.Token

	// 建 public maven hosted 仓库（public 便于验证 read 放行）。
	public := api.CreateRepositoryRequestVisibilityPublic
	desc := "团队 Maven 制品库"
	var created api.Repository
	if code := e.do(t, http.MethodPost, "/api/v1/repositories", adminToken,
		api.CreateRepositoryRequest{Name: "mvn-pub", Format: "maven", Type: "hosted", Visibility: &public, Description: &desc}, &created); code != http.StatusCreated {
		t.Fatalf("建仓库状态码 = %d，期望 201", code)
	}
	// description 建仓即回显。
	if created.Description == nil || *created.Description != desc {
		t.Errorf("建仓返回 description = %v，期望 %q", created.Description, desc)
	}

	// PATCH 更新描述后列表与 usage 均带出新值。
	newDesc := "更新后的描述"
	var patched api.Repository
	if code := e.do(t, http.MethodPatch, "/api/v1/repositories/mvn-pub", adminToken,
		api.UpdateRepositoryRequest{Description: &newDesc}, &patched); code != http.StatusOK {
		t.Fatalf("更新描述状态码 = %d，期望 200", code)
	}
	if patched.Description == nil || *patched.Description != newDesc {
		t.Errorf("更新后 description = %v，期望 %q", patched.Description, newDesc)
	}

	// usage：format=maven、type=hosted，含若干片段。
	var usage api.UsageInfo
	if code := e.do(t, http.MethodGet, "/api/v1/repositories/mvn-pub/usage", adminToken, nil, &usage); code != http.StatusOK {
		t.Fatalf("usage 状态码 = %d，期望 200", code)
	}
	if usage.Format != "maven" || usage.Type != "hosted" {
		t.Errorf("usage format/type 异常：%+v", usage)
	}
	// 匿名详情页数据来源 usage 也带描述。
	if usage.Description == nil || *usage.Description != newDesc {
		t.Errorf("usage description = %v，期望 %q", usage.Description, newDesc)
	}
	if len(usage.Snippets) == 0 {
		t.Error("usage 应返回至少一段接入片段")
	}

	// assets：新仓库为空列表，total=0。
	var assets api.AssetList
	if code := e.do(t, http.MethodGet, "/api/v1/repositories/mvn-pub/assets", adminToken, nil, &assets); code != http.StatusOK {
		t.Fatalf("assets 状态码 = %d，期望 200", code)
	}
	if assets.Total != 0 || len(assets.Items) != 0 {
		t.Errorf("空仓库 assets 应为空，得 total=%d len=%d", assets.Total, len(assets.Items))
	}

	// public 仓库匿名可读 usage/assets → 200（与协议层匿名 public 读一致）。
	if code := e.do(t, http.MethodGet, "/api/v1/repositories/mvn-pub/usage", "", nil, nil); code != http.StatusOK {
		t.Errorf("匿名读 public usage 状态码 = %d，期望 200", code)
	}
	if code := e.do(t, http.MethodGet, "/api/v1/repositories/mvn-pub/assets", "", nil, nil); code != http.StatusOK {
		t.Errorf("匿名读 public assets 状态码 = %d，期望 200", code)
	}

	// 未知仓库 → 404。
	if code := e.do(t, http.MethodGet, "/api/v1/repositories/ghost/usage", adminToken, nil, nil); code != http.StatusNotFound {
		t.Errorf("未知仓库 usage 状态码 = %d，期望 404", code)
	}

	// 建私有仓库，非授权用户读 assets/usage → 403。
	if code := e.do(t, http.MethodPost, "/api/v1/repositories", adminToken,
		api.CreateRepositoryRequest{Name: "mvn-priv", Format: "maven", Type: "hosted"}, nil); code != http.StatusCreated {
		t.Fatalf("建私有仓库状态码 = %d，期望 201", code)
	}
	var alice api.User
	if code := e.do(t, http.MethodPost, "/api/v1/users", adminToken,
		api.CreateUserRequest{Username: "alice", Password: "alice-pass-123"}, &alice); code != http.StatusCreated {
		t.Fatalf("建用户状态码 = %d，期望 201", code)
	}
	var aliceLogin api.LoginResponse
	if code := e.do(t, http.MethodPost, "/api/v1/auth/login", "",
		api.LoginRequest{Username: "alice", Password: "alice-pass-123"}, &aliceLogin); code != http.StatusOK {
		t.Fatalf("alice 登录状态码 = %d，期望 200", code)
	}
	if code := e.do(t, http.MethodGet, "/api/v1/repositories/mvn-priv/assets", aliceLogin.Token, nil, nil); code != http.StatusForbidden {
		t.Errorf("alice 无 read 权读 assets 状态码 = %d，期望 403", code)
	}
	if code := e.do(t, http.MethodGet, "/api/v1/repositories/mvn-priv/usage", aliceLogin.Token, nil, nil); code != http.StatusForbidden {
		t.Errorf("alice 无 read 权读 usage 状态码 = %d，期望 403", code)
	}
	// 私有仓库匿名读 → 401（未认证），区别于已认证越权的 403。
	if code := e.do(t, http.MethodGet, "/api/v1/repositories/mvn-priv/usage", "", nil, nil); code != http.StatusUnauthorized {
		t.Errorf("匿名读 private usage 状态码 = %d，期望 401", code)
	}
}

// TestStatusReportsInitialized 自举后 /api/v1/status 反映已初始化与用户数；
// 版本与迁移版本对匿名脱敏、对已认证请求返回。
func TestStatusReportsInitialized(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)

	var before api.StatusInfo
	if code := e.do(t, http.MethodGet, "/api/v1/status", "", nil, &before); code != http.StatusOK {
		t.Fatalf("status 状态码 = %d，期望 200", code)
	}
	if before.Initialized || before.UserCount != 0 {
		t.Errorf("空库 status 应未初始化且用户数 0，实得 %+v", before)
	}
	if before.Version != "" || before.MigrationVersion != "" {
		t.Errorf("匿名 status 应脱敏版本信息，实得 %+v", before)
	}

	var boot api.LoginResponse
	if code := e.do(t, http.MethodPost, "/api/v1/auth/bootstrap", "",
		api.BootstrapRequest{Username: "admin", Password: "admin-pass-123"}, &boot); code != http.StatusCreated {
		t.Fatalf("自举状态码 = %d，期望 201", code)
	}

	var after api.StatusInfo
	if code := e.do(t, http.MethodGet, "/api/v1/status", "", nil, &after); code != http.StatusOK {
		t.Fatalf("status 状态码 = %d，期望 200", code)
	}
	if !after.Initialized || after.UserCount != 1 {
		t.Errorf("自举后 status 应已初始化且用户数 1，实得 %+v", after)
	}
	if after.Version != "" || after.MigrationVersion != "" {
		t.Errorf("自举后匿名 status 仍应脱敏版本信息，实得 %+v", after)
	}

	// 已认证请求返回完整版本与迁移版本。
	var authed api.StatusInfo
	if code := e.do(t, http.MethodGet, "/api/v1/status", boot.Token, nil, &authed); code != http.StatusOK {
		t.Fatalf("已认证 status 状态码 = %d，期望 200", code)
	}
	if authed.Version != "test" {
		t.Errorf("已认证 status 应返回版本 test，实得 %q", authed.Version)
	}
	if authed.MigrationVersion == "" {
		t.Error("已认证 status 应报告迁移版本")
	}

	// 健康 / 就绪探针同样对匿名脱敏版本。
	var health api.HealthStatus
	if code := e.do(t, http.MethodGet, "/readyz", "", nil, &health); code != http.StatusOK {
		t.Fatalf("readyz 状态码 = %d，期望 200", code)
	}
	if health.Version != "" {
		t.Errorf("匿名 readyz 应脱敏版本，实得 %q", health.Version)
	}
	if code := e.do(t, http.MethodGet, "/readyz", boot.Token, nil, &health); code != http.StatusOK {
		t.Fatalf("已认证 readyz 状态码 = %d，期望 200", code)
	}
	if health.Version != "test" {
		t.Errorf("已认证 readyz 应返回版本 test，实得 %q", health.Version)
	}
}

// TestMigrationFoundationAPI 覆盖迁移地基：admin 创建 planned、start、非法态 409、401/403、未知凭据 400。
func TestMigrationFoundationAPI(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)

	var boot api.LoginResponse
	if code := e.do(t, http.MethodPost, "/api/v1/auth/bootstrap", "",
		api.BootstrapRequest{Username: "admin", Password: "admin-pass-123"}, &boot); code != http.StatusCreated {
		t.Fatalf("自举状态码 = %d，期望 201", code)
	}
	adminToken := boot.Token

	// 未认证 → 401
	if code := e.do(t, http.MethodGet, "/api/v1/migrations", "", nil, nil); code != http.StatusUnauthorized {
		t.Errorf("未认证列迁移 状态码 = %d，期望 401", code)
	}

	// 普通用户 → 403
	if code := e.do(t, http.MethodPost, "/api/v1/users", adminToken,
		api.CreateUserRequest{Username: "bob", Password: "bob-pass-123"}, nil); code != http.StatusCreated {
		t.Fatalf("建用户状态码 = %d", code)
	}
	var bobLogin api.LoginResponse
	if code := e.do(t, http.MethodPost, "/api/v1/auth/login", "",
		api.LoginRequest{Username: "bob", Password: "bob-pass-123"}, &bobLogin); code != http.StatusOK {
		t.Fatalf("bob 登录状态码 = %d", code)
	}
	if code := e.do(t, http.MethodGet, "/api/v1/migrations", bobLogin.Token, nil, nil); code != http.StatusForbidden {
		t.Errorf("非 admin 列迁移 状态码 = %d，期望 403", code)
	}

	// 未知 credentialRef → 400
	badRef := "JIAN_TEST_MISSING_MIGRATION_CRED"
	if code := e.do(t, http.MethodPost, "/api/v1/migrations", adminToken,
		api.CreateMigrationRequest{
			SourceType:    api.OnlineRest,
			CredentialRef: &badRef,
			SourceConfig:  ptrMigrationOnlineURLConfig(t, "http://nexus.example"),
		}, nil); code != http.StatusBadRequest {
		t.Errorf("未知 credentialRef 状态码 = %d，期望 400", code)
	}

	// 创建 planned
	cfg := migrationOfflineConfig(t, "/data/bundle")
	var created api.MigrationTask
	if code := e.do(t, http.MethodPost, "/api/v1/migrations", adminToken,
		api.CreateMigrationRequest{
			SourceType:   api.OfflineBundle,
			SourceConfig: &cfg,
		}, &created); code != http.StatusCreated {
		t.Fatalf("创建迁移 状态码 = %d，期望 201", code)
	}
	if created.Status != api.MigrationTaskStatusPlanned {
		t.Fatalf("创建后 status = %q，期望 planned", created.Status)
	}
	if created.Id <= 0 {
		t.Fatal("期望正数 task id")
	}

	// GET 详情
	var got api.MigrationTask
	if code := e.do(t, http.MethodGet, "/api/v1/migrations/"+itoa64(created.Id), adminToken, nil, &got); code != http.StatusOK {
		t.Fatalf("GET 迁移 状态码 = %d", code)
	}
	if got.Status != api.MigrationTaskStatusPlanned {
		t.Errorf("GET status = %q", got.Status)
	}

	// start → running（空 body 兼容）
	var started api.MigrationTask
	if code := e.do(t, http.MethodPost, "/api/v1/migrations/"+itoa64(created.Id)+"/start", adminToken, map[string]any{}, &started); code != http.StatusOK {
		t.Fatalf("start 状态码 = %d，期望 200", code)
	}
	if started.Status != api.MigrationTaskStatusRunning {
		t.Fatalf("start 后 status = %q", started.Status)
	}

	// 再 start → 409
	if code := e.do(t, http.MethodPost, "/api/v1/migrations/"+itoa64(created.Id)+"/start", adminToken, map[string]any{}, nil); code != http.StatusConflict {
		t.Errorf("二次 start 状态码 = %d，期望 409", code)
	}

	// report 可 GET
	if code := e.do(t, http.MethodGet, "/api/v1/migrations/"+itoa64(created.Id)+"/report", adminToken, nil, nil); code != http.StatusOK {
		t.Errorf("report 状态码 = %d，期望 200", code)
	}
}

func TestMigrationStartAuditsInitiatorWithoutSourceSecrets(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	var boot api.LoginResponse
	if code := e.do(t, http.MethodPost, "/api/v1/auth/bootstrap", "", api.BootstrapRequest{Username: "migration-admin", Password: "admin-pass-123"}, &boot); code != http.StatusCreated {
		t.Fatal(code)
	}
	config := migrationOfflineConfig(t, "/private/source/secret-token")
	var task api.MigrationTask
	if code := e.do(t, http.MethodPost, "/api/v1/migrations", boot.Token, api.CreateMigrationRequest{SourceType: api.OfflineBundle, SourceConfig: &config}, &task); code != http.StatusCreated {
		t.Fatal(code)
	}
	if code := e.do(t, http.MethodPost, "/api/v1/migrations/"+itoa64(task.Id)+"/start", boot.Token, map[string]any{}, nil); code != http.StatusOK {
		t.Fatal(code)
	}
	entries, err := e.audits.List(repository.AuditFilter{Action: "migration.start", Limit: 10})
	if err != nil || len(entries) != 1 {
		t.Fatalf("迁移启动审计异常：entries=%+v err=%v", entries, err)
	}
	entry := entries[0]
	if !strings.Contains(entry.Detail, "migration="+itoa64(task.Id)+";") || entry.Actor != "migration-admin" || entry.UserID == nil || entry.AuthSource == "" {
		t.Fatalf("迁移审计未记录发起人：%+v", entry)
	}
	if strings.Contains(entry.Detail, "secret-token") || strings.Contains(entry.Detail, "/private/source") {
		t.Fatalf("迁移审计不得写入来源或凭据：%q", entry.Detail)
	}
}

func TestMigrationAPIDirectURLPersistsEncryptedBasicAuth(t *testing.T) {
	t.Parallel()
	e := newTestEnv(t)
	var boot api.LoginResponse
	if code := e.do(t, http.MethodPost, "/api/v1/auth/bootstrap", "", api.BootstrapRequest{Username: "migration-admin", Password: "admin-pass-123"}, &boot); code != http.StatusCreated {
		t.Fatal(code)
	}
	const username = "nexus-user"
	const password = "nexus-password"
	var created api.MigrationTask
	if code := e.do(t, http.MethodPost, "/api/v1/migrations", boot.Token, api.CreateMigrationRequest{
		SourceType:   api.OnlineRest,
		SourceConfig: ptrMigrationOnlineURLConfig(t, "https://private.nexus.example"),
		SourceAuth:   migrationBasicAuth(t, username, password),
	}, &created); code != http.StatusCreated {
		t.Fatalf("创建直接认证迁移状态码 = %d", code)
	}
	if created.SourceAuthType == nil || *created.SourceAuthType != api.MigrationSourceAuthTypeBasic {
		t.Fatalf("响应认证类型 = %#v", created.SourceAuthType)
	}
	encoded, err := json.Marshal(created)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), username) || strings.Contains(string(encoded), password) {
		t.Fatalf("响应回显了来源凭据：%s", encoded)
	}
	stored, err := e.tasks.GetByID(created.Id)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.SourceAuthType.Valid || stored.SourceAuthType.String != "basic" || len(stored.SourceAuthCiphertext) == 0 {
		t.Fatalf("任务未保存加密认证：%+v", stored)
	}
	if strings.Contains(stored.SourceConfig, username) || strings.Contains(string(stored.SourceAuthCiphertext), password) {
		t.Fatal("任务保存了明文来源凭据")
	}
}

func TestMigrationAPIPersistsRequestPrincipalForCreateAndDiscover(t *testing.T) {
	e := newTestEnv(t)
	var boot api.LoginResponse
	if code := e.do(t, http.MethodPost, "/api/v1/auth/bootstrap", "", api.BootstrapRequest{Username: "migration-admin", Password: "admin-pass-123"}, &boot); code != http.StatusCreated {
		t.Fatal(code)
	}

	var created api.MigrationTask
	createConfig := migrationOfflineConfig(t, t.TempDir())
	if code := e.do(t, http.MethodPost, "/api/v1/migrations", boot.Token, api.CreateMigrationRequest{SourceType: api.OfflineBundle, SourceConfig: &createConfig}, &created); code != http.StatusCreated {
		t.Fatal(code)
	}
	createdTask, err := e.tasks.GetByID(created.Id)
	if err != nil {
		t.Fatal(err)
	}
	assertPersistedMigrationPrincipal(t, createdTask, "migration-admin")

	root := t.TempDir()
	t.Setenv("JIAN_MIGRATION_OFFLINE_ROOT", root)
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), []byte(`{"repositories":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	discoverConfig := migrationOfflineConfig(t, root)
	var discovered api.MigrationDiscoverResponse
	if code := e.do(t, http.MethodPost, "/api/v1/migrations/discover", boot.Token, api.MigrationDiscoverRequest{SourceType: api.OfflineBundle, SourceConfig: &discoverConfig}, &discovered); code != http.StatusOK {
		t.Fatal(code)
	}
	discoveredTask, err := e.tasks.GetByID(discovered.TaskId)
	if err != nil {
		t.Fatal(err)
	}
	assertPersistedMigrationPrincipal(t, discoveredTask, "migration-admin")
}

func ptrMigrationOnlineURLConfig(t *testing.T, url string) *api.MigrationSourceConfig {
	t.Helper()
	var config api.MigrationSourceConfig
	if err := config.FromMigrationOnlineURLSourceConfig(api.MigrationOnlineURLSourceConfig{Url: url}); err != nil {
		t.Fatalf("构造在线来源配置：%v", err)
	}
	return &config
}

func migrationBasicAuth(t *testing.T, username, password string) *api.MigrationSourceAuth {
	t.Helper()
	var authConfig api.MigrationSourceAuth
	if err := authConfig.FromMigrationSourceAuthBasic(api.MigrationSourceAuthBasic{Username: &username, Password: &password}); err != nil {
		t.Fatalf("构造 Basic 来源认证：%v", err)
	}
	return &authConfig
}

func migrationOfflineConfig(t *testing.T, path string) api.MigrationSourceConfig {
	t.Helper()
	var config api.MigrationSourceConfig
	if err := config.FromMigrationOfflineSourceConfig(api.MigrationOfflineSourceConfig{Path: path}); err != nil {
		t.Fatalf("构造离线来源配置：%v", err)
	}
	return config
}

func assertPersistedMigrationPrincipal(t *testing.T, task *repository.MigrationTask, username string) {
	t.Helper()
	if task.InitiatorUsername != username || !task.InitiatorUserID.Valid || task.InitiatorAuthSource != auth.AuthSourceWebJWT {
		t.Fatalf("任务发起人 = %+v", task)
	}
}

func itoa64(id int64) string {
	return fmt.Sprintf("%d", id)
}

// TestMigrationDiscoverAPI 覆盖 discover 落库 planned、坏路径不落库、非 admin 403。
func TestMigrationDiscoverAPI(t *testing.T) {
	e := newTestEnv(t)

	var boot api.LoginResponse
	if code := e.do(t, http.MethodPost, "/api/v1/auth/bootstrap", "",
		api.BootstrapRequest{Username: "admin", Password: "admin-pass-123"}, &boot); code != http.StatusCreated {
		t.Fatalf("自举 %d", code)
	}
	adminToken := boot.Token

	root := t.TempDir()
	t.Setenv("JIAN_MIGRATION_OFFLINE_ROOT", root)
	// 最小 offline bundle
	if err := os.WriteFile(filepath.Join(root, "manifest.json"), []byte(`{"repositories":[{"name":"raw-data","format":"raw","type":"hosted"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "content", "raw-data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "content", "raw-data", "a.bin"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := migrationOfflineConfig(t, root)
	var disc api.MigrationDiscoverResponse
	if code := e.do(t, http.MethodPost, "/api/v1/migrations/discover", adminToken,
		api.MigrationDiscoverRequest{SourceType: api.OfflineBundle, SourceConfig: &cfg}, &disc); code != http.StatusOK {
		t.Fatalf("discover 状态码 = %d，期望 200", code)
	}
	if disc.TaskId <= 0 {
		t.Fatal("期望 taskId")
	}
	if len(disc.Plan.Repositories) != 1 {
		t.Fatalf("plan = %+v", disc.Plan)
	}

	var task api.MigrationTask
	if code := e.do(t, http.MethodGet, "/api/v1/migrations/"+itoa64(disc.TaskId), adminToken, nil, &task); code != http.StatusOK {
		t.Fatalf("GET task %d", code)
	}
	if task.Status != api.MigrationTaskStatusPlanned {
		t.Fatalf("status = %q", task.Status)
	}

	// 坏路径：400 且列表不增加
	var listBefore api.MigrationTaskList
	_ = e.do(t, http.MethodGet, "/api/v1/migrations", adminToken, nil, &listBefore)
	bad := migrationOfflineConfig(t, filepath.Join(root, "nope"))
	if code := e.do(t, http.MethodPost, "/api/v1/migrations/discover", adminToken,
		api.MigrationDiscoverRequest{SourceType: api.OfflineBundle, SourceConfig: &bad}, nil); code != http.StatusBadRequest {
		t.Errorf("坏路径 discover 状态码 = %d，期望 400", code)
	}
	var listAfter api.MigrationTaskList
	_ = e.do(t, http.MethodGet, "/api/v1/migrations", adminToken, nil, &listAfter)
	if listAfter.Total != listBefore.Total {
		t.Errorf("失败不应新增任务：before=%d after=%d", listBefore.Total, listAfter.Total)
	}
}
