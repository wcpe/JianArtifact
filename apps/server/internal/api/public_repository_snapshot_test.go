package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// PublicRepositorySnapshot 供根路径着陆页复用，必须与 GET /api/v1/public/repositories
// 同口径：同形 items、同序 pinnedNames；匿名访问关闭时不返回任何仓库且不查询仓库。

// 快照与公开列表端点响应逐字段一致（公开仓库集合、置顶顺序、私有仓库不外泄）。
func TestPublicRepositorySnapshotMatchesPublicList(t *testing.T) {
	env := newPinnedTestEnv(t)
	pubA := env.seed(t, "snap-pub-a", "public")
	pubB := env.seed(t, "snap-pub-b", "public")
	priv := env.seed(t, "snap-priv", "private")
	if err := env.pinned.Set(nil, []int64{pubB, priv, pubA}); err != nil {
		t.Fatalf("写全局置顶：%v", err)
	}

	list, enabled, err := env.handlers.PublicRepositorySnapshot()
	if err != nil {
		t.Fatalf("公开仓库快照应成功：%v", err)
	}
	if !enabled {
		t.Fatal("匿名访问开关默认开启，快照应返回 true")
	}
	if len(list.PinnedNames) != 2 || list.PinnedNames[0] != "snap-pub-b" || list.PinnedNames[1] != "snap-pub-a" {
		t.Fatalf("置顶名应为 [snap-pub-b snap-pub-a]（私有置顶不外泄），得 %v", list.PinnedNames)
	}
	if list.Total != 2 || len(list.Items) != 2 {
		t.Fatalf("快照应只含 2 个公开仓库，得 total=%d items=%d", list.Total, len(list.Items))
	}
	for _, item := range list.Items {
		if item.Name == "snap-priv" {
			t.Fatalf("快照不得泄漏私有仓库：%+v", item)
		}
		if item.ArtifactCount == nil {
			t.Fatalf("快照 item 应带 artifactCount（与公开列表同形）：%+v", item)
		}
	}

	rec := servePinned(env, nil, http.MethodGet, "/api/v1/public/repositories", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("公开列表应 200，得 %d：%s", rec.Code, rec.Body.String())
	}
	var endpoint PublicRepositoryList
	if err := json.Unmarshal(rec.Body.Bytes(), &endpoint); err != nil {
		t.Fatalf("解析公开列表失败：%v", err)
	}
	if !reflect.DeepEqual(list, endpoint) {
		t.Fatalf("快照应与公开列表端点响应完全一致：\n快照 %+v\n端点 %+v", list, endpoint)
	}
}

// 匿名访问关闭：快照返回零值列表与 false；公开列表端点行为不变，仍是 401。
func TestPublicRepositorySnapshotAnonymousDisabled(t *testing.T) {
	env := newPinnedTestEnv(t)
	env.seed(t, "snap-hidden", "public")
	if err := env.handlers.settings.SetAnonymousAccessEnabled(false); err != nil {
		t.Fatalf("关闭匿名访问：%v", err)
	}

	list, enabled, err := env.handlers.PublicRepositorySnapshot()
	if err != nil {
		t.Fatalf("开关关闭不是错误：%v", err)
	}
	if enabled {
		t.Fatal("开关关闭时第二个返回值应为 false")
	}
	if list.Total != 0 || len(list.Items) != 0 || len(list.PinnedNames) != 0 {
		t.Fatalf("开关关闭时应返回零值列表，得 %+v", list)
	}

	rec := servePinned(env, nil, http.MethodGet, "/api/v1/public/repositories", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("匿名访问关闭时公开列表仍应 401，得 %d", rec.Code)
	}
}

// 开关关闭时不查仓库：故意不接线仓库服务，若仍去查仓库会直接 panic。
func TestPublicRepositorySnapshotDisabledSkipsRepositoryQuery(t *testing.T) {
	db := openAPITestDB(t)
	settings := domain.NewSettingService(repository.NewSettingRepo(db))
	if err := settings.SetAnonymousAccessEnabled(false); err != nil {
		t.Fatalf("关闭匿名访问：%v", err)
	}
	h := NewHandlers(Deps{Settings: settings})

	list, enabled, err := h.PublicRepositorySnapshot()
	if err != nil || enabled || list.Total != 0 || len(list.Items) != 0 || len(list.PinnedNames) != 0 {
		t.Fatalf("开关关闭应不查仓库直接返回零值列表与 false：list=%+v enabled=%v err=%v", list, enabled, err)
	}
}

// 两条失败路径都返回错误且列表为零值：开关读取失败、开关开启但仓库查询失败。
func TestPublicRepositorySnapshotReportsErrors(t *testing.T) {
	t.Run("开关读取失败", func(t *testing.T) {
		db := openAPITestDB(t)
		settings := domain.NewSettingService(repository.NewSettingRepo(db))
		if err := db.Close(); err != nil {
			t.Fatalf("关闭数据库：%v", err)
		}
		h := NewHandlers(Deps{Settings: settings})

		list, enabled, err := h.PublicRepositorySnapshot()
		if err == nil {
			t.Fatal("开关读取失败应返回错误")
		}
		if enabled || list.Total != 0 || len(list.Items) != 0 {
			t.Fatalf("失败时应返回零值列表与 false，得 list=%+v enabled=%v", list, enabled)
		}
	})

	t.Run("仓库查询失败", func(t *testing.T) {
		openDB := openAPITestDB(t)
		closedDB := openAPITestDB(t)
		settings := domain.NewSettingService(repository.NewSettingRepo(openDB))
		repoSvc := domain.NewRepositoryService(
			repository.NewRepoRepo(closedDB),
			repository.NewAclRepo(closedDB),
			repository.NewAssetRepo(closedDB),
			settings,
			repository.NewUserRepo(openDB),
		)
		if err := closedDB.Close(); err != nil {
			t.Fatalf("关闭数据库：%v", err)
		}
		h := NewHandlers(Deps{Repos: repoSvc, Settings: settings})

		list, enabled, err := h.PublicRepositorySnapshot()
		if err == nil {
			t.Fatal("仓库查询失败应返回错误")
		}
		if !enabled {
			t.Fatal("开关已开启但查询失败时应如实返回 true")
		}
		if list.Total != 0 || len(list.Items) != 0 {
			t.Fatalf("失败时应返回零值列表，得 %+v", list)
		}
	})
}
