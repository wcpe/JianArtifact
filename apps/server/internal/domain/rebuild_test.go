package domain

import (
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/recovery"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
	"os"
	"path/filepath"
	"testing"
)

func TestRebuildWithoutSource(t *testing.T) {
	src := newRestoreTargetFixture(t)
	src.seedAssetsForRestore(t, "unverified")
	if _, err := repository.NewUserRepo(src.db).Create("old-admin", "!", "admin"); err != nil {
		t.Fatal(err)
	}
	archive := src.generateRestorePackage(t)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "blobs", "tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "jianartifact.db")
	run := func() error {
		return RebuildOffline(dir, path, archive, "new-admin", "long-test-pass-119", "test recovery")
	}
	if err := run(); err != nil {
		t.Fatal(err)
	}
	if err := run(); err == nil {
		t.Fatal("重复使用非空目录")
	}
	st := recovery.New(dir)
	if err := st.CheckBoot(); err != nil {
		t.Fatal(err)
	}
	db, err := persistence.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	for _, q := range []string{"SELECT COUNT(*) FROM user WHERE username='old-admin'", "SELECT COUNT(*) FROM repository", "SELECT COUNT(*) FROM asset", "SELECT COUNT(*) FROM api_token", "SELECT COUNT(*) FROM security_totp_factor"} {
		if err = db.Get(&n, q); err != nil || n != 0 {
			t.Fatalf("旧状态不应进入重建库：%s %d %v", q, n, err)
		}
	}
	svc := NewSecurityIncidentService(repository.NewSecurityAuthFactorRepo(db), nil)
	svc.SetRecoveryStore(st)
	ctx := t.Context()
	g, err := svc.RecoveryGateStatus(ctx)
	if err != nil || g.State != "ready_for_review" || g.GapStatus != "unknown" || g.CheckpointStatus != "missing" || g.RestoreID == nil {
		t.Fatalf("重建必须带缺口进入审核，%+v %v", g, err)
	}
	id := *g.RestoreID
	if svc.ReportRestoreCheckpoint(ctx, id, "verified", 0) == nil {
		t.Fatal("无源重建不可伪装为签名恢复")
	}
	if err = svc.ConfirmRestore(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err = svc.ConfirmRestore(ctx, id); err == nil {
		t.Fatal("重复解闸")
	}
	if _, err = os.Stat(filepath.Join(st.Dir, "quarantine", "package.tar.gz")); err != nil {
		t.Fatal(err)
	}
	if err = st.CheckBoot(); err != nil {
		t.Fatal(err)
	}
}
