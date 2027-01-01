package domain

import (
	"context"
	"errors"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// BindBatchPublishCompletion 将表单主文件候选的标记并入整批资产完成事务。
// 仅主文件有候选，派生文件只随整批一起提交；任一复核或标记失败都回滚整批。
func (s *AdmissionService) BindBatchPublishCompletion(ctx context.Context, principal *auth.Principal, row repository.AdmissionCandidateRow, mainPath string, planned []*repository.Asset) repository.MutationCompletionHook {
	// 完成钩子只拿到事务，提前截取本批资产引用，避免后续改动影响复核。
	assets := make([]repository.Asset, 0, len(planned))
	mainCount := 0
	for _, asset := range planned {
		if asset == nil {
			continue
		}
		assets = append(assets, *asset)
		if asset.Path == mainPath {
			mainCount++
		}
	}
	return func(tx *sqlx.Tx) error {
		if s == nil || s.freeze == nil || principal == nil || row.OperationID == "" || mainPath == "" || mainCount != 1 {
			return ErrAdmissionUnavailable
		}
		repo, err := s.repos.GetByIDTx(tx, row.RepositoryID)
		if err != nil {
			return errors.Join(ErrAdmissionUnavailable, err)
		}
		if repo.Type != "hosted" || repo.Format != "maven" {
			return ErrAdmissionUnavailable
		}
		// 表单暂存的资产不带仓库号，这里按候选所属仓库补齐后再交完成事务复核。
		for i := range assets {
			assets[i].RepositoryID = repo.ID
		}
		if _, err := completeAdmissionPublishTx(ctx, s, tx, principal, repo, principal.UserID, row, assets, mainPath); err != nil {
			return errors.Join(ErrAdmissionUnavailable, err)
		}
		return nil
	}
}

// completeAdmissionPublishTx 在同一完成事务内复核候选与本次实际写入的主资产并置 published。
// 返回事务内回查到的真实资产号；任一复核或标记失败都由调用方事务整体回滚。
func completeAdmissionPublishTx(ctx context.Context, s *AdmissionService, tx *sqlx.Tx, principal *auth.Principal, repo *repository.Repository, actor int64, row repository.AdmissionCandidateRow, assets []repository.Asset, mainPath string) (int64, error) {
	if s == nil || principal == nil || actor != principal.UserID || repo == nil || s.freeze == nil ||
		(repo.Format != "raw" && repo.Format != "maven") {
		return 0, ErrAdmissionUnavailable
	}
	if err := s.freeze.RequireBusinessWrite(); err != nil {
		return 0, err
	}
	current, err := s.authorizedRowTx(ctx, tx, principal, row.OperationID)
	if err != nil {
		return 0, err
	}
	var main repository.Asset
	matched := 0
	for _, asset := range assets {
		if asset.RepositoryID == repo.ID && asset.Path == mainPath {
			main, matched = asset, matched+1
		}
	}
	if matched != 1 {
		return 0, ErrAdmissionUnavailable
	}
	if current.ObjectKey != row.ObjectKey || current.BootID != row.BootID ||
		current.TargetVersion != row.TargetVersion || current.ExpiresUnix != row.ExpiresUnix || current.ExpiresUnix <= time.Now().Unix() ||
		current.SessionID != row.SessionID || current.OriginRequestID != row.OriginRequestID || current.ContentType != row.ContentType {
		return 0, ErrAdmissionUnavailable
	}
	// 同时核对入口快照与库内现态，避免用同路径其他版本的字节或清单完成发布。
	manifest := admissionManifestDigest(row, repo.Format, main.BlobHash, main.Size)
	for _, candidate := range []repository.AdmissionCandidateRow{row, current} {
		if candidate.State != "awaiting_review" || candidate.PublishedAssetID != nil || candidate.BytesSwept == nil || *candidate.BytesSwept ||
			candidate.ActorUserID != actor || candidate.AccountEpoch != principal.AccountEpoch || candidate.AuthMethod != principal.AuthSource ||
			candidate.RepositoryID != main.RepositoryID || candidate.CanonicalPath != main.Path ||
			candidate.BlobHash == nil || *candidate.BlobHash != main.BlobHash || candidate.SizeBytes == nil || *candidate.SizeBytes != main.Size ||
			candidate.ManifestVersion == nil || *candidate.ManifestVersion != 1 || candidate.ManifestDigest == nil || *candidate.ManifestDigest != manifest {
			return 0, ErrAdmissionUnavailable
		}
	}
	if err = s.checkScanTx(ctx, tx, current, false); err != nil {
		return 0, err
	}
	id, err := s.rows.PublishedAssetIDTx(ctx, tx, main, repo.Format)
	if err != nil {
		return 0, err
	}
	current.PublishedAssetID = &id
	if err := s.rows.TransitionTx(ctx, tx, current, "published", ""); err != nil {
		return 0, err
	}
	return id, nil
}
