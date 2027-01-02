package runner

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/migration/discover"
	"github.com/wcpe/jianartifact/apps/server/internal/migration/offline"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

func TestOfflineIndexReadBoundToTask(t *testing.T) {
	root := t.TempDir()
	t.Setenv(offline.EnvRoot, root)
	src, err := offline.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	db, err := persistence.Open(filepath.Join(t.TempDir(), "task.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = db.Migrate(); err != nil {
		t.Fatal(err)
	}
	idx := repository.NewOfflineIndexRepo(db)
	if err = idx.UpsertMeta(repository.OfflineDirIndex{RootPath: src.Key, Status: repository.OfflineIndexReady, Mode: "full"}); err != nil {
		t.Fatal(err)
	}
	r := &Runner{offlineIndex: idx}
	plan := discover.Plan{Repositories: []discover.PlanRepository{{Name: "repo", Format: "raw"}}}
	prop := filepath.Join(root, "a.properties")
	content := filepath.Join(root, "a.bytes")
	if err = os.WriteFile(prop, []byte(`@Bucket.repo-name=repo
@BlobStore.blob-name=demo
`), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(content, []byte("verified"), 0600); err != nil {
		t.Fatal(err)
	}
	entry := repository.OfflineDirIndexEntry{RootPath: src.Key, Repo: "repo", AssetPath: "demo", PropPath: prop, BytesPath: content}
	put := func(e repository.OfflineDirIndexEntry) {
		t.Helper()
		if err := idx.InsertEntries([]repository.OfflineDirIndexEntry{e}); err != nil {
			t.Fatal(err)
		}
	}
	put(entry)
	items, err := r.enumerateOfflineDir(t.Context(), src, plan, nil)
	if err != nil || len(items) != 1 {
		t.Fatalf("合法索引未生效 %v", err)
	}
	file, err := items[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(file)
	_ = file.Close()
	if err != nil || string(got) != "verified" {
		t.Fatal("文件内容不一致")
	}
	for _, name := range []string{filepath.Join(root, "another.bytes"), filepath.Join(t.TempDir(), "other.bytes")} {
		entry.BytesPath = name
		put(entry)
		if _, err := r.enumerateOfflineDir(t.Context(), src, plan, nil); err == nil {
			t.Fatal("陈旧或越界的索引不能用于导入")
		}
	}
	t.Setenv(offline.EnvRoot, "")
	if s, e := openOfflineSource(&repository.MigrationTask{SourceType: repository.MigrationSourceOfflineDir, SourceConfig: "{\"path\":\".\"}"}); e == nil {
		s.Close()
		t.Fatal("恢复任务须重新核对部署授权")
	}
}
