package discover

import (
	"context"
	"path/filepath"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/migration/offline"
)

// BlobAsset 表示 Nexus blob store 中一项可迁移资产。
type BlobAsset struct {
	Repo      string
	Path      string // @BlobStore.blob-name（去前导 /）
	BytesPath string
}

// EnumProgress 枚举过程回调：found 为已解析的有效资产数，repo 为当前仓。
type EnumProgress func(found int64, repo string)

// EnumerateNexusBlobAssets 按仓库精确枚举 blob 资产（无进度回调）。
func EnumerateNexusBlobAssets(contentRoot string, repos []string) ([]BlobAsset, error) {
	return EnumerateNexusBlobAssetsWithProgress(context.Background(), contentRoot, repos, nil)
}

// EnumerateNexusBlobAssetsWithProgress 在限定的内容目录中按仓库精确筛选。
func EnumerateNexusBlobAssetsWithProgress(ctx context.Context, contentRoot string, repos []string, onProg EnumProgress) ([]BlobAsset, error) {
	if len(repos) == 0 {
		return nil, nil
	}
	src, err := offline.Open(contentRoot)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	allow := includeSet(repos)
	var out []BlobAsset
	var last time.Time
	err = src.WalkBlobs(ctx, ".", func(b offline.Blob, ok bool) error {
		if !ok || !allow[b.Repo] {
			return nil
		}
		out = append(out, BlobAsset{Repo: b.Repo, Path: b.Asset, BytesPath: filepath.Join(src.Key, filepath.FromSlash(b.Bytes))})
		if onProg != nil && time.Since(last) >= 400*time.Millisecond {
			onProg(int64(len(out)), b.Repo)
			last = time.Now()
		}
		return nil
	})
	return out, err
}

// CountNexusBlobAssets 按仓统计可迁移资产数。
func CountNexusBlobAssets(contentRoot string, repo string) (int64, error) {
	items, err := EnumerateNexusBlobAssets(contentRoot, []string{repo})
	if err != nil {
		return 0, err
	}
	return int64(len(items)), nil
}
