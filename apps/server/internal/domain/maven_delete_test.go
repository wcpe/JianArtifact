package domain_test

import (
	"crypto/sha512"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/domain"
)

const childIndex = `<metadata><groupId>org.example.lib</groupId><artifactId>child</artifactId><versioning><versions><version>1</version></versions></versioning></metadata>`

func assertMavenFilesUnchanged(t *testing.T, svc *domain.AssetService, repo, root string, files map[string]string) {
	t.Helper()
	for name, want := range files {
		_, rc, err := svc.Get(repo, root+"/"+name)
		if err != nil {
			t.Errorf("%s 意外缺失：%v", name, err)
			continue
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || string(data) != want {
			t.Errorf("%s 内容已变化：%v", name, err)
		}
	}
}

func TestMavenDeleteOwnsOnlyAnchoredVersions(t *testing.T) {
	t.Parallel()
	const root = "org/example/lib"
	for _, kind := range []domain.AssetOperationTargetType{domain.AssetTargetMavenArtifact, domain.AssetTargetMavenVersion} {
		t.Run(string(kind), func(t *testing.T) {
			svc, _, _ := newMavenTrashFixture(t, "snapshot")
			files := map[string]string{
				"2-SNAPSHOT/lib-2-20260317.215705-3-sources.jar": "sources",
				"2-SNAPSHOT/maven-metadata.xml":                  `<metadata><groupId>org.example</groupId><artifactId>lib</artifactId><version>2-SNAPSHOT</version></metadata>`,
				"2-SNAPSHOT/maven-metadata.xml.sha512":           "sha512",
				"2-SNAPSHOT/maven-metadata.xml.sha256":           "sha256",
				"2-SNAPSHOT/maven-metadata.xml.asc":              "signature",
			}
			keep := map[string]string{
				"child/maven-metadata.xml":        childIndex,
				"child/maven-metadata.xml.sha256": "nested",
				"child/1/child-1.jar":             "child",
				"other/maven-metadata.xml.sha1":   "orphan",
				"2-SNAPSHOT/other.txt":            "other",
			}
			publishMavenVersionFiles(t, svc, "snapshot", root, files)
			publishMavenVersionFiles(t, svc, "snapshot", root, keep)
			target := root
			if kind == domain.AssetTargetMavenVersion {
				target += "/2-SNAPSHOT"
			}
			result, err := svc.ApplyOperation("snapshot", domain.AssetOperation{Action: domain.AssetOperationDelete, Targets: []domain.AssetOperationTarget{{Type: kind, Path: target}}})
			if err != nil {
				t.Fatal(err)
			}
			if result.Affected != len(files) {
				t.Errorf("实际影响 %v", result.Paths)
			}
			for p := range files {
				if !slices.Contains(result.Paths, root+"/"+p) {
					t.Errorf("本坐标文件遗漏：%s", p)
				}
			}
			assertMavenFilesUnchanged(t, svc, "snapshot", root, keep)
		})
	}
}

func TestMavenDeleteAmbiguousMetadataRollsBackWholeBatch(t *testing.T) {
	t.Parallel()
	const root = "org/example/lib"
	files := map[string]string{
		"1/lib-1.jar":                  "first",
		"child/lib-child-sources.jar":  "classifier",
		"child/1/child-1.jar":          "child",
		"child/maven-metadata.xml":     childIndex,
		"child/maven-metadata.xml.md5": "md5",
	}
	for _, target := range []domain.AssetOperationTarget{
		{Type: domain.AssetTargetMavenArtifact, Path: root},
		{Type: domain.AssetTargetMavenVersion, Path: root + "/child"},
		{Type: domain.AssetTargetAssetPath, Path: root + "/child/lib-child-sources.jar"},
		{Type: domain.AssetTargetAssetPath, Path: root + "/child/maven-metadata.xml.md5"},
	} {
		t.Run(string(target.Type)+"/"+target.Path, func(t *testing.T) {
			svc, _, _ := newMavenTrashFixture(t, "collision")
			publishMavenVersionFiles(t, svc, "collision", root, files)
			result, err := svc.ApplyOperation("collision", domain.AssetOperation{Action: domain.AssetOperationDelete, Targets: []domain.AssetOperationTarget{
				{Type: domain.AssetTargetMavenVersion, Path: root + "/1"}, target,
			}})
			if !errors.Is(err, domain.ErrLogicalDeleteRequired) || result.Affected != 0 || len(result.Paths) != 0 {
				t.Errorf("歧义请求应整体拒绝，实际 %+v，%v", result, err)
			}
			assertMavenFilesUnchanged(t, svc, "collision", root, files)
		})
	}
}

func TestMavenVersionTrashRejectsForeignMetadata(t *testing.T) {
	t.Parallel()
	svc, _, _ := newMavenTrashFixture(t, "trash")
	const dir = "org/example/lib/child"
	files := map[string]string{"maven-metadata.xml": childIndex, "maven-metadata.xml.sha1": "sha1", "1/child-1.jar": "jar"}
	publishMavenVersionFiles(t, svc, "trash", dir, files)
	coord := domain.MavenVersionCoordinate{GroupID: "org.example", ArtifactID: "lib", Version: "child"}
	if _, err := svc.DeleteMavenVersion("trash", coord, nil, "admin"); !errors.Is(err, domain.ErrLogicalDeleteRequired) && !errors.Is(err, domain.ErrMavenVersionEmpty) {
		t.Errorf("不应将嵌套制品的索引移入回收站：%v", err)
	}
	assertMavenFilesUnchanged(t, svc, "trash", dir, files)
}

// 删除子制品的某一版本会改写上一级 XML，也必须确认它不是父坐标的快照。
func TestMavenDeleteRejectsForeignIndexRewrite(t *testing.T) {
	t.Parallel()
	const root = "org/example/lib/2-SNAPSHOT"
	files := map[string]string{
		"lib-2-20260317.215705-3.jar": "keep",
		"maven-metadata.xml":          `<metadata><groupId>org.example</groupId><artifactId>lib</artifactId><version>2-SNAPSHOT</version></metadata>`,
		"maven-metadata.xml.sha1":     "keep-sha1",
		"1/2-SNAPSHOT-1.jar":          "target",
	}
	svc, _, _ := newMavenTrashFixture(t, "reverse")
	publishMavenVersionFiles(t, svc, "reverse", root, files)
	for _, target := range []domain.AssetOperationTarget{
		{Type: domain.AssetTargetMavenVersion, Path: root + "/1"},
		{Type: domain.AssetTargetMavenArtifact, Path: root},
		{Type: domain.AssetTargetAssetPath, Path: root + "/maven-metadata.xml"},
	} {
		if _, err := svc.ApplyOperation("reverse", domain.AssetOperation{Action: domain.AssetOperationDelete, Targets: []domain.AssetOperationTarget{target}}); !errors.Is(err, domain.ErrLogicalDeleteRequired) {
			t.Errorf("%+v 应拒绝，实际 %v", target, err)
		}
		assertMavenFilesUnchanged(t, svc, "reverse", root, files)
	}
}

func TestMavenDeleteMultipleVersionsPlansOneIndex(t *testing.T) {
	t.Parallel()
	const root = "org/example/lib"
	svc, _, _ := newMavenTrashFixture(t, "multiple")
	files := map[string]string{
		"1/lib-1.jar": "one", "2/lib-2.jar": "two", "3/lib-3.jar": "three",
		"maven-metadata.xml":        `<metadata><versioning><versions><version>1</version><version>2</version><version>3</version></versions></versioning></metadata>`,
		"maven-metadata.xml.sha512": "old",
	}
	publishMavenVersionFiles(t, svc, "multiple", root, files)
	result, err := svc.ApplyOperation("multiple", domain.AssetOperation{Action: domain.AssetOperationDelete, Targets: []domain.AssetOperationTarget{
		{Type: domain.AssetTargetMavenVersion, Path: root + "/1"},
		{Type: domain.AssetTargetAssetPath, Path: root + "/2/lib-2.jar"},
		{Type: domain.AssetTargetMavenVersion, Path: root + "/1"},
	}})
	if err != nil || result.Affected != 4 {
		t.Fatalf("重复目标或索引未合并：%+v，%v", result, err)
	}
	_, rc, err := svc.Get("multiple", root+"/maven-metadata.xml")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || !strings.Contains(string(data), "<versions><version>3</version></versions>") {
		t.Fatalf("索引未按整批重建：%s，%v", data, err)
	}
	assertMavenFilesUnchanged(t, svc, "multiple", root, map[string]string{"3/lib-3.jar": "three", "maven-metadata.xml.sha512": fmt.Sprintf("%x", sha512.Sum512(data))})
}
