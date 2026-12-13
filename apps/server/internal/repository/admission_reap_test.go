package repository_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// openAdmissionTestDB 建库并跑完全部迁移（复用本包既有范式）。
func openAdmissionTestDB(t *testing.T) *persistence.DB {
	t.Helper()
	db, err := persistence.Open(filepath.Join(t.TempDir(), "admission.db"))
	if err != nil {
		t.Fatalf("打开数据库：%v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("迁移：%v", err)
	}
	return db
}

// insertCandidate 直接落一行候选，绕开接收管线只为覆盖回收判定。
// 需满足表上的 CHECK：staged/awaiting_review/published 必须有 staged_event_id，
// 且清单四件套（版本/摘要/blob/字节）要么全空要么全有；published 还需资产号。
func insertCandidate(t *testing.T, db *persistence.DB, state, bootID, objectKey string, expiresUnix int64) {
	t.Helper()
	var manifestVersion, sizeBytes, publishedAssetID any
	var manifestDigest, blobHash, stagedEventID any
	if state != "receiving" {
		manifestVersion = 1
		sizeBytes = int64(1024)
		manifestDigest = "sha256:" + strings.Repeat("0", 64)
		blobHash = strings.Repeat("0", 64)
		stagedEventID = "evt-" + objectKey[:8]
	}
	if state == "published" {
		publishedAssetID = int64(1)
	}
	_, err := db.ExecContext(context.Background(), `INSERT INTO private_admission_candidate
		(operation_id,object_key,boot_id,repository_id,actor_user_id,session_id,auth_method,account_epoch,
		 origin_request_id,client_ip,proxy_trust,source_trust_version,canonical_path,content_type,state,
		 expires_unix,manifest_version,manifest_digest,blob_hash,size_bytes,staged_event_id,published_asset_id)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		uuid.NewString(), objectKey, bootID, 4, 1, "session-1", "password", 1,
		"", "127.0.0.1", "direct", "1", "io/example/a.jar", "application/java-archive", state,
		expiresUnix, manifestVersion, manifestDigest, blobHash, sizeBytes, stagedEventID, publishedAssetID)
	if err != nil {
		t.Fatalf("插入候选：%v", err)
	}
}

// TestReapStalePendingTx 钉住回收判定：只有「不可能再完成」的记录被清理。
//
// 这些僵尸记录会计入 SumPendingTx 的条数配额，却永远等不到完成——旧 boot 的
// receiving 没有进程会再写入，过期候选已超出登记寿命。不回收则配额被占死，
// 后续发布一律 413 admission_limit（线上事故即此形态）。
func TestReapStalePendingTx(t *testing.T) {
	t.Parallel()
	db := openAdmissionTestDB(t)
	candidates := repository.NewAdmissionCandidateRepo(db)
	now := time.Now().Unix()

	// 回收：旧 boot 遗留的接收中记录。
	staleOldBoot := strings.Repeat("1", 32)
	insertCandidate(t, db, "receiving", "old-boot", staleOldBoot, now+3600)
	// 回收：恰好到期的已封存候选。
	staleStaged := strings.Repeat("2", 32)
	insertCandidate(t, db, "staged", "cur-boot", staleStaged, now)
	// 回收：已过寿命的待审候选。
	staleReview := strings.Repeat("3", 32)
	insertCandidate(t, db, "awaiting_review", "cur-boot", staleReview, now-1)
	// 必留：本次启动仍在接收。
	liveReceiving := strings.Repeat("4", 32)
	insertCandidate(t, db, "receiving", "cur-boot", liveReceiving, now+3600)
	// 必留：未过期的待审候选。
	liveReview := strings.Repeat("5", 32)
	insertCandidate(t, db, "awaiting_review", "cur-boot", liveReview, now+3600)
	// 必留：published 是终态，不参与回收（且不计入配额）。
	published := strings.Repeat("6", 32)
	insertCandidate(t, db, "published", "old-boot", published, now-1)

	var keys []string
	err := candidates.Write(context.Background(), func(tx *sqlx.Tx) error {
		var reapErr error
		keys, reapErr = candidates.ReapStalePendingTx(context.Background(), tx, "cur-boot", now)
		return reapErr
	}, func(commit func() error) error { return commit() })
	if err != nil {
		t.Fatalf("回收：%v", err)
	}

	if len(keys) != 3 {
		t.Fatalf("清理条数 = %d，期望 3；实际键 %v", len(keys), keys)
	}
	got := map[string]bool{}
	for _, k := range keys {
		got[k] = true
	}
	for _, want := range []string{staleOldBoot, staleStaged, staleReview} {
		if !got[want] {
			t.Fatalf("未返回应清理的键 %s；实际 %v", want, keys)
		}
	}

	// 操作号要保留；只有过期或中断的候选转为终态，其他状态不变。
	for key, state := range map[string]string{staleOldBoot: "rejected", staleStaged: "expired", staleReview: "expired"} {
		var got string
		if err := db.Get(&got, "SELECT state FROM private_admission_candidate WHERE object_key=?", key); err != nil || got != state {
			t.Fatalf("候选终态 = %s，期望 %s：%v", got, state, err)
		}
	}
	var remaining []string
	if err := db.SelectContext(context.Background(), &remaining,
		`SELECT object_key FROM private_admission_candidate WHERE state NOT IN ('rejected','expired') ORDER BY object_key`); err != nil {
		t.Fatalf("查询剩余：%v", err)
	}
	if len(remaining) != 3 {
		t.Fatalf("剩余条数 = %d，期望 3；实际 %v", len(remaining), remaining)
	}
	for _, keep := range []string{liveReceiving, liveReview, published} {
		found := false
		for _, r := range remaining {
			if r == keep {
				found = true
			}
		}
		if !found {
			t.Fatalf("误删了应保留的记录 %s；实际剩余 %v", keep, remaining)
		}
	}
}

// TestReapStalePendingTxNoop 确认没有僵尸时不做删除、返回空。
func TestReapStalePendingTxNoop(t *testing.T) {
	t.Parallel()
	db := openAdmissionTestDB(t)
	candidates := repository.NewAdmissionCandidateRepo(db)
	now := time.Now().Unix()

	insertCandidate(t, db, "receiving", "cur-boot", strings.Repeat("a", 32), now+3600)
	insertCandidate(t, db, "staged", "cur-boot", strings.Repeat("b", 32), now+3600)

	var keys []string
	err := candidates.Write(context.Background(), func(tx *sqlx.Tx) error {
		var reapErr error
		keys, reapErr = candidates.ReapStalePendingTx(context.Background(), tx, "cur-boot", now)
		return reapErr
	}, func(commit func() error) error { return commit() })
	if err != nil {
		t.Fatalf("回收：%v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("无僵尸时应清理 0 条，实际 %d：%v", len(keys), keys)
	}

	var count int
	if err := db.GetContext(context.Background(), &count, `SELECT COUNT(*) FROM private_admission_candidate`); err != nil {
		t.Fatalf("计数：%v", err)
	}
	if count != 2 {
		t.Fatalf("剩余条数 = %d，期望 2", count)
	}
}
