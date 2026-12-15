package domain

import (
	"context"
	"log"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// AbortIntake 仅供同步上传确认未发布后调用，传入本次 IntakeCandidate 返回的原行。
// 公开提交结果未决时由发布恢复流程处理，不能据客户端断开判定失败。
func (s *AdmissionService) AbortIntake(ctx context.Context, row repository.AdmissionCandidateRow) error {
	if row.State != "awaiting_review" || row.ObjectKey == "" || row.PublishedAssetID != nil {
		return ErrAdmissionUnavailable
	}
	return s.rejectFailedCandidate(ctx, row)
}

// rejectFailedCandidate 只推进原请求确认过的版本。取消请求后仍给短事务一次机会，
// 不删除私有文件、封存清单或检测事实，也不将中断写成完整性失败。
func (s *AdmissionService) rejectFailedCandidate(ctx context.Context, row repository.AdmissionCandidateRow) error {
	if row.BootID != s.bootID || row.OperationID == "" {
		return repository.ErrNotFound
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	err := s.rows.Write(ctx, func(tx *sqlx.Tx) error {
		current, err := s.rows.GetTx(ctx, tx, row.OperationID, row.ActorUserID)
		if err != nil {
			return err
		}
		if current.BootID != row.BootID || current.RepositoryID != row.RepositoryID || current.CanonicalPath != row.CanonicalPath ||
			current.OriginRequestID != row.OriginRequestID || current.State != row.State || current.TargetVersion != row.TargetVersion || current.PublishedAssetID != nil {
			return repository.ErrNotFound
		}
		// 接收和协议收尾持有原文件键；同步检测途中只有已确认的封存清单投影。
		if row.ObjectKey != "" && current.ObjectKey != row.ObjectKey {
			return repository.ErrNotFound
		}
		switch row.State {
		case "receiving":
			if row.ObjectKey == "" || current.StagedEventID != nil {
				return repository.ErrNotFound
			}
		case "staged", "awaiting_review":
			if row.ManifestDigest == nil || current.ManifestDigest == nil || *current.ManifestDigest != *row.ManifestDigest {
				return repository.ErrNotFound
			}
		default:
			return repository.ErrNotFound
		}
		return s.rows.TransitionTx(ctx, tx, current, "rejected", "")
	}, s.commitWhenWritable)
	if err != nil {
		log.Printf("同步上传失败后未能关闭准入候选（operation=%s）：%v", row.OperationID, err)
		return admissionServiceError(err)
	}
	return nil
}
