package domain

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/wcpe/jianartifact/apps/server/internal/archive"
	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/recovery"
)

// RebuildOffline 在新目录重建受控管理员。未知状态整个隔离，绝不附加或执行旧库中的 SQL。
func RebuildOffline(dir, dbPath, source, user, password, reason string) error {
	if strings.TrimSpace(user) == "" || len(user) > 64 || strings.EqualFold(user, AnonymousUsername) || strings.ContainsAny(user, "\r\n\t ") || len(password) < 12 || len(password) > 256 || strings.TrimSpace(reason) == "" || len(reason) > 512 || source == "" {
		return ErrValidation
	}
	if filepath.Dir(dbPath) != dir {
		return ErrValidation
	}
	s := recovery.New(dir)
	lock, err := s.Acquire()
	if err != nil {
		return err
	}
	defer lock.Close()
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != "owner.lock" {
			return recovery.ErrProof
		}
	}
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm", pendingPath(dir), stagingDir(dir), filepath.Join(dir, "backups")} {
		if _, err = os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("重建只允许使用未初始化的新数据目录")
		}
	}
	// config.Load 创建空 blobs/tmp。仅允许这个空目录，不接受残留文件或符号链接。
	blobs := filepath.Join(dir, "blobs")
	if info, e := os.Lstat(blobs); e == nil {
		if !info.IsDir() {
			return recovery.ErrProof
		}
		rows, e := os.ReadDir(blobs)
		if e != nil {
			return e
		}
		for _, entry := range rows {
			if entry.Name() != "tmp" || !entry.IsDir() {
				return recovery.ErrProof
			}
			if files, e := os.ReadDir(filepath.Join(blobs, "tmp")); e != nil || len(files) != 0 {
				return recovery.ErrProof
			}
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	if info, e := os.Lstat(source); e != nil || !info.Mode().IsRegular() {
		return ErrValidation
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	quarantine := filepath.Join(s.Dir, "quarantine")
	if err = os.Mkdir(quarantine, 0700); err != nil {
		return err
	}
	file := filepath.Join(quarantine, "package.tar.gz")
	if err = copyRegularFile(source, file); err != nil {
		return err
	}
	reader, manifest, err := archive.Open(file)
	if err != nil {
		return err
	}
	if err = reader.Verify(true); err != nil {
		return err
	}
	digest, err := recovery.Digest(file)
	if err != nil {
		return err
	}
	// 先落盘库外标记，建库中断时拒绝按首次初始化启动。
	t, err := s.NewRebuild(manifest.PackageID, digest)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	db, err := persistence.Open(dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	if err = db.Migrate(); err != nil {
		return err
	}
	tx, err := db.Beginx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.Exec("INSERT INTO user(username,password_hash,role,status) VALUES(?,?,'admin','active')", user, hash); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE setting SET value='false' WHERE key='anonymous_access_enabled'"); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE recovery_gate SET state='ready_for_review',restore_id=?,checkpoint_status='missing',gap_status='unknown',reason=?,updated_at=unixepoch() WHERE row_id=1", t.RestoreID, "本机重建，旧包和未知权限保持隔离。"+reason); err != nil {
		return err
	}
	return tx.Commit()
}
