package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// 仓库列表分页的回归测试：非管理员与匿名请求此前把 total 改写成「当前页可见条数」，
// 而前端（listAllRepositories）正是按 total 判断要不要继续翻页，于是可见仓库超过单页
// 上限时永远只加载第一页；公开列表则固定在默认 20 条。这里锁住两件事：
// 总数按「全部可见仓库」计，且跨批次读取不丢条目、不泄漏私有仓库。

// repoListTestEnv 是仓库列表测试环境（仅需仓库仓储与处理器，保持自足）。
type repoListTestEnv struct {
	handlers *Handlers
	repos    *repository.RepoRepo
	assets   *repository.AssetRepo
}

func newRepoListTestEnv(t *testing.T) *repoListTestEnv {
	t.Helper()
	gin.SetMode(gin.ReleaseMode)
	db := openAPITestDB(t)
	users := repository.NewUserRepo(db)
	if _, err := users.Create("admin", "hash", "admin"); err != nil {
		t.Fatalf("创建 admin：%v", err)
	}
	if _, err := users.Create("member", "hash", "user"); err != nil {
		t.Fatalf("创建 member：%v", err)
	}
	repoRepo := repository.NewRepoRepo(db)
	repoSvc := domain.NewRepositoryService(
		repoRepo,
		repository.NewAclRepo(db),
		repository.NewAssetRepo(db),
		domain.NewSettingService(repository.NewSettingRepo(db)),
		users,
	)
	return &repoListTestEnv{
		handlers: NewHandlers(Deps{
			Repos:    repoSvc,
			Settings: domain.NewSettingService(repository.NewSettingRepo(db)),
		}),
		repos: repoRepo, assets: repository.NewAssetRepo(db),
	}
}

func (e *repoListTestEnv) seed(t *testing.T, name, visibility string) {
	t.Helper()
	if _, err := e.repos.Create(name, "raw", "hosted", visibility, "{}"); err != nil {
		t.Fatalf("创建仓库 %s：%v", name, err)
	}
}

// repoListMember 返回一个非管理员主体（普通登录用户）。
func repoListMember() *auth.Principal {
	return &auth.Principal{UserID: 2, Kind: auth.KindSession}
}

func serveRepoList(e *repoListTestEnv, principal *auth.Principal, path string) *httptest.ResponseRecorder {
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if principal != nil {
			c.Set("auth.principal", principal)
		}
	})
	siw := ServerInterfaceWrapper{
		Handler: e.handlers,
		ErrorHandler: func(c *gin.Context, err error, statusCode int) {
			c.JSON(statusCode, gin.H{"msg": err.Error()})
		},
	}
	router.GET("/api/v1/repositories", siw.ListRepositories)
	router.GET("/api/v1/public/repositories", siw.ListPublicRepositories)

	req := httptest.NewRequest(http.MethodGet, path, strings.NewReader(""))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

// 普通用户与匿名列表都应跨越单批 100 条仓库后继续翻页，且只统计可读仓库。
func TestRepositoryListPaginationFiltersVisibleRepositoriesAcrossBatches(t *testing.T) {
	env := newRepoListTestEnv(t)
	const visibleCount = 101
	for i := 0; i < visibleCount; i++ {
		env.seed(t, fmt.Sprintf("list-public-%03d", i), "public")
	}
	env.seed(t, "list-private", "private")

	for _, tc := range []struct {
		name      string
		principal *auth.Principal
	}{
		{name: "普通用户", principal: repoListMember()},
		{name: "匿名用户", principal: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := serveRepoList(env, tc.principal, "/api/v1/repositories?page=6&page_size=20")
			if rec.Code != http.StatusOK {
				t.Fatalf("仓库列表应 200，得 %d：%s", rec.Code, rec.Body.String())
			}
			var out RepositoryList
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("解析仓库列表失败：%v", err)
			}
			if out.Total != visibleCount {
				t.Fatalf("可见仓库总数应为 %d，得 %d", visibleCount, out.Total)
			}
			if len(out.Items) != 1 || out.Items[0].Name != "list-public-100" {
				t.Fatalf("第 6 页应为最后一个公开仓库，得 %+v", out.Items)
			}
		})
	}
}

// 公开列表不受默认 20 条分页限制，且不得泄漏私有仓库。
func TestListPublicRepositoriesReturnsAllVisibleRepositories(t *testing.T) {
	env := newRepoListTestEnv(t)
	const visibleCount = 21
	for i := 0; i < visibleCount; i++ {
		env.seed(t, fmt.Sprintf("public-list-%03d", i), "public")
	}
	env.seed(t, "private-list", "private")

	rec := serveRepoList(env, nil, "/api/v1/public/repositories")
	if rec.Code != http.StatusOK {
		t.Fatalf("公开列表应 200，得 %d：%s", rec.Code, rec.Body.String())
	}
	var out RepositoryList
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析公开列表失败：%v", err)
	}
	if out.Total != visibleCount || len(out.Items) != visibleCount {
		t.Fatalf("公开列表应完整返回 %d 个仓库，得 total=%d items=%d", visibleCount, out.Total, len(out.Items))
	}
	for _, item := range out.Items {
		if item.Name == "private-list" {
			t.Fatalf("公开列表不应泄漏私有仓库：%+v", item)
		}
	}
}

