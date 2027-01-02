package domain

import (
	"errors"
	"fmt"
	"github.com/jmoiron/sqlx"
	"github.com/wcpe/jianartifact/apps/server/internal/advisory"
	"github.com/wcpe/jianartifact/apps/server/internal/blobstore"
	"github.com/wcpe/jianartifact/apps/server/internal/catalog"
	"github.com/wcpe/jianartifact/apps/server/internal/guard"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
	"io"
	"log/slog"
	"path"
	"strings"
	"sync"
	"time"
)

var ErrSupplyDenied = errors.New("制品未通过供应链策略")

type supply struct {
	bound  sync.Map
	store  *blobstore.Store
	slots  chan struct{}
	assets *repository.AssetRepo
	pins   *repository.Pins
	policy guard.Policy
	dir    string
	repos  *repository.RepoRepo
}

func (s *AssetService) SetSupplyPolicy(p guard.Policy, dir string) error {
	if len(p.Curation) == 0 && len(p.Pins) == 0 && len(p.Signatures) == 0 && len(p.ImageRepositories) == 0 {
		s.supply = nil
		s.mutator.supply = nil
		return nil
	}
	gate := &supply{assets: s.assets, store: s.blobs, slots: make(chan struct{}, 2), pins: repository.NewPins(s.assets.DB()), policy: p, dir: dir, repos: s.repos}
	names := append([]string{}, p.Pins...)
	names = append(names, p.ImageRepositories...)
	for _, r := range p.Curation {
		names = append(names, r.Repository)
	}
	for _, r := range p.Signatures {
		names = append(names, r.Repository)
	}
	for _, name := range names {
		if name == "*" {
			continue
		}
		repo, e := s.repos.GetByName(name)
		if errors.Is(e, repository.ErrNotFound) {
			continue
		}
		if e != nil {
			return e
		}
		gate.bound.Store(name, repo.ID)
	}
	s.supply = gate
	s.mutator.supply = gate
	return nil
}

// 绑定物理 ID，使已启用的规则随仓库重命名继续生效。新仓库首次使用时补齐绑定。
func (g *supply) matches(r *repository.Repository, name string) bool {
	if name == "*" {
		return true
	}
	if name == r.Name {
		g.bound.LoadOrStore(name, r.ID)
		return true
	}
	id, found := g.bound.Load(name)
	return found && id == r.ID
}
func (g *supply) matchesAny(r *repository.Repository, names []string) bool {
	for _, name := range names {
		if g.matches(r, name) {
			return true
		}
	}
	return false
}

func (g *supply) curate(repo *repository.Repository, a *repository.Asset) error {
	for _, r := range g.policy.Curation {
		reason := ""
		if repo.Type != "group" && !g.matches(repo, r.Repository) && guard.PrefixMatch(r.Namespaces, a.Path) {
			reason = "namespace"
		}
		if g.matches(repo, r.Repository) {
			switch {
			case guard.PrefixMatch(r.Deny, a.Path):
				reason = "blocked"
			case len(r.Allow) > 0 && !guard.PrefixMatch(r.Allow, a.Path):
				reason = "not_allowed"
			case r.MinimumAge > 0:
				stamp, ok := r.Published[a.BlobHash]
				if !ok || time.Since(stamp) < time.Duration(r.MinimumAge)*time.Second {
					reason = "publication_age"
				}
			}
			if reason == "" && r.RejectVulnerable {
				name, version := artifactCoordinate(repo.Format, a.Path)
				res, err := advisory.Query(g.dir, repo.Format, name, version, 7*24*time.Hour)
				if err != nil {
					reason = "coverage"
				} else if len(res.IDs) > 0 {
					reason = "vulnerability"
				}
			}
		}
		if reason != "" {
			slog.Warn("内容治理命中", "mode", r.Mode, "repository_id", repo.ID, "sha256", a.BlobHash, "reason", reason)
			if r.Mode == "enforce" {
				return fmt.Errorf("%w: %s", ErrSupplyDenied, reason)
			}
		}
	}
	return nil
}

func artifactCoordinate(format, p string) (string, string) {
	parts := strings.Split(p, "/")
	switch format {
	case "cargo":
		if len(parts) == 5 && parts[0] == "cargo" && parts[1] == "crates" && cargoAssetPath(parts[2], parts[3]) == p {
			return parts[2], parts[3]
		}
	case "pypi":
		if n, v, e := migrationPyPINameVersion(path.Base(p)); e == nil {
			return n, v
		}
	case "nuget":
		if len(parts) == 4 && parts[0] == "v3-flatcontainer" && strings.HasSuffix(parts[3], ".nupkg") {
			return parts[1], parts[2]
		}
	default:
		c := catalog.ParseCoordinates(format, p)
		return c.Coordinate, c.Version
	}
	return "", ""
}

// 在任何隔离或元数据变更前裁决整个批次，提交时再核对物理仓库身份。
func (g *supply) prepare(items []repository.AssetMutationItem) (repository.MutationCompletionHook, error) {
	if g == nil {
		return nil, nil
	}
	sources := map[int64]*repository.Repository{}
	for _, item := range items {
		a := item.After
		if a == nil {
			continue
		}
		repo := sources[a.RepositoryID]
		if repo == nil {
			var err error
			repo, err = g.repos.GetByID(a.RepositoryID)
			if err != nil {
				return nil, err
			}
			sources[a.RepositoryID] = repo
		}
		if err := g.curate(repo, a); err != nil {
			return nil, err
		}
		if g.pinned(repo) {
			if e := g.pins.Prepare(a, repo.Type == "proxy"); e != nil {
				return nil, fmt.Errorf("%w: %w", ErrSupplyDenied, e)
			}
		}
	}
	return func(tx *sqlx.Tx) error {
		for id, before := range sources {
			r, e := g.repos.GetByIDTx(tx, id)
			if e != nil || r.Name != before.Name || r.Type != before.Type || r.Format != before.Format {
				return ErrSupplyDenied
			}
		}
		for _, item := range items {
			if a := item.After; a != nil {
				repo := sources[a.RepositoryID]
				if g.pinned(repo) {
					if e := g.pins.Commit(tx, a, repo.Type == "proxy"); e != nil {
						return e
					}
				}
			}
		}
		return nil
	}, nil
}

func (s *AssetService) guardRead(r *repository.Repository, a *repository.Asset, body io.ReadCloser, err error) (*repository.Asset, io.ReadCloser, error) {
	if err != nil || s.supply == nil {
		return a, body, err
	}
	if err = s.supply.curate(r, a); err != nil {
		_ = body.Close()
		return nil, nil, err
	}
	sig := s.supply.signature(r)
	pinned := s.supply.pinned(r)
	if pinned || sig != nil {
		defer body.Close()
		if pinned && s.supply.pins.Check(a) != nil {
			return nil, nil, ErrSupplyDenied
		}
		verified, e := verifiedCopy(a, body)
		if e != nil {
			return nil, nil, e
		}
		if sig != nil {
			if verifyErr := s.supply.verify(sig, r, a, verified.Name()); verifyErr != nil {
				_ = verified.Close()
				return nil, nil, ErrSupplyDenied
			}
		}
		return a, verified, nil
	}
	return a, body, nil
}
