package offindex

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/migration/offline"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

func TestOfflineIndexScopeAndUpdate(t *testing.T) {
	root := t.TempDir()
	t.Setenv(offline.EnvRoot, root)
	store := filepath.Join(root, "export")
	dir := filepath.Join(store, "content", "vol-01", "chap-01")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	db, err := persistence.Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err = db.Migrate(); err != nil {
		t.Fatal(err)
	}
	repo := repository.NewOfflineIndexRepo(db)
	scanner := New(repo)
	if err := scanner.StartScan(t.TempDir(), "full"); err == nil {
		t.Fatal("目录外的索引不应启动")
	}
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const props = `@Bucket.repo-name=sample
@BlobStore.blob-name=data.txt
`
	write("part.properties", props)
	write("part.bytes", "fixture")
	for _, mode := range []string{"full", "update", "rebuild"} {
		want := 1
		if mode == "update" {
			write("part.properties", props+"deleted=true\n")
			want = 0
		} else {
			write("part.properties", props)
		}
		if err := scanner.StartScan("export", mode); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			scanner.mu.Lock()
			_, busy := scanner.running[store]
			scanner.mu.Unlock()
			if !busy {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("等待索引超时")
			}
			time.Sleep(5 * time.Millisecond)
		}
		meta, err := scanner.Status(store)
		if err != nil || meta.Status != repository.OfflineIndexReady || meta.TotalEntries != int64(want) {
			t.Fatalf("索引 %s 未就绪或条目数错误 %v", mode, err)
		}
		plan, used, err := PlanFromIndex(repo, "export", []string{"sample"}, map[string]string{"sample": "raw"}, nil)
		if err != nil || !used || len(plan.Repositories) != want || plan.Stats["indexRoot"] != "export" {
			t.Fatalf("读取缓存计划 %s 失败 %v", mode, err)
		}
	}
	t.Setenv(offline.EnvRoot, t.TempDir())
	if _, used, err := PlanFromIndex(repo, store, nil, map[string]string{"sample": "raw"}, nil); err == nil || used {
		t.Fatal("更换部署授权后不能继续使用旧索引")
	}
}
