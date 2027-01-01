package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/recovery"
)

func TestOfflineStorageGuards(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("JIAN_DATA_DIR", dir)
	t.Setenv("JIAN_BLOB_BACKEND", "local")
	verify := func() error { return offlineStorage([]string{"integrity", "verify"}) }
	if verify() == nil {
		t.Fatal("无实例不应初始化")
	}
	db, err := persistence.Open(filepath.Join(dir, "jianartifact.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(filepath.Join(dir, "blobs"), 0700); err != nil {
		t.Fatal(err)
	}
	if err = verify(); err != nil {
		t.Fatal(err)
	}
	lock, err := recovery.New(dir).Acquire()
	if err != nil {
		t.Fatal(err)
	}
	if verify() == nil {
		t.Error("应拒绝在线操作")
	}
	_ = lock.Close()
	if err = os.WriteFile(filepath.Join(dir, "restore.pending"), []byte("pending"), 0600); err != nil {
		t.Fatal(err)
	}
	if verify() == nil {
		t.Fatal("待恢复实例不应复制")
	}
}
