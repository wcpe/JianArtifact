package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"

	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

func (g *supply) pinned(repo *repository.Repository) bool {
	return g.matchesAny(repo, g.policy.Pins)
}

type checkedReader struct{ *os.File }

func (b *checkedReader) Close() error {
	err := b.File.Close()
	return errors.Join(err, os.Remove(b.Name()))
}

// 内容在校验期间只写入私有临时文件。后续 Range 与随机读取始终使用同一已验证句柄。
func verifiedCopy(a *repository.Asset, src io.Reader) (*checkedReader, error) {
	f, err := os.CreateTemp("", "checked-*")
	if err != nil {
		return nil, err
	}
	out := &checkedReader{f}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(src, a.Size+1))
	if err != nil || n != a.Size || hex.EncodeToString(h.Sum(nil)) != a.BlobHash {
		_ = out.Close()
		return nil, ErrSupplyDenied
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		_ = out.Close()
		return nil, err
	}
	return out, nil
}
