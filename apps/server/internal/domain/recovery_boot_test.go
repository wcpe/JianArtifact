package domain

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/recovery"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

func TestSealedRestore(t *testing.T) {
	src, dst := newRestoreTargetFixture(t), newRestoreTargetFixture(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	src.seedAssetsForRestore(t, "sample")
	pkg := src.generateRestorePackage(t)
	must(os.MkdirAll(filepath.Join(src.dir, "backups"), 0700))
	archivePath := filepath.Join(src.dir, "backups", "bk-source-"+filepath.Base(src.dir)+".tar.gz")
	must(os.Rename(pkg, archivePath))
	pkg = archivePath
	_, err := dst.svc.Stage(ctx, RestoreRequest{SourcePath: pkg, Origin: "upload", Operator: "tester", Overwrite: true})
	must(err)
	must(src.db.Close())
	must(dst.db.Close())
	srcStore, dstStore := recovery.New(src.dir), recovery.New(dst.dir)
	copyMaterial := func(from recovery.Store, a string, to recovery.Store, b string) {
		t.Helper()
		raw, e := os.ReadFile(filepath.Join(from.Dir, a))
		must(e)
		must(os.MkdirAll(to.Dir, 0700))
		must(os.WriteFile(filepath.Join(to.Dir, b), raw, 0600))
	}
	restore := func() error {
		_, _, e := ApplySealedRestore(dst.dir, dst.dbPath, filepath.Join(dst.dir, "blobs"))
		return e
	}
	must(OfflineRecovery(src.dir, src.dbPath, "init"))
	copyMaterial(srcStore, "source.pub", dstStore, "trusted.pub")
	must(OfflineRecovery(dst.dir, dst.dbPath, "challenge"))
	if !errors.Is(restore(), recovery.ErrProof) {
		t.Fatal("未签发不得替库")
	}
	copyMaterial(dstStore, "challenge.json", srcStore, "challenge.json")
	owner, e := srcStore.Acquire()
	must(e)
	if OfflineRecovery(src.dir, src.dbPath, "seal") == nil {
		t.Fatal("未排空不得封存")
	}
	must(owner.Close())
	must(OfflineRecovery(src.dir, src.dbPath, "seal"))
	if srcStore.CheckSource() == nil || OfflineRecovery(src.dir, src.dbPath, "seal") == nil {
		t.Fatal("封存后不得重开或换目标")
	}
	copyMaterial(srcStore, "sealed.json", dstStore, "transfer.json")
	must(restore())
	ticket, e := dstStore.Active()
	must(e)
	db, e := persistence.Open(dst.dbPath)
	must(e)
	defer db.Close()
	svc := NewSecurityIncidentService(repository.NewSecurityAuthFactorRepo(db), nil)
	svc.SetRecoveryStore(dstStore)
	isolated, e := svc.RecoveryIsolated(ctx)
	must(e)
	if !isolated {
		t.Fatal("导入后必须隔离")
	}
	if svc.ReportRestoreCheckpoint(ctx, ticket.RestoreID, "verified", ticket.Watermark+1) == nil {
		t.Fatal("禁止超前水位")
	}
	must(svc.ReportRestoreCheckpoint(ctx, ticket.RestoreID, "verified", ticket.Watermark))
	_, e = db.Exec("UPDATE security_state_watermark SET version=version+1")
	must(e)
	if svc.ConfirmRestore(ctx, ticket.RestoreID) == nil {
		t.Fatal("新限制必须使本次解闸失效")
	}
	_, e = db.Exec("UPDATE security_state_watermark SET version=version-1")
	must(e)
	must(svc.ConfirmRestore(ctx, ticket.RestoreID))
	if svc.ConfirmRestore(ctx, ticket.RestoreID) == nil {
		t.Fatal("重复确认")
	}
	copyMaterial(srcStore, "challenge.json", dstStore, "challenge.json")
	copyMaterial(srcStore, "sealed.json", dstStore, "transfer.json")
	if _, e = dstStore.Verify(ticket.RestoreID, ticket.Epoch, ticket.Watermark); e == nil {
		t.Fatal("库外已消费授权不得重放")
	}
	g, e := svc.RecoveryGateStatus(ctx)
	must(e)
	if dstStore.CheckEpoch(ticket.Epoch) == nil {
		t.Fatal("旧库时代不应获准启动")
	}
	must(dstStore.CheckEpoch(ticket.Epoch + 1))
	if g.State != "normal" || g.SecurityEpoch != ticket.Epoch+1 {
		t.Fatal("未推进时代")
	}
}
