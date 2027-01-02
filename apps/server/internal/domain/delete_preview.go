package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"

	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// ErrDeleteChanged 要求调用方重新取得计划并再次确认，绝不自动重试写操作。
var ErrDeleteChanged = fmt.Errorf("%w: 删除范围已变化，请重新预览", ErrConflict)

// DeletePreview 将删除与重写分别计数。Bytes 是删除行的逻辑大小，去重存储下不代表磁盘释放量。
type DeletePreview struct {
	Repository string   `json:"repository"`
	Format     string   `json:"format"`
	Type       string   `json:"type"`
	Revision   string   `json:"revision"`
	Deleted    int      `json:"deleted"`
	Bytes      int64    `json:"bytes"`
	Paths      []string `json:"paths"`
	Rewrites   []string `json:"rewrites"`
	ACLCount   int      `json:"aclCount"`
	Aliases    []string `json:"aliases"`
}

type deletePlanner struct {
	*AssetService
	preview bool
	staged  []string // 每次成功申请的暂存引用只在请求结束时释放一次。
}

// 只绑定真实前镜像和用户的选择，不绑定重写时生成的时钟、操作 ID。
func describeDelete(repo *repository.Repository, targets []AssetOperationTarget, items []repository.AssetMutationItem, acl []repository.Acl, aliases []string) (*DeletePreview, error) {
	p := &DeletePreview{Repository: repo.Name, Format: repo.Format, Type: repo.Type, Paths: []string{}, Rewrites: []string{}, Aliases: append([]string{}, aliases...), ACLCount: len(acl)}
	h := sha256.New()
	enc := json.NewEncoder(h)
	if err := enc.Encode([]any{repo, targets, acl, aliases}); err != nil {
		return nil, err
	}
	ordered := slices.Clone(items)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Path < ordered[j].Path })
	for _, i := range ordered {
		if i.Before == nil {
			return nil, ErrConflict
		}
		if err := enc.Encode(i.Before); err != nil {
			return nil, err
		}
		if i.After == nil {
			p.Bytes += i.Before.Size
			p.Paths = append(p.Paths, i.Path)
		} else {
			p.Rewrites = append(p.Rewrites, i.Path)
		}
	}
	p.Deleted = len(p.Paths)
	if err := enc.Encode(p.Rewrites); err != nil {
		return nil, err
	}
	p.Revision = hex.EncodeToString(h.Sum(nil))
	return p, nil
}

// PreviewDelete 在读门内复用正式解析器，不暂存 blob、不运行审计或写入钩子。
func (s *AssetService) PreviewDelete(name string, targets []AssetOperationTarget) (*DeletePreview, error) {
	if s.mutator == nil {
		return nil, ErrConflict
	}
	var plan *DeletePreview
	err := s.mutator.Read(func() error {
		var e error
		plan, e = s.previewDeleteLocked(name, targets)
		return e
	})
	return plan, err
}

func (s *AssetService) previewDeleteLocked(name string, targets []AssetOperationTarget) (*DeletePreview, error) {
	if len(targets) == 0 {
		return nil, ErrValidation
	}
	if len(targets) > maxAssetOperationItems {
		return nil, ErrOperationLimit
	}
	repo, err := s.repos.GetByName(name)
	if err != nil {
		return nil, mapNotFound(err)
	}
	if repo.Type != "hosted" {
		return nil, ErrRepositoryNotWritable
	}
	planner := deletePlanner{AssetService: s, preview: true}
	items, _, err := planner.planDelete(repo, targets)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 || len(items) > maxAssetOperationItems {
		return nil, ErrOperationLimit
	}
	return describeDelete(repo, targets, items, nil, nil)
}

// 规划和获取写门之间仍可能插入新的目录成员，提交前须在同一写门中重新展开并复核。
func (s *AssetService) applyConfirmedDelete(repo *repository.Repository, op AssetOperation, items []repository.AssetMutationItem, envelope repository.OperationEnvelope, hook repository.MutationCompletionHook) error {
	planned, err := describeDelete(repo, op.Targets, items, nil, nil)
	if err != nil {
		return err
	}
	if planned.Revision != op.Revision {
		return ErrDeleteChanged
	}
	s.mutator.gate.Lock()
	defer s.mutator.gate.Unlock()
	current, err := s.previewDeleteLocked(repo.Name, op.Targets)
	if err != nil {
		return deletePlanError(err)
	}
	if current.Revision != op.Revision {
		return ErrDeleteChanged
	}
	_, err = s.mutator.applyLockedWithEnvelopeAndHook(items, &envelope, "", hook)
	return err
}

func deletePlanError(err error) error {
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrOperationLimit) || errors.Is(err, ErrLogicalDeleteRequired) || errors.Is(err, ErrRepositoryNotWritable) {
		return ErrDeleteChanged
	}
	return err
}

// PreviewDelete 按仓库实际删除流程的上限取快照，并包含授权、别名及代理缓存。
func (s *RepositoryService) PreviewDelete(name string) (*DeletePreview, error) {
	repo, err := s.repos.GetByName(name)
	if err != nil {
		return nil, mapNotFound(err)
	}
	assets, err := s.assets.ListByRepo(repo.ID, "", maxAssetOperationItems+1, 0)
	if err != nil {
		return nil, err
	}
	if len(assets) > maxAssetOperationItems {
		return nil, ErrOperationLimit
	}
	acl, err := s.acls.ListByRepo(repo.ID)
	if err != nil {
		return nil, err
	}
	aliases, err := s.repos.ListAliases(repo.ID)
	if err != nil {
		return nil, err
	}
	return describeDelete(repo, nil, deleteMutationItems(assets), acl, aliases)
}