func TestRepoListSortVisibleBeforePaging(t *testing.T) {
	e := newRepoListTestEnv(t)
	// 创建顺序刻意不同于各列顺序，私有仓位于统计值中间，同时覆盖同值分界。
	for _, row := range []struct {
		name, kind, vis string
		sizes           []int64
	}{
		{"z", "proxy", "public", []int64{1, 1}},
		{"hidden", "hosted", "private", []int64{4}},
		{"a", "hosted", "public", []int64{8}},
		{"m", "group", "public", nil},
		{"b", "hosted", "public", []int64{3}},
	} {
		id, err := e.repos.Create(row.name, "raw", row.kind, row.vis, "{}")
		if err != nil {
			t.Fatal(err)
		}
		for i, size := range row.sizes {
			if err := e.assets.Upsert(id, fmt.Sprintf("item-%d", i), "hash", size, "text/plain", "", ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, who := range []*auth.Principal{nil, repoListMember(), sessionPrincipal(1, "admin")} {
		expected := map[string]string{"artifact_count": "m,a,b,z", "total_size": "m,z,b,a", "type": "m,a,b,z", "name": "a,b,m,z", "created_at": "z,a,m,b"}
		if who != nil && who.IsAdmin() {
			expected = map[string]string{"artifact_count": "m,hidden,a,b,z", "total_size": "m,z,b,hidden,a", "type": "m,hidden,a,b,z", "name": "a,b,hidden,m,z", "created_at": "z,hidden,a,m,b"}
		}
		for field, asc := range expected {
			for _, order := range []string{"asc", "desc"} {
				names := strings.Split(asc, ",")
				if order == "desc" {
					slices.Reverse(names)
				}
				for i, n := range names {
					rec := serveRepoList(e, who, fmt.Sprintf("/api/v1/repositories?sort=%s&order=%s&page_size=1&page=%d", field, order, i+1))
					var out RepositoryList
					if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Total != len(names) || len(out.Items) != 1 || out.Items[0].Name != n {
						t.Fatalf("%s %s page %d want %s, got %s", field, order, i+1, n, rec.Body.String())
					}
				}
			}
		}
	}
}

func TestUsagePublishBySessionAndRepo(t *testing.T) {
	e := newRepoListTestEnv(t)
	e.seed(t, "space repo", "public")
	admin := &auth.Principal{UserID: 1, Kind: auth.KindSession, Role: "admin"}
	test := func(who *auth.Principal, publish bool) {
		t.Helper()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		if who != nil {
			c.Set("auth.principal", who)
		}
		c.Request = httptest.NewRequest("GET", "https://example.test/api/v1/repositories/space%20repo/usage", nil)
		e.handlers.GetRepositoryUsage(c, "space repo")
		var out struct {
			CanPublish    bool
			RepositoryURL string
			Snippets      []UsageSnippet
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("usage: %s", rec.Body.String())
		}
		writes := strings.Contains(rec.Body.String(), "\"group\":\"publish\"")
		if out.CanPublish != publish || writes != publish || !strings.HasSuffix(out.RepositoryURL, "/repository/space%20repo/") {
			t.Fatalf("publish=%v, got %s", publish, rec.Body.String())
		}
	}
	test(nil, false)
	test(repoListMember(), false)
	test(admin, true)
	if _, err := e.handlers.repos.SetAcl("space repo", []repository.Acl{{SubjectType: repository.SubjectTypeUser, SubjectID: 2, Action: repository.ActionPublish}}); err != nil {
		t.Fatal(err)
	}
	test(repoListMember(), true)
	if err := e.repos.SetOnline("space repo", false); err != nil {
		t.Fatal(err)
	}
	test(admin, false)
}

type usageFrozenGate struct{}

func (usageFrozenGate) RequireBusinessWrite() error { return fmt.Errorf("test freeze") }

func TestUsageGroupPublishingAndFreeze(t *testing.T) {
	e := newRepoListBatchEnv(t)
	id := e.seedUser(t, "publish-member", "user")
	group, err := e.groups.Create("publish-team", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.groups.AddMember(group, id); err != nil {
		t.Fatal(err)
	}
	r := e.seedRepo(t, "shared", "private")
	check := func(grant string, expected bool) {
		t.Helper()
		if err := e.acls.Replace(r.ID, []repository.Acl{{SubjectType: repository.SubjectTypeGroup, SubjectGroupID: group, Action: grant}}); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Set("auth.principal", sessionPrincipal(id, "user"))
		c.Request = httptest.NewRequest("GET", "https://example.test/api/v1/repositories/shared/usage", nil)
		e.handlers.GetRepositoryUsage(c, r.Name)
		var result UsageInfo
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.CanPublish == nil || *result.CanPublish != expected {
			t.Fatalf("grant=%s expected publication %v, status %d", grant, expected, w.Code)
		}
		for _, s := range result.Snippets {
			if !expected && s.Group == domain.UsageGroupPublish {
				t.Fatal("read-only principal received publishing example")
			}
		}
	}
	check(repository.ActionRead, false)
	check(repository.ActionWrite, true)
	check(repository.ActionAdmin, true)
	e.repoSvc.SetBusinessWriteGate(usageFrozenGate{})
	check(repository.ActionWrite, false)
}
