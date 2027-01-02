package domain_test

import (
	"bytes"
	"errors"
	"github.com/wcpe/jianartifact/apps/server/internal/blobstore"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
	"io"
	"testing"
)

func TestDeletePreviewRawScope(t *testing.T) {
	t.Parallel()
	svc, repos := newAssetService(t)
	if _, err := repos.Create("files", "raw", "hosted", "private", ""); err != nil {
		t.Fatal(err)
	}
	put := func(name, data string) {
		t.Helper()
		if _, err := svc.Put("files", name, bytes.NewBufferString(data), "text/plain"); err != nil {
			t.Fatal(err)
		}
	}
	put("dir/a", "aa")
	put("dir/b", "bbb")
	put("other/x", "not included")
	op := domain.AssetOperation{Action: domain.AssetOperationDelete, Targets: []domain.AssetOperationTarget{{Type: domain.AssetTargetRawPath, Path: "dir"}, {Type: domain.AssetTargetRawPath, Path: "dir/b"}}}
	plan, err := svc.PreviewDelete("files", op.Targets)
	if err != nil || plan.Deleted != 2 || plan.Bytes != 5 || len(plan.Paths) != 2 || plan.Paths[0] != "dir/a" || len(plan.Revision) != 64 {
		t.Fatal(plan, err)
	}
	op.Revision = plan.Revision
	put("dir/c", "c")
	if _, err = svc.ApplyOperation("files", op); !errors.Is(err, domain.ErrDeleteChanged) {
		t.Fatalf("目录新增后未阻止旧计划 %v", err)
	}
	plan, err = svc.PreviewDelete("files", op.Targets)
	if err != nil {
		t.Fatal(err)
	}
	op.Revision = plan.Revision
	put("dir/c", "z")
	if _, err = svc.ApplyOperation("files", op); !errors.Is(err, domain.ErrDeleteChanged) {
		t.Fatalf("相同大小内容变化后未阻止旧计划 %v", err)
	}
	plan, err = svc.PreviewDelete("files", op.Targets)
	if err != nil || plan.Deleted != 3 {
		t.Fatal(plan, err)
	}
	op.Revision = plan.Revision
	if out, err := svc.ApplyOperation("files", op); err != nil || out.Affected != 3 {
		t.Fatal(out, err)
	}
	if _, err = svc.ApplyOperation("files", op); !errors.Is(err, domain.ErrDeleteChanged) {
		t.Fatalf("重放旧计划 %v", err)
	}
}

func TestDeletePreviewMavenRewrite(t *testing.T) {
	t.Parallel()
	svc, repos := newAssetService(t)
	if _, err := repos.Create("libs", "maven", "hosted", "private", ""); err != nil {
		t.Fatal(err)
	}
	xml := "<metadata><groupId>org</groupId><artifactId>app</artifactId><versioning><versions><version>1</version><version>2</version></versions></versioning></metadata>"
	const index = "org/app/maven-metadata.xml"
	for p, body := range map[string]string{"org/app/1/app-1.jar": "1", "org/app/2/app-2.jar": "2", index: xml, index + ".sha1": "checksum", "org/app/lib/maven-metadata.xml": "nested"} {
		if _, err := svc.Put("libs", p, bytes.NewBufferString(body), "application/octet-stream"); err != nil {
			t.Fatal(err)
		}
	}
	targets := []domain.AssetOperationTarget{{Type: domain.AssetTargetAssetPath, Path: "org/app/1/app-1.jar"}}
	plan, err := svc.PreviewDelete("libs", targets)
	if err != nil || plan.Deleted != 1 || plan.Bytes != 1 || len(plan.Rewrites) != 2 || len(plan.Paths) != 1 {
		t.Fatal(plan, err)
	}
	_, rc, err := svc.Get("libs", index)
	if err != nil {
		t.Fatal(err)
	}
	before, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || string(before) != xml {
		t.Fatal("预览改写了元数据")
	}
	out, err := svc.ApplyOperation("libs", domain.AssetOperation{Action: domain.AssetOperationDelete, Targets: targets, Revision: plan.Revision})
	if err != nil || out.Affected != 3 {
		t.Fatal(out, err)
	}
}

