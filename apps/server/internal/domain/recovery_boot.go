package domain

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/wcpe/jianartifact/apps/server/internal/archive"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/recovery"
)

func stagedTicket(dir string, p *PendingRestore) (recovery.Ticket, error) {
	path := filepath.Join(restoreStagingDirName, archive.DBName)
	if p.StagedDBRelativePath != path {
		return recovery.Ticket{}, recovery.ErrProof
	}
	file := filepath.Join(dir, path)
	t, err := recovery.Snapshot(file)
	if err != nil {
		return t, err
	}
	t.RestoreID = p.ImportID
	t.PackageID = p.PackageID
	t.DatabaseSHA256, err = recovery.Digest(file)
	return t, err
}

// OfflineRecovery 只在本机停服时运行。可信公钥由操作员在目标机独立配置。
func OfflineRecovery(dir, dbPath, action string) error {
	s := recovery.New(dir)
	lock, err := s.Acquire()
	if err != nil {
		return err
	}
	defer lock.Close()
	switch action {
	case "init":
		return s.InitSource()
	case "challenge":
		p, e := readPendingFile(dir)
		if e != nil || p == nil {
			return recovery.ErrProof
		}
		t, e := stagedTicket(dir, p)
		if e != nil {
			return e
		}
		_, e = s.NewTicket(t)
		return e
	case "seal":
		if p, e := readPendingFile(dir); e != nil || p != nil {
			return recovery.ErrProof
		}
		t, e := recovery.Snapshot(dbPath)
		if e != nil {
			return e
		}
		return s.Seal(t.StateSHA256, t.Epoch, t.Watermark, func(challenge recovery.Ticket) error {
			// 从源机自己的备份目录独立核对归档，不能只按目标上报的摘要签发。
			if !filepath.IsLocal(challenge.PackageID) || filepath.Base(challenge.PackageID) != challenge.PackageID {
				return recovery.ErrProof
			}
			r, m, err := archive.Open(filepath.Join(dir, "backups", challenge.PackageID+".tar.gz"))
			if err != nil || m.PackageID != challenge.PackageID || m.DB.SHA256 != challenge.DatabaseSHA256 {
				return recovery.ErrProof
			}
			return r.Verify(true)
		})
	default:
		return errors.New("用法：admin recovery init|challenge|seal")
	}
}

// ApplySealedRestore 在启动监听、作业和业务连接池之前核对库外授权。
// 未经核对的包保留在暂存区，不把旧账号或旧授权带回在线服务。
func ApplySealedRestore(dir, dbPath, blobDir string) (bool, RestoreOutcome, error) {
	s := recovery.New(dir)
	if err := s.CheckBoot(); err != nil {
		return false, RestoreOutcome{}, err
	}
	p, err := readPendingFile(dir)
	if err != nil || p == nil {
		return false, RestoreOutcome{}, err
	}
	snapshot, err := stagedTicket(dir, p)
	if err != nil {
		return false, RestoreOutcome{}, err
	}
	t, err := s.Verify(p.ImportID, snapshot.Epoch, snapshot.Watermark)
	if err != nil || t.DatabaseSHA256 != snapshot.DatabaseSHA256 || t.StateSHA256 != snapshot.StateSHA256 || t.PackageID != p.PackageID {
		return false, RestoreOutcome{}, recovery.ErrProof
	}
	if err = s.CheckEpoch(t.Epoch); err != nil {
		return false, RestoreOutcome{}, err
	}
	if err = s.Arm(t); err != nil {
		return false, RestoreOutcome{}, err
	}
	applied, out, err := ApplyPendingRestore(dir, dbPath, blobDir)
	if err != nil || !applied {
		return false, out, errors.Join(recovery.ErrProof, err)
	}
	if err = isolateImportedDB(dbPath, t); err != nil {
		return false, out, fmt.Errorf("恢复后隔离失败：%w", err)
	}
	if err = s.Activated(t); err != nil {
		return false, out, err
	}
	return true, out, nil
}

func isolateImportedDB(path string, t recovery.Ticket) error {
	if _, err := os.Stat(path); err != nil {
		return err
	}
	db, err := persistence.Open(path)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.Beginx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// 旧会话与机器凭据即使在相同的签名密钥下也失效。不给旧审批或外发任务第二次执行机会。
	for _, q := range []string{
		"UPDATE user SET account_epoch=account_epoch+1",
		"DELETE FROM credential_session",
		"DELETE FROM api_token",
		"UPDATE security_auth_challenge SET state='cancelled' WHERE state='issued'",
		"UPDATE security_claim_ticket SET state='cancelled' WHERE state='issued'",
		"DELETE FROM security_recovery_code",
		"DELETE FROM security_qq_binding",
		"UPDATE security_notification_delivery SET state='failed',next_retry_unix=9223372036854775807,last_error='recovery_invalidated' WHERE state!='accepted'",
		"UPDATE security_action SET state='expired' WHERE state IN ('previewed','confirmed')",
		"UPDATE private_admission_candidate SET state='expired',target_version=target_version+1 WHERE state IN ('receiving','staged','awaiting_review')",
	} {
		if _, err = tx.Exec(q); err != nil {
			return err
		}
	}
	res, err := tx.Exec("UPDATE recovery_gate SET state='isolated',restore_id=?,checkpoint_status='none',gap_status='unknown',verified_watermark=0,reason='等待核对封存凭证',updated_at=unixepoch() WHERE row_id=1 AND security_epoch=? AND state='normal'", t.RestoreID, t.Epoch)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil || n != 1 {
		return recovery.ErrProof
	}
	return tx.Commit()
}

// CheckPendingChallenge 防止手动隔离时填入与待恢复数据库无关、无法核对的恢复标识。
func CheckPendingChallenge(s recovery.Store, id string) error {
	dir := filepath.Dir(s.Dir)
	p, err := readPendingFile(dir)
	if err != nil || p == nil || p.ImportID != id {
		return ErrSecurityConfirmationStale
	}
	return nil
}
