package offline

import (
	"bufio"
	"context"
	"errors"
	"io/fs"
	"strings"
)

// Blob 的磁盘名称均相对于本次任务持有的根目录。
type Blob struct {
	Repo, Asset, Bytes, Property string
	Modified                     int64
}

// BlobAt 复核属性和内容配对，缺少内容的条目和已删除条目不参加迁移。
func (s *Source) BlobAt(name string) (Blob, bool, error) {
	if !strings.HasSuffix(name, ".properties") {
		return Blob{}, false, ErrFile
	}
	f, err := s.File(name)
	if err != nil {
		return Blob{}, false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Blob{}, false, ErrFile
	}
	b := Blob{Property: name, Modified: st.ModTime().Unix(), Bytes: strings.TrimSuffix(name, ".properties") + ".bytes"}
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 4096), 1<<20)
	deleted := false
	for scan.Scan() {
		key, value, ok := strings.Cut(scan.Text(), "=")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(key) {
		case "@Bucket.repo-name":
			b.Repo = value
		case "@BlobStore.blob-name":
			b.Asset = strings.TrimPrefix(value, "/")
		case "deleted":
			deleted = value == "true"
		}
	}
	if scan.Err() != nil {
		return Blob{}, false, ErrFile
	}
	if deleted || b.Repo == "" || b.Asset == "" {
		return Blob{}, false, nil
	}
	if !Segment(b.Repo) || !fs.ValidPath(b.Asset) || b.Asset == "." || strings.ContainsAny(b.Asset, "\\\x00") {
		return Blob{}, false, ErrFile
	}
	info, err := s.stat(b.Bytes)
	if errors.Is(err, fs.ErrNotExist) {
		return Blob{}, false, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return Blob{}, false, ErrFile
	}
	return b, true, nil
}

// WalkBlobs 一次遍历完成所有仓库筛选，避免外部命令重新解释磁盘名称。
func (s *Source) WalkBlobs(ctx context.Context, dir string, visit func(Blob, bool) error) error {
	return s.Walk(ctx, dir, func(name string) error {
		if !strings.HasSuffix(name, ".properties") {
			return nil
		}
		asset, ok, err := s.BlobAt(name)
		if err != nil {
			return err
		}
		return visit(asset, ok)
	})
}