func TestDeletePreviewRepository(t *testing.T) {
	t.Parallel()
	db := newTestDB(t)
	repos := repository.NewRepoRepo(db)
	assets := repository.NewAssetRepo(db)
	blobs := blobstore.NewStore(t.TempDir())
	svc := domain.NewAssetService(repos, assets, blobs, nil)
	rs := domain.NewRepositoryService(repos, repository.NewAclRepo(db), assets, domain.NewSettingService(repository.NewSettingRepo(db)), repository.NewUserRepo(db))
	rs.SetMutationCoordinator(domain.NewAssetMutationCoordinatorDeferred(db, blobs))
	id, err := repos.Create("all", "raw", "hosted", "private", "")
	if err != nil {
		t.Fatal(err)
	}
	empty, err := rs.PreviewDelete("all")
	if err != nil || empty.Deleted != 0 {
		t.Fatal(empty, err)
	}
	if _, err := svc.Put("all", "p", bytes.NewBufferString("123"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if err := rs.DeleteWithRevision("all", empty.Revision); !errors.Is(err, domain.ErrDeleteChanged) {
		t.Fatal(err)
	}
	plan, err := rs.PreviewDelete("all")
	if err != nil || plan.Deleted != 1 || plan.Bytes != 3 {
		t.Fatal(plan, err)
	}
	if err := repos.SetAliases(id, []string{"previous"}); err != nil {
		t.Fatal(err)
	}
	if err := rs.DeleteWithRevision("all", plan.Revision); !errors.Is(err, domain.ErrDeleteChanged) {
		t.Fatal(err)
	}
	fresh, err := rs.PreviewDelete("all")
	if err != nil || len(fresh.Aliases) != 1 {
		t.Fatal(fresh, err)
	}
	if err := rs.DeleteWithRevision("all", fresh.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := repos.GetByName("all"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatal(err)
	}
}

func TestDeletePreviewNpmVersionsTogether(t *testing.T) {
	t.Parallel()
	svc, repos := newAssetService(t)
	if _, err := repos.Create("npm-preview", "npm", "hosted", "private", ""); err != nil {
		t.Fatal(err)
	}
	doc := `{"name":"demo","versions":{"1":{"dist":{"tarball":"demo/-/demo-1.tgz"}},"2":{"dist":{"tarball":"demo/-/demo-2.tgz"}},"3":{"dist":{"tarball":"demo/-/demo-3.tgz"}}},"dist-tags":{"latest":"3"}}`
	for p, b := range map[string]string{"demo": doc, "demo/-/demo-1.tgz": "a", "demo/-/demo-2.tgz": "bb", "demo/-/demo-3.tgz": "ccc"} {
		if _, err := svc.Put("npm-preview", p, bytes.NewBufferString(b), "text/plain"); err != nil {
			t.Fatal(err)
		}
	}
	targets := []domain.AssetOperationTarget{{Type: domain.AssetTargetNpmVersion, Path: "demo@1"}, {Type: domain.AssetTargetNpmVersion, Path: "demo@2"}}
	plan, err := svc.PreviewDelete("npm-preview", targets)
	if err != nil || plan.Deleted != 2 || len(plan.Rewrites) != 1 || plan.Bytes != 3 {
		t.Fatal(plan, err)
	}
	if _, err := svc.ApplyOperation("npm-preview", domain.AssetOperation{Action: domain.AssetOperationDelete, Targets: targets, Revision: plan.Revision}); err != nil {
		t.Fatal(err)
	}
	_, rc, err := svc.Get("npm-preview", "demo")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || bytes.Contains(b, []byte("demo-1.tgz")) || bytes.Contains(b, []byte("demo-2.tgz")) || !bytes.Contains(b, []byte("demo-3.tgz")) {
		t.Fatalf("多版本删除后的索引不一致 %s %v", b, err)
	}
}

func TestDeletePreviewDoesNotFoldDirectoryCase(t *testing.T) {
	t.Parallel()
	svc, repos := newAssetService(t)
	if _, err := repos.Create("case-sensitive", "raw", "hosted", "private", ""); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"Docs/a.txt", "docs/b.txt"} {
		if _, err := svc.Put("case-sensitive", key, bytes.NewBufferString("sample"), "text/plain"); err != nil {
			t.Fatal(err)
		}
	}
	targets := []domain.AssetOperationTarget{{Type: domain.AssetTargetRawPath, Path: "docs"}}
	plan, err := svc.PreviewDelete("case-sensitive", targets)
	if err != nil || len(plan.Paths) != 1 || plan.Paths[0] != "docs/b.txt" {
		t.Fatalf("预览混入相似路径 %#v %v", plan, err)
	}
	if _, err := svc.ApplyOperation("case-sensitive", domain.AssetOperation{Action: domain.AssetOperationDelete, Targets: targets, Revision: plan.Revision}); err != nil {
		t.Fatal(err)
	}
	_, r, err := svc.Get("case-sensitive", "Docs/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
}
