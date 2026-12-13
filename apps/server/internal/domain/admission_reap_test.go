package domain

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/blobstore"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

func newAdmissionFixture(t *testing.T) (*persistence.DB, *AdmissionService, context.Context, *auth.Principal, int64) {
	t.Helper()
	db := mutationTestDB(t)
	users, repos := repository.NewUserRepo(db), repository.NewRepoRepo(db)
	uid, err := users.Create("admission-user", "test-hash", "admin")
	if err != nil {
		t.Fatal(err)
	}
	id, err := repos.Create("raw", "raw", "hosted", "private", "")
	if err != nil {
		t.Fatal(err)
	}
	service := NewAdmissionService(db, blobstore.NewStore(t.TempDir()), users, repos, NewFreezeController(nil))
	ctx := securityAuditDirect(netip.MustParseAddr("192.0.2.1"))
	principal := &auth.Principal{UserID: uid, AccountEpoch: 1, Protocol: true, AuthSource: auth.AuthSourceBasic}
	return db, service, ctx, principal, id
}

// 走接收入口而非只检查错误文案：配额为一时，恰好允许一个候选，第二次拒绝不再占位。
func TestAdmissionPendingCountBoundary(t *testing.T) {
	for _, tc := range []struct {
		scope       string
		repo, total int64
	}{{"repo", 1, 2}, {"total", 2, 1}} {
		t.Run(tc.scope, func(t *testing.T) {
			db, s, ctx, p, id := newAdmissionFixture(t)
			s.SetPendingCountLimits(tc.repo, tc.total)
			if _, err := s.IntakeCandidate(ctx, p, id, "first.txt", "", strings.NewReader("a")); err != nil {
				t.Fatalf("边界内的首条候选被拒绝：%v", err)
			}
			_, err := s.IntakeCandidate(ctx, p, id, "second.txt", "", strings.NewReader("b"))
			var detail *AdmissionLimitError
			if !errors.Is(err, ErrAdmissionLimit) || !errors.As(err, &detail) || detail.Scope != tc.scope ||
				!detail.IsCount || detail.Current != 1 || detail.Limit != 1 {
				t.Fatalf("未返回准确的条数配额：%v", err)
			}
			var count int
			if err := db.Get(&count, "SELECT COUNT(*) FROM private_admission_candidate WHERE state='receiving'"); err != nil || count != 0 {
				t.Fatalf("拒绝后仍有 %d 条接收记录：%v", count, err)
			}
		})
	}
}

func TestAdmissionCanceledReceiveReleasesReservation(t *testing.T) {
	_, s, ctx, p, id := newAdmissionFixture(t)
	s.SetPendingCountLimits(1, 1)
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	status, err := s.Prepare(canceled, p, id, "aborted.txt", "", strings.NewReader("a"), func(string) { cancel() })
	if !errors.Is(err, context.Canceled) || status.OperationID == "" {
		t.Fatalf("未在登记后中断：%+v，%v", status, err)
	}
	if _, err := s.IntakeCandidate(ctx, p, id, "retry.txt", "", strings.NewReader("b")); err != nil {
		t.Fatalf("中断后未释放配额：%v", err)
	}
	if got, err := s.Status(ctx, p, status.OperationID); err != nil || got.State != "rejected" {
		t.Fatalf("原操作不可追踪：%+v，%v", got, err)
	}
}

// 字节占用要到封存时才确定；此时拒绝不能保留接收占位，也不能抹掉错误维度。
func TestAdmissionByteLimitReleasesReservation(t *testing.T) {
	db, s, ctx, p, id := newAdmissionFixture(t)
	first, err := s.IntakeCandidate(ctx, p, id, "first.txt", "", strings.NewReader("a"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE private_admission_candidate SET size_bytes=? WHERE operation_id=?", admissionMaxRepoPendingBytes, first.OperationID); err != nil {
		t.Fatal(err)
	}
	status, err := s.Prepare(ctx, p, id, "second.txt", "", strings.NewReader("b"), nil)
	var detail *AdmissionLimitError
	if !errors.As(err, &detail) || detail.Dimension != "bytes" || detail.Scope != "repo" || detail.Current != admissionMaxRepoPendingBytes {
		t.Fatalf("字节超限明细丢失：%v", err)
	}
	var row repository.AdmissionCandidateRow
	if err := db.Get(&row, "SELECT * FROM private_admission_candidate WHERE operation_id=?", status.OperationID); err != nil || row.State != "rejected" {
		t.Fatalf("字节超限后未释放接收占位：%s，%v", row.State, err)
	}
	if r, _, err := s.blobs.OpenRegisteredPrivateCandidate(ctx, row.ObjectKey); err == nil {
		_ = r.Close()
		t.Fatal("超额对象未释放")
	}
}

// 真实待审候选已有扫描任务及事实，不能像无关联的测试行一样直接删除。
func TestAdmissionReapScannedCandidate(t *testing.T) {
	db, s, ctx, p, id := newAdmissionFixture(t)
	row, err := s.IntakeCandidate(ctx, p, id, "scanned.txt", "", strings.NewReader("a"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE private_admission_candidate SET expires_unix=? WHERE operation_id=?", time.Now().Unix()-1, row.OperationID); err != nil {
		t.Fatal(err)
	}
	s.lastReapUnix.Store(0)
	if n, err := s.ReapStale(ctx); err != nil || n != 1 {
		t.Fatalf("回收带扫描任务的候选失败：%d，%v", n, err)
	}
	if got, err := s.Status(ctx, p, row.OperationID); err != nil || got.State != "expired" {
		t.Fatalf("过期后无法查询原操作：%+v，%v", got, err)
	}
	var facts int
	if err := db.Get(&facts, "SELECT COUNT(*) FROM admission_scan_fact JOIN admission_scan_job USING (job_id) WHERE operation_id=?", row.OperationID); err != nil || facts != 1 {
		t.Fatalf("扫描事实未保留：%d，%v", facts, err)
	}
	if err := s.blobs.VerifyRegisteredPrivateCandidate(ctx, row.ObjectKey, *row.BlobHash, *row.SizeBytes); !errors.Is(err, blobstore.ErrPrivateCandidateIntegrity) {
		t.Fatalf("过期对象未释放：%v", err)
	}
}

func TestAdmissionReapRetriesFileRemoval(t *testing.T) {
	db, s, ctx, p, id := newAdmissionFixture(t)
	row, err := s.IntakeCandidate(ctx, p, id, "retry.txt", "", strings.NewReader("a"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE private_admission_candidate SET expires_unix=0 WHERE operation_id=?", row.OperationID); err != nil {
		t.Fatal(err)
	}
	// 模拟文件卷暂不可用。配额仍应释放，下一轮即使没有新到期候选也应重试清理。
	blocked := t.TempDir()
	if err := os.WriteFile(filepath.Join(blocked, "tmp"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	store := s.blobs
	s.blobs = blobstore.NewStore(blocked)
	s.lastReapUnix.Store(0)
	if n, err := s.ReapStale(ctx); n != 1 || err == nil {
		t.Fatalf("回收未正确区分配额释放和字节删除失败：%d，%v", n, err)
	}
	s.blobs = store
	s.lastReapUnix.Store(0)
	if n, err := s.ReapStale(ctx); n != 0 || err != nil {
		t.Fatalf("重试时不应重复计数：%d，%v", n, err)
	}
	if err := store.VerifyRegisteredPrivateCandidate(ctx, row.ObjectKey, *row.BlobHash, *row.SizeBytes); !errors.Is(err, blobstore.ErrPrivateCandidateIntegrity) {
		t.Fatalf("重试后未清理对象：%v", err)
	}
}
