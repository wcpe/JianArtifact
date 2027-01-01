package domain

import (
	"encoding/xml"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

const mavenIndex = "maven-metadata.xml"

// Maven 的 group 段数不固定。a/b/c/maven-metadata.xml 可能是 a:b:c 的
// 快照描述，也可能是 a.b:c 的版本列表。先由实际制品确定版本目录，再核对 XML。
// 不在这些目录里的元数据和校验文件不参与本次操作，不能仅凭深度判定归属。
func (s *AssetService) selectMavenTargetAssets(root string, kind AssetOperationTargetType, assets []repository.Asset) ([]repository.Asset, error) {
	artifactRoot := root
	if kind == AssetTargetMavenVersion {
		artifactRoot = path.Dir(root)
	}
	versions := make(map[string]bool)
	selected := make([]repository.Asset, 0, len(assets))
	for _, a := range assets {
		dir, name := path.Dir(a.Path), path.Base(a.Path)
		if path.Dir(dir) != artifactRoot || (kind == AssetTargetMavenVersion && dir != root) {
			continue
		}
		if mavenFileBelongsToVersion(name, path.Base(artifactRoot), path.Base(dir)) {
			versions[dir] = true
			selected = append(selected, a)
		}
	}
	// 先对每组 XML 确认归属，再整组接纳校验文件，不能依赖数据库返回顺序。
	indexes := make(map[string]*repository.Asset)
	for i := range assets {
		a := &assets[i]
		if path.Base(a.Path) == mavenIndex {
			indexes[path.Dir(a.Path)] = a
		}
	}
	verified := make(map[string]bool)
	for _, a := range assets {
		dir := path.Dir(a.Path)
		if !isMavenMetadataFile(path.Base(a.Path)) || (!versions[dir] && !(kind == AssetTargetMavenArtifact && dir == root)) {
			continue
		}
		if !verified[dir] {
			if _, err := s.readOwnedMavenMetadata(indexes[dir], artifactRoot, dir); err != nil {
				return nil, err
			}
			verified[dir] = true
		}
		selected = append(selected, a)
	}
	return selected, nil
}

// readOwnedMavenMetadata 同时保护直接删除与删除版本时对上级索引的重写。
// 兼容省略 G/A 的旧版本列表。版本目录里的元数据不得是另一制品的版本列表。
func (s *AssetService) readOwnedMavenMetadata(asset *repository.Asset, artifactRoot, dir string) (*mavenOperationMetadata, error) {
	invalid := fmt.Errorf("%w: Maven 元数据归属不明确", ErrLogicalDeleteRequired)
	if asset == nil {
		return nil, invalid
	}
	rc, size, err := s.blobs.Open(asset.BlobHash)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	// 与 Maven 协议读取元数据的上限一致，不把任意大小的二进制文件读入内存。
	const limit = 8 << 20
	if size > limit {
		return nil, invalid
	}
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	var doc mavenOperationMetadata
	if len(data) > limit || xml.Unmarshal(data, &doc) != nil {
		return nil, invalid
	}
	group := strings.ReplaceAll(path.Dir(artifactRoot), "/", ".")
	if (doc.GroupID != "" && doc.GroupID != group) || (doc.ArtifactID != "" && doc.ArtifactID != path.Base(artifactRoot)) || doc.Plugins != nil {
		return nil, invalid
	}
	v := doc.Versioning
	if dir == artifactRoot {
		if doc.Version != "" || v.Snapshot != nil || v.SnapshotVersions != nil || len(v.Versions.Version) == 0 {
			return nil, invalid
		}
	} else {
		if len(v.Versions.Version) != 0 || v.Latest != "" || v.Release != "" || (doc.Version != "" && doc.Version != path.Base(dir)) {
			return nil, invalid
		}
		if doc.Version == "" && !strings.HasSuffix(dir, "-SNAPSHOT") {
			return nil, invalid
		}
	}
	return &doc, nil
}
