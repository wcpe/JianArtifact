package main

import (
	"encoding/json"
	"errors"
	"github.com/wcpe/jianartifact/apps/server/internal/config"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/recovery"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
	"os"
	"path/filepath"
)

func pinCmd(args []string) error {
	if !(len(args) == 1 && args[0] == "list" || len(args) == 4 && (args[0] == "enroll" || args[0] == "approve")) {
		return errors.New("用法：pin list | approve <仓库> <路径> <摘要> | enroll <仓库> <路径> <摘要>")
	}
	cfg, err := config.OfflineStorage()
	if err != nil {
		return err
	}
	owner := recovery.New(cfg.DataDir)
	lock, err := owner.Acquire()
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = owner.CheckBoot(); err != nil {
		return err
	}
	if _, err = os.Lstat(filepath.Join(cfg.DataDir, "restore.pending")); !errors.Is(err, os.ErrNotExist) {
		return errors.New("存在待生效恢复或恢复标记不可读")
	}
	_, epoch, err := persistence.OfflineInventory(cfg.DBPath)
	if err != nil {
		return err
	}
	if err = owner.CheckEpoch(epoch); err != nil {
		return err
	}
	if err = owner.CheckBinding(nil, "normal"); err != nil {
		return err
	}
	db, err := persistence.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer db.Close()
	pins := repository.NewPins(db)
	if args[0] == "list" {
		list, e := pins.Pending()
		if e != nil {
			return e
		}
		return json.NewEncoder(os.Stdout).Encode(list)
	}
	repo, err := repository.NewRepoRepo(db).GetByName(args[1])
	if err != nil {
		return err
	}
	if args[0] == "approve" {
		return pins.Approve(repo.ID, args[2], args[3])
	}
	a, err := repository.NewAssetRepo(db).GetByPath(repo.ID, args[2])
	if err != nil {
		return err
	}
	if a.BlobHash != args[3] {
		return repository.ErrUntrustedDigest
	}
	store, err := configuredStore(cfg, cfg.BlobBackend)
	if err != nil {
		return err
	}
	if _, _, err = store.Checksums(a.BlobHash); err != nil {
		return err
	}
	size, err := store.Size(a.BlobHash)
	if err != nil || size != a.Size {
		return repository.ErrUntrustedDigest
	}
	return pins.Enroll(a)
}
