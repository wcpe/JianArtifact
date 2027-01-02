package domain

import (
	"context"
	"io"
	"strings"

	"github.com/wcpe/jianartifact/apps/server/internal/contentscan"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
	"github.com/wcpe/jianartifact/apps/server/internal/upstream"
)

func (s *AssetService) needsScan(repo *repository.Repository) bool {
	return s.supply != nil && s.supply.matchesAny(repo, s.supply.policy.ImageRepositories)
}

func (s *AssetService) checkProxyImage(ctx context.Context, session *upstream.Session, path, scope, hash string) error {
	image, _, manifest := strings.Cut(path, "/manifests/")
	if !manifest {
		return nil
	}
	f, size, err := s.blobs.Open(hash)
	if err != nil {
		return err
	}
	defer f.Close()
	if size > maxOCIManifestBytes {
		return ErrValidation
	}
	data, err := io.ReadAll(io.LimitReader(f, maxOCIManifestBytes+1))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err = contentscan.ScanImage(ctx, data, func(layer string) (io.ReadCloser, int64, error) {
		rc, h, e := session.ReadOCIPath(ctx, image+"/blobs/sha256:"+layer, scope)
		if e != nil {
			return nil, 0, e
		}
		return rc, declaredContentLength(h), nil
	}, contentscan.RunLayerIsolated)
	return err
}
