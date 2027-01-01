package repository

import (
	"context"
	"testing"
)

// 覆盖空表升级、旧行回退、回填期间删除、完成标记、回滚与重建。
func TestCatalogLifecycleAndFallback(t *testing.T) {
	assets, _, repoID := searchIndexFixture(t)
	db := assets.DB()
	if _, err := db.Exec("UPDATE repository SET format='maven' WHERE id=?", repoID); err != nil {
		t.Fatal(err)
	}
	idx := NewSearchIndexStateRepo(db)
	first := "org/demo/beta/2.0/beta-2.0.jar"
	gone := "org/demo/alpha/1.0/alpha-1.0.jar"
	seedLegacyAssets(t, assets, repoID, []string{first, gone})
	check := func(want int) {
		t.Helper()
		r, err := assets.SearchCatalog(context.Background(), SearchAggregateQuery{Filter: SearchFilter{UseFullTextIndex: true}, Limit: 2, RepoIDs: []int64{repoID}, FacetIDs: []int64{repoID}}, CatalogOptions{BySource: true, Coordinate: "org.demo:beta", Kind: "maven"})
		if err != nil || r.Total != want || r.PackageTotal != want || len(r.Heads) != want {
			t.Fatalf("want %d，实际 %+v，%v", want, r, err)
		}
	}
	check(1)
	rows, err := idx.FetchBatch(0, 100000, 5)
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	if err := assets.DeleteByPath(repoID, gone); err != nil {
		t.Fatal(err)
	}
	if err := idx.WriteBatch(rows, rows[1].ID); err != nil {
		t.Fatal(err)
	}
	if err := idx.MarkCompleted(); err != nil {
		t.Fatal(err)
	}
	check(1)
	var count int
	if err := db.Get(&count, "SELECT count(*) FROM asset_package"); err != nil || count != 1 {
		t.Fatalf("旧行被复活：%d %v", count, err)
	}
	if _, err := db.Exec("CREATE TRIGGER fail_catalog BEFORE INSERT ON asset_package BEGIN SELECT RAISE(ABORT,'rollback'); END"); err != nil {
		t.Fatal(err)
	}
	if err := assets.Upsert(repoID, gone, "f", 1, "text/plain", "", ""); err == nil {
		t.Fatal("索引未写入时不应提交")
	}
	if _, err := assets.GetByPath(repoID, gone); err == nil {
		t.Fatal("索引异常后留下了文件")
	}
	if _, err := db.Exec("DROP TRIGGER fail_catalog"); err != nil {
		t.Fatal(err)
	}
	if err := idx.Reset(); err != nil {
		t.Fatal(err)
	}
	check(1)
	if err := idx.WriteBatch(rows, rows[1].ID); err != nil {
		t.Fatal(err)
	}
	if err := idx.MarkCompleted(); err != nil {
		t.Fatal(err)
	}
	check(1)
	if err := assets.DeleteByPath(repoID, first); err != nil {
		t.Fatal(err)
	}
	check(0)
	if err := db.Get(&count, "SELECT count(*) FROM asset_package"); err != nil || count != 0 {
		t.Fatalf("删除后残留结构化索引：%d %v", count, err)
	}
}

func TestCatalogHeadsFollowOverwriteTimestampsDeletionAndRebuild(t *testing.T) {
	assets, _, id := searchIndexFixture(t)
	idx := NewSearchIndexStateRepo(assets.DB())
	if err := idx.MarkCompleted(); err != nil {
		t.Fatal(err)
	}
	write := func(path, ts string) {
		t.Helper()
		if err := assets.UpsertWithTime(id, path, "h", 100, "text/plain", "s", "m", ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	check := func(total int, first string) {
		t.Helper()
		page, err := assets.SearchCatalog(context.Background(), SearchAggregateQuery{Limit: 1, RepoIDs: []int64{id}, FacetIDs: []int64{id}, Sort: "updated", Order: "desc"}, CatalogOptions{BySource: true})
		if err != nil || page.PackageTotal != total || page.Total != total || len(page.Heads) != 1 || page.Heads[0].Coordinate != first || len(page.Heads[0].Members) != 1 {
			t.Fatalf("包头不符 %+v %v", page, err)
		}
	}
	write("aa.txt", "2026-01-01 01:02:03")
	write("bb.txt", "2026-01-02 01:02:03")
	check(2, "bb.txt")
	write("aa.txt", "2026-01-03 01:02:03")
	check(2, "aa.txt")
	if _, err := assets.UpdateTimes(id, "aa.txt", "2026-01-01 01:02:03", "2026-01-01 01:02:03"); err != nil {
		t.Fatal(err)
	}
	check(2, "bb.txt")
	if err := assets.DeleteByPath(id, "bb.txt"); err != nil {
		t.Fatal(err)
	}
	check(1, "aa.txt")
	if _, err := assets.DB().Exec(`DELETE FROM asset_package`); err != nil {
		t.Fatal(err)
	}
	d, err := idx.MeasureDrift()
	if err != nil || d.MissingRows != 1 {
		t.Fatalf("结构化投影缺失未能识别：%+v %v", d, err)
	}
	if err := idx.Reset(); err != nil {
		t.Fatal(err)
	}
	check(1, "aa.txt")
	rows, err := idx.FetchBatch(0, 100, 8)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := idx.WriteBatch(rows, rows[0].ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := idx.MarkCompleted(); err != nil {
		t.Fatal(err)
	}
	check(1, "aa.txt")
}

func TestPortalRelevanceBeforePagination(t *testing.T) {
	assets, _, id := searchIndexFixture(t)
	if _, err := assets.DB().Exec("UPDATE repository SET format='maven' WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	paths := []string{"com/example/tool/1.0/tool-1.0.jar", "com/example/docs/1.0/tool", "com/example/toolkit/1.0/toolkit-1.0.jar", "com/toolkit/other/1.0/other-1.0.jar"}
	for i, path := range paths {
		ts := []string{"2026-01-01", "2026-01-02", "2026-01-03", "2026-01-04"}[i]
		if err := assets.UpsertWithTime(id, path, "h", 1, "text/plain", "", "", ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	for _, ready := range []bool{false, true} {
		if ready {
			if err := NewSearchIndexStateRepo(assets.DB()).MarkCompleted(); err != nil {
				t.Fatal(err)
			}
		}
		for i, path := range paths {
			q := SearchAggregateQuery{Limit: 1, Offset: i, RepoIDs: []int64{id}, FacetIDs: []int64{id}, Filter: SearchFilter{IncludeTerms: []string{"tool"}, UseFullTextIndex: ready}}
			page, err := assets.SearchCatalog(context.Background(), q, CatalogOptions{BySource: true})
			if err != nil || page.PackageTotal != 4 || len(page.Heads) != 1 || len(page.Heads[0].Members) != 1 || page.Heads[0].Members[0].Path != path {
				t.Fatalf("ready=%v 第 %d 页应为 %s，实际 %+v %v", ready, i+1, path, page, err)
			}
		}
	}
}
