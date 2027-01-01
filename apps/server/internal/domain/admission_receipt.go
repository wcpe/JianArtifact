package domain

import (
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// AdmissionCommit 把候选字节绑定到发布事务中的具体资产。操作成功回执只能在引用落库后、提交前产生。
type AdmissionCommit func(asset *repository.Asset) repository.MutationCompletionHook

func (s *AdmissionService) checkScanTx(ctx context.Context, tx *sqlx.Tx, row repository.AdmissionCandidateRow, manual bool) error {
	if row.ManifestVersion == nil || row.BlobHash == nil {
		return ErrAdmissionUnavailable
	}
	job, e := s.jobs.GetByOperationTx(ctx, tx, row.OperationID, *row.ManifestVersion)
	if e != nil || job.State != "completed" || job.Engine != admissionScanEngine || job.EngineVersion != admissionScanEngineVersion ||
		job.RulesVersion != admissionScanRulesVersion || job.ParserProfileVersion != admissionScanParserProfile ||
		(job.Verdict != "approved" && (!manual || job.Verdict != "pending_review")) {
		return ErrAdmissionUnavailable
	}
	facts, e := s.jobs.FactsTx(ctx, tx, job.JobID)
	if e != nil || len(facts) == 0 {
		return ErrAdmissionUnavailable
	}
	f := facts[len(facts)-1]
	if f.WorkerID != job.WorkerID || f.LeaseGeneration != job.LeaseGeneration || f.ObjectDigest != *row.BlobHash ||
		f.Integrity != "passed" || f.Verdict != job.Verdict || f.CoverageRequired < 1 || f.CoverageCompleted != f.CoverageRequired || f.CoverageMissing != "[]" {
		return ErrAdmissionUnavailable
	}
	return nil
}

// BindCommit 在锁内重读凭据、仓库授权、候选版本和检测事实，不能仅凭入口层检查提交。
func (s *AdmissionService) BindCommit(ctx context.Context, p *auth.Principal, row repository.AdmissionCandidateRow) AdmissionCommit {
	return func(a *repository.Asset) repository.MutationCompletionHook {
		return func(tx *sqlx.Tx) error {
			if a == nil || p == nil || row.OperationID == "" || s.freeze == nil {
				return ErrAdmissionUnavailable
			}
			if err := s.freeze.RequireBusinessWrite(); err != nil {
				return err
			}
			current, err := s.authorizedRowTx(ctx, tx, p, row.OperationID)
			if err != nil {
				return err
			}
			if current.RepositoryID != row.RepositoryID || current.OriginRequestID != row.OriginRequestID ||
				current.ActorUserID != p.UserID || current.SessionID != row.SessionID || current.AccountEpoch != p.AccountEpoch ||
				current.ObjectKey != row.ObjectKey || current.TargetVersion != row.TargetVersion || current.State != "awaiting_review" ||
				current.ExpiresUnix <= time.Now().Unix() || current.BytesSwept == nil || *current.BytesSwept || current.ManifestDigest == nil ||
				current.BlobHash == nil || current.SizeBytes == nil ||
				current.CanonicalPath != row.CanonicalPath {
				return ErrAdmissionUnavailable
			}
			repo, err := s.repos.GetByIDTx(tx, row.RepositoryID)
			if err != nil || repo.Type != "hosted" || *current.ManifestDigest != admissionManifestDigest(current, repo.Format, *current.BlobHash, *current.SizeBytes) {
				return ErrAdmissionUnavailable
			}
			// Cargo 迁移会合并已经逐行复核过的索引，输入与派生索引仅允许同一个包。
			if *current.BlobHash != a.BlobHash || *current.SizeBytes != a.Size {
				name, ok := cargoMigrationIndexName(current.CanonicalPath)
				if p.Kind != auth.KindInternal || repo.Format != "cargo" || !ok || a.Path != cargoHostedIndexAssetPath(name) {
					return ErrAdmissionUnavailable
				}
			}
			if current.CanonicalPath != a.Path && p.Kind != auth.KindInternal {
				// OCI 的逻辑 tag 和 blob 策略路径与实际摘要地址不同。
				if repo.Format != "docker" || !ociReceiptPath(current.CanonicalPath, a) {
					return ErrAdmissionUnavailable
				}
			}
			if err = s.checkScanTx(ctx, tx, current, false); err != nil {
				return err
			}
			asset := *a
			asset.RepositoryID = repo.ID
			id, err := s.rows.PublishedAssetIDTx(ctx, tx, asset, repo.Format)
			if err != nil {
				return errors.Join(ErrAdmissionUnavailable, err)
			}
			current.PublishedAssetID = &id
			if err = s.rows.TransitionTx(ctx, tx, current, "published", ""); err != nil {
				return errors.Join(ErrAdmissionUnavailable, err)
			}
			return nil
		}
	}
}

func ociReceiptPath(logical string, a *repository.Asset) bool {
	if logical == "oci/blobs/"+a.BlobHash {
		return a.Path == ociBlobPath(a.BlobHash)
	}
	tag := strings.TrimPrefix(logical, "oci/tags/")
	i := strings.LastIndexByte(tag, '/')
	return tag != logical && i > 0 && i < len(tag)-1 && a.Path == ociManifestPath(tag[:i], "sha256:"+a.BlobHash)
}

func commitCandidate(hooks []AdmissionCommit, a *repository.Asset) repository.MutationCompletionHook {
	if len(hooks) == 0 || hooks[0] == nil {
		return nil
	}
	return hooks[0](a)
}

// PutAdmittedWithTimestamps 仅供在线、离线迁移写回使用。
func (s *AssetService) PutAdmittedWithTimestamps(repo, path string, r io.Reader, modified time.Time, hook AdmissionCommit) (*repository.Asset, error) {
	if hook == nil {
		return nil, ErrAdmissionUnavailable
	}
	return s.putWithCommitHook(repo, path, r, "application/octet-stream", func(a *repository.Asset) repository.MutationCompletionHook {
		applySourceTimestamp(a, modified)
		return hook(a)
	}, true)
}

// ReviewRequired 提供可追踪的操作号，响应中不带原始检测材料。
type ReviewRequired struct{ OperationID string }

func (e *ReviewRequired) Error() string { return "pending_review" }
func (s *AdmissionService) requireAutomatic(ctx context.Context, row repository.AdmissionCandidateRow) error {
	return s.rows.Read(ctx, func(tx *sqlx.Tx) error {
		if e := s.checkScanTx(ctx, tx, row, true); e != nil {
			return e
		}
		job, e := s.jobs.GetByOperationTx(ctx, tx, row.OperationID, *row.ManifestVersion)
		if e != nil {
			return ErrAdmissionUnavailable
		}
		if job.Verdict == "pending_review" {
			return &ReviewRequired{OperationID: row.OperationID}
		}
		return nil
	})
}

// 当前账号、发起人权限、检测版本、确认消费和公开状态使用同一事务视图。
func (s *AdmissionService) consumeDecisionTx(ctx context.Context, tx *sqlx.Tx, p *auth.Principal, row repository.AdmissionCandidateRow, token string, approve bool) error {
	actor, e := s.revalidatePrincipal(ctx, tx, p)
	if e != nil || actor.Role != "admin" || p.Kind != auth.KindSession {
		return ErrAdmissionForbidden
	}
	current, e := s.rows.GetAnyTx(ctx, tx, row.OperationID)
	if e != nil || current.State != "awaiting_review" || current.TargetVersion != row.TargetVersion || current.ManifestDigest == nil || row.ManifestDigest == nil || *current.ManifestDigest != *row.ManifestDigest || current.ExpiresUnix <= time.Now().Unix() {
		return ErrConfirmationStale
	}
	if approve {
		if e = s.checkScanTx(ctx, tx, current, true); e != nil {
			return ErrConfirmationStale
		}
		var u repository.User
		if e = tx.GetContext(ctx, &u, "SELECT id,username,role,status FROM user WHERE id=? AND account_epoch=? AND status='active'", row.ActorUserID, row.AccountEpoch); e != nil {
			return ErrAdmissionForbidden
		}
		if _, e = s.authorizeRepository(ctx, tx, &u, row.RepositoryID); e != nil {
			return ErrAdmissionForbidden
		}
		if strings.HasPrefix(row.SessionID, "token:") {
			id, err := strconv.ParseInt(strings.TrimPrefix(row.SessionID, "token:"), 10, 64)
			if err != nil {
				return ErrAdmissionForbidden
			}
			tokenActor := auth.Principal{UserID: u.ID, TokenID: id, Kind: auth.KindToken, AccountEpoch: row.AccountEpoch}
			if _, e = s.revalidatePrincipal(ctx, tx, &tokenActor); e != nil {
				return ErrAdmissionForbidden
			}
		} else if !strings.HasPrefix(row.SessionID, "basic:") && !strings.HasPrefix(row.SessionID, "internal:") {
			var n int
			e = tx.GetContext(ctx, &n, "SELECT count(*) FROM credential_session WHERE session_id=? AND user_id=? AND account_epoch=? AND expires_at>unixepoch() AND revoked_at IS NULL", row.SessionID, u.ID, row.AccountEpoch)
			if e != nil || n != 1 {
				return ErrAdmissionForbidden
			}
		}
	}
	ok, e := s.jobs.ConsumeConfirmationTx(ctx, tx, token, time.Now().UTC())
	if e != nil || !ok {
		return ErrConfirmationStale
	}
	return nil
}
