package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/wcpe/jianartifact/apps/server/internal/blobstore"
	"github.com/wcpe/jianartifact/apps/server/internal/config"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/recovery"
)

func offlineStorage(args []string) error {
	const usage = "用法：storage migrate --from local|s3 --to s3|local [--apply] 或 integrity verify [--backend local|s3]"
	if len(args) < 2 {
		return errors.New(usage)
	}
	flags := flag.NewFlagSet("storage", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var src, target string
	var apply bool
	switch args[0] + " " + args[1] {
	case "storage migrate":
		flags.StringVar(&src, "from", "", "源后端")
		flags.StringVar(&target, "to", "", "目标后端")
		flags.BoolVar(&apply, "apply", false, "执行复制")
	case "integrity verify":
		flags.StringVar(&src, "backend", "", "待校验后端")
	default:
		return errors.New(usage)
	}
	if flags.Parse(args[2:]) != nil || flags.NArg() != 0 {
		return errors.New(usage)
	}
	if args[0] == "storage" && !((src == "local" && target == "s3") || (src == "s3" && target == "local")) {
		return errors.New(usage)
	}
	cfg, err := config.OfflineStorage()
	if err != nil {
		return err
	}
	if src == "" {
		src = cfg.BlobBackend
	}
	source, err := configuredStore(cfg, src)
	if err != nil {
		return err
	}
	var dest *blobstore.Store
	if target != "" {
		dest, err = configuredStore(cfg, target)
		if err != nil {
			return err
		}
	}
	guard := recovery.New(cfg.DataDir)
	lock, err := guard.Acquire()
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = guard.CheckBoot(); err != nil {
		return err
	}
	if _, err = os.Lstat(filepath.Join(cfg.DataDir, "restore.pending")); !errors.Is(err, os.ErrNotExist) {
		return errors.New("存在待生效恢复或标记不可读")
	}
	refs, epoch, err := persistence.OfflineInventory(cfg.DBPath)
	if err != nil {
		return err
	}
	if err = guard.CheckEpoch(epoch); err != nil {
		return err
	}
	if err = guard.CheckBinding(nil, "normal"); err != nil {
		return err
	}
	result, err := blobstore.Inspect(source, dest, refs, apply)
	if e := json.NewEncoder(os.Stdout).Encode(result); e != nil {
		return e
	}
	if target != "" && !apply {
		fmt.Fprintln(os.Stderr, "仅预演，未复制。确认后追加 --apply 执行。")
	}
	return err
}
