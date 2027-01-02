package domain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/guard"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

func (g *supply) signature(repo *repository.Repository) *guard.Signature {
	if repo.Type != "proxy" {
		return nil
	}
	for i := range g.policy.Signatures {
		if g.matches(repo, g.policy.Signatures[i].Repository) {
			return &g.policy.Signatures[i]
		}
	}
	return nil
}

// verifyIncoming 在取得写锁前核验实际存储的内容，覆盖同摘要复用已有对象的路径。
func (g *supply) verifyIncoming(items []repository.AssetMutationItem) error {
	if g == nil || len(g.policy.Signatures) == 0 && len(g.policy.Pins) == 0 {
		return nil
	}
	for _, item := range items {
		a := item.After
		if a == nil {
			continue
		}
		repo, err := g.repos.GetByID(a.RepositoryID)
		if err != nil {
			return err
		}
		rule := g.signature(repo)
		if rule == nil {
			if g.pinned(repo) {
				size, e := g.store.Size(a.BlobHash)
				if e != nil || size != a.Size {
					return ErrSupplyDenied
				}
				if _, _, e = g.store.Checksums(a.BlobHash); e != nil {
					return ErrSupplyDenied
				}
			}
			continue
		}
		rc, _, err := g.store.Open(a.BlobHash)
		if err != nil {
			return err
		}
		verified, e := verifiedCopy(a, rc)
		_ = rc.Close()
		if e != nil {
			return e
		}
		e = g.verify(rule, repo, a, verified.Name())
		_ = verified.Close()
		if e != nil {
			return fmt.Errorf("%w: %w", ErrSupplyDenied, e)
		}
	}
	return nil
}

func (g *supply) verify(rule *guard.Signature, repo *repository.Repository, a *repository.Asset, file string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	case <-ctx.Done():
		return guard.ErrSignature
	}
	if repo.Format != "docker" {
		return rule.Verify(ctx, g.policy.Cosign, a.Path, a.BlobHash, file, "")
	}
	name := strings.TrimPrefix(a.Path, "v2/")
	if name == a.Path {
		return guard.ErrSignature
	}
	if i := strings.LastIndex(name, "/manifests/"); i > 0 {
		return rule.Verify(ctx, g.policy.Cosign, a.Path, a.BlobHash, file, name[:i])
	}
	i := strings.LastIndex(name, "/blobs/sha256:")
	if i <= 0 || name[i+len("/blobs/sha256:"):] != a.BlobHash {
		return guard.ErrSignature
	}
	// 层或配置须由同一镜像下的受信任清单引用，不能仅因内容摘要已存在就放行。
	image := name[:i]
	prefix := "v2/" + image + "/manifests/"
	for off := 0; ; off += 32 {
		records, e := g.assets.ListByRepo(repo.ID, prefix, 32, off)
		if e != nil || len(records) == 0 {
			return guard.ErrSignature
		}
		for _, m := range records {
			if ctx.Err() != nil {
				return guard.ErrSignature
			}
			if !strings.HasPrefix(m.Path, prefix) || m.Size > maxOCIManifestBytes {
				continue
			}
			body, _, e := g.store.Open(m.BlobHash)
			if e != nil {
				continue
			}
			b, e := io.ReadAll(io.LimitReader(body, maxOCIManifestBytes+1))
			_ = body.Close()
			sum := sha256.Sum256(b)
			if e != nil || int64(len(b)) != m.Size || hex.EncodeToString(sum[:]) != m.BlobHash {
				continue
			}
			refs, e := manifestReferences(b)
			if e != nil || !slices.Contains(refs, "sha256:"+a.BlobHash) {
				continue
			}
			if rule.Verify(ctx, g.policy.Cosign, m.Path, m.BlobHash, "", image) == nil {
				return nil
			}
		}
	}
}
