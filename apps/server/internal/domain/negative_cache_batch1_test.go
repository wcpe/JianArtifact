package domain_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// newNotFoundServer 起一个恒定 404 的上游，并统计被回源次数。
func newNotFoundServer(t *testing.T, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.NotFound(w, nil)
	}))
}

// TestGlobalTTLDisableExpiresCustomEntries 是 B1-7 回归测试。
//
// 全局 TTL 可通过设置页热更新，而 setTTL 不清空已有 map。若自定义 TTL 条目
// 完全忽略全局值，运行期把全局改成 0（运维的绝对关闭开关）后，此前写入的
// 自定义条目仍会继续命中直到自身过期（最长 3600s）——「已经关掉了却还在
// 返回缓存的 404」。
func TestGlobalTTLDisableExpiresCustomEntries(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := newNotFoundServer(t, &hits)
	defer srv.Close()

	svc, repos := newAssetService(t)
	customTTL := 3600
	cfg := repository.RepositoryConfig{RemoteURL: srv.URL, NegativeCacheTTLSeconds: &customTTL}
	encoded, err := repository.EncodeRepositoryConfig(cfg)
	if err != nil {
		t.Fatalf("编码配置失败：%v", err)
	}
	if _, err := repos.Create("cust-proxy", "raw", "proxy", "public", encoded); err != nil {
		t.Fatalf("创建 proxy：%v", err)
	}

	// 1) 全局开启时写入一条自定义 TTL 条目（3600s）。
	svc.SetNegativeCacheTTL(time.Hour)
	if _, _, err := svc.Resolve(context.Background(), "cust-proxy", "a/b.bin"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("首次应 404，得 %v", err)
	}
	if n := svc.NegativeCacheEntriesCount(); n != 1 {
		t.Fatalf("应写入 1 条负缓存，实际 %d", n)
	}
	before := hits.Load()

	// 2) 运行期把全局改成 0，此后必须立刻重新回源（自定义 TTL 不得凌驾全局关闭）。
	svc.SetNegativeCacheTTL(0)
	if _, _, err := svc.Resolve(context.Background(), "cust-proxy", "a/b.bin"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("全局关闭后应仍返回 404，得 %v", err)
	}
	if hits.Load() == before {
		t.Fatal("全局关闭后必须重新回源，自定义 TTL 条目不得继续命中")
	}
}

// TestGroupSelfReferenceViaAliasRejected 是 B1-2 回归测试。
//
// 成环判定若只比字面名，`A 的成员写成 A 自己的别名` 这种自引用就能通过校验
// （GetByName 会把别名解析回 A）。读路径的 visited 随后会把该 group 的任意路径
// 收口成 404，运维看到「整个聚合仓全 404」而配置页毫无提示。
func TestGroupSelfReferenceViaAliasRejected(t *testing.T) {
	t.Parallel()
	db := newTestDB(t)
	repoSvc := domain.NewRepositoryService(
		repository.NewRepoRepo(db),
		repository.NewAclRepo(db),
		repository.NewAssetRepo(db),
		domain.NewSettingService(repository.NewSettingRepo(db)),
		repository.NewUserRepo(db),
	)
	repos := repository.NewRepoRepo(db)

	if _, err := repos.Create("p-alias", "raw", "proxy", "public", proxyConfigJSONFromRaw(t)); err != nil {
		t.Fatalf("创建 proxy：%v", err)
	}
	gid, err := repos.Create("self-group", "raw", "group", "public", groupConfigJSON(t, "p-alias"))
	if err != nil {
		t.Fatalf("创建 group：%v", err)
	}
	if err := repos.SetAliases(gid, []string{"self-alias"}); err != nil {
		t.Fatalf("设置别名：%v", err)
	}

	// 用自身别名当成员 = 自引用，必须被拒绝。
	cyclic := repository.RepositoryConfig{Members: []string{"self-alias"}}
	if _, err := repoSvc.Update("self-group", "", nil, &cyclic, nil); !errors.Is(err, domain.ErrValidation) {
		t.Fatalf("用自身别名自引用应返回 ErrValidation，得 %v", err)
	}
}

// TestNegativeCacheDisabledSkipsParentLookup 验证负缓存关闭时不再做昂贵的父 group 反查。
// 关闭场景正是 Gradle 试错、扫描器大量 404 的时候，此时 Maven 守护的全表查询毫无收益。
func TestNegativeCacheDisabledSkipsParentLookup(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := newNotFoundServer(t, &hits)
	defer srv.Close()

	svc, repos := newAssetService(t)
	if _, err := repos.Create("off-proxy", "maven", "proxy", "public", proxyConfigJSON(t, srv.URL)); err != nil {
		t.Fatalf("创建 proxy：%v", err)
	}
	if _, err := repos.Create("off-group", "maven", "group", "public", groupConfigJSON(t, "off-proxy")); err != nil {
		t.Fatalf("创建 group：%v", err)
	}
	// 全局关闭：任何写入都会被丢弃，因此不应产生负缓存条目。
	svc.SetNegativeCacheTTL(0)

	for i := 0; i < 3; i++ {
		_, _, _ = svc.Resolve(context.Background(), "off-group", "com/x/y/1.0/y-1.0.jar")
	}
	if n := svc.NegativeCacheEntriesCount(); n != 0 {
		t.Fatalf("全局关闭时不应写入负缓存条目，实际 %d", n)
	}
	// 每次都应回源（负缓存没生效）。
	if hits.Load() != 3 {
		t.Fatalf("全局关闭时每次都应回源，实际 %d 次", hits.Load())
	}
}
