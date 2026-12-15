package repository_test

import (
	"context"
	"fmt"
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
// created_unix 必须显式给出：卡死超时判定以它为锚，缺省 0 会让所有行立刻超龄。
func insertCandidate(t *testing.T, db *persistence.DB, state, bootID, objectKey string, createdUnix, expiresUnix int64) string {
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
	opID := uuid.NewString()
	_, err := db.ExecContext(context.Background(), `INSERT INTO private_admission_candidate
		(operation_id,object_key,boot_id,repository_id,actor_user_id,session_id,auth_method,account_epoch,
		 origin_request_id,client_ip,proxy_trust,source_trust_version,canonical_path,content_type,state,
		 expires_unix,created_unix,manifest_version,manifest_digest,blob_hash,size_bytes,staged_event_id,published_asset_id)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		opID, objectKey, bootID, 4, 1, "session-1", "password", 1,
		"", "127.0.0.1", "direct", "1", "io/example/a.jar", "application/java-archive", state,
		expiresUnix, createdUnix, manifestVersion, manifestDigest, blobHash, sizeBytes, stagedEventID, publishedAssetID)
	if err != nil {
		t.Fatalf("插入候选：%v", err)
	}
	return opID
}

func countTable(t *testing.T, db *persistence.DB, table string) int {
	t.Helper()
	var n int
	if err := db.GetContext(context.Background(), &n, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, table)); err != nil {
		t.Fatalf("计数 %s：%v", table, err)
	}
	return n
}

// candidateState 读取候选状态机投影，验证回收推进状态而非删行。
func candidateState(t *testing.T, db *persistence.DB, operationID string) (state, errorCode string, targetVersion int64) {
	t.Helper()
	if err := db.QueryRowContext(context.Background(),
		`SELECT state, error_code, target_version FROM private_admission_candidate WHERE operation_id=?`,
		operationID).Scan(&state, &errorCode, &targetVersion); err != nil {
		t.Fatalf("读取候选 %s：%v", operationID, err)
	}
	return state, errorCode, targetVersion
}

// TestSelectStaleReceivingTx 钉住「不可能再完成接收」的选取判据：
// 旧 boot 的接收行与同 boot 超龄行必中；本 boot 未超龄的接收行、
// 以及任何非 receiving 状态都必须留下——已封存候选的收敛由寿命负责，
// 不经运维超时提前判死。
func TestSelectStaleReceivingTx(t *testing.T) {
	t.Parallel()
	db := openAdmissionTestDB(t)
	candidates := repository.NewAdmissionCandidateRepo(db)
	now := time.Now().Unix()
	stuckBefore := now - 3600

	// 必中：旧 boot 的接收中记录（不逾期、未超龄，只靠 boot 不符）。
	staleOldBoot := strings.Repeat("1", 32)
	insertCandidate(t, db, "receiving", "old-boot", staleOldBoot, now-60, now+3600)
	// 必中：本 boot 登记超龄的接收中记录（请求中断留下的卡死行）。
	stuckReceiving := strings.Repeat("2", 32)
	insertCandidate(t, db, "receiving", "cur-boot", stuckReceiving, now-3700, now+3600)
	// 必留：本 boot 正常接收中（未过期、未超龄）。
	liveReceiving := strings.Repeat("3", 32)
	insertCandidate(t, db, "receiving", "cur-boot", liveReceiving, now-60, now+3600)
	// 必留：已封存/待审候选，即使超龄也不由接收判据处理。
	staleStaged := strings.Repeat("4", 32)
	insertCandidate(t, db, "staged", "old-boot", staleStaged, now-3700, now+3600)
	staleReview := strings.Repeat("5", 32)
	insertCandidate(t, db, "awaiting_review", "cur-boot", staleReview, now-3700, now+3600)
	// 必留：终态行不参与接收回收。
	published := strings.Repeat("6", 32)
	insertCandidate(t, db, "published", "old-boot", published, now-7200, now-1)

	var rows []repository.AdmissionCandidateRow
	err := candidates.Read(context.Background(), func(tx *sqlx.Tx) error {
		var selErr error
		rows, selErr = candidates.SelectStaleReceivingTx(context.Background(), tx, "cur-boot", stuckBefore)
		return selErr
	})
	if err != nil {
		t.Fatalf("选取：%v", err)
	}
	got := map[string]bool{}
	for _, row := range rows {
		got[row.ObjectKey] = true
	}
	for _, want := range []string{staleOldBoot, stuckReceiving} {
		if !got[want] {
			t.Fatalf("应选中的键 %s 未中；实际 %v", want, got)
		}
	}
	for _, keep := range []string{liveReceiving, staleStaged, staleReview, published} {
		if got[keep] {
			t.Fatalf("不应选中的键 %s 被选中", keep)
		}
	}
	if len(rows) != 2 {
		t.Fatalf("选中条数 = %d，期望 2；实际 %v", len(rows), got)
	}
}

// TestSelectExpiredPendingTx 钉住寿命判定只覆盖未完成态：
// 过期三态一律选中；未过期行与终态行无论多老都不被选中——
// 终态行已收敛，重选只会让回收器每轮重扫历史。
func TestSelectExpiredPendingTx(t *testing.T) {
	t.Parallel()
	db := openAdmissionTestDB(t)
	candidates := repository.NewAdmissionCandidateRepo(db)
	now := time.Now().Unix()

	expiredKeys := []string{
		strings.Repeat("a", 32),
		strings.Repeat("b", 32),
		strings.Repeat("c", 32),
	}
	insertCandidate(t, db, "receiving", "old-boot", expiredKeys[0], now-7200, now-1)
	insertCandidate(t, db, "staged", "cur-boot", expiredKeys[1], now-7200, now-1)
	insertCandidate(t, db, "awaiting_review", "cur-boot", expiredKeys[2], now-7200, now-1)
	// 必留：仍在寿命内的未完成候选。
	liveKey := strings.Repeat("d", 32)
	insertCandidate(t, db, "awaiting_review", "cur-boot", liveKey, now-60, now+3600)
	// 必留：已过寿命的终态行不重复回收。
	publishedKey := strings.Repeat("e", 32)
	insertCandidate(t, db, "published", "cur-boot", publishedKey, now-7200, now-1)
	rejectedKey := strings.Repeat("f", 32)
	insertCandidate(t, db, "rejected", "cur-boot", rejectedKey, now-7200, now-1)

	var rows []repository.AdmissionCandidateRow
	err := candidates.Read(context.Background(), func(tx *sqlx.Tx) error {
		var selErr error
		rows, selErr = candidates.SelectExpiredPendingTx(context.Background(), tx, now)
		return selErr
	})
	if err != nil {
		t.Fatalf("选取：%v", err)
	}
	got := map[string]bool{}
	for _, row := range rows {
		got[row.ObjectKey] = true
	}
	for _, want := range expiredKeys {
		if !got[want] {
			t.Fatalf("应选中的键 %s 未中；实际 %v", want, got)
		}
	}
	for _, keep := range []string{liveKey, publishedKey, rejectedKey} {
		if got[keep] {
			t.Fatalf("不应选中的键 %s 被选中", keep)
		}
	}
	if len(rows) != len(expiredKeys) {
		t.Fatalf("选中条数 = %d，期望 %d；实际 %v", len(rows), len(expiredKeys), got)
	}
}

// TestTransitionCandidatesTxKeepsTerminal 钉住推进的状态机栅栏：
// 同一行可能已被 Status 的惰性核验推进，回收器不得覆盖终态或回退状态；
// 命中未完成态时递增 targetVersion（规格要求每次状态变化递增）。
func TestTransitionCandidatesTxKeepsTerminal(t *testing.T) {
	t.Parallel()
	db := openAdmissionTestDB(t)
	candidates := repository.NewAdmissionCandidateRepo(db)
	now := time.Now().Unix()

	receivingOp := insertCandidate(t, db, "receiving", "old-boot", strings.Repeat("1", 32), now-60, now+3600)
	alreadyOp := insertCandidate(t, db, "rejected", "old-boot", strings.Repeat("2", 32), now-60, now+3600)

	var updated int
	err := candidates.Write(context.Background(), func(tx *sqlx.Tx) error {
		var transErr error
		updated, transErr = candidates.TransitionCandidatesTx(context.Background(), tx,
			[]string{receivingOp, alreadyOp}, "rejected", "")
		return transErr
	}, func(commit func() error) error { return commit() })
	if err != nil {
		t.Fatalf("推进：%v", err)
	}
	if updated != 1 {
		t.Fatalf("实际改动条数 = %d，期望 1（终态行不得重复推进）", updated)
	}
	if state, code, version := candidateState(t, db, receivingOp); state != "rejected" || code != "" || version != 2 {
		t.Fatalf("未完成态应推进为 rejected：state=%q code=%q version=%d", state, code, version)
	}
	// 已是终态的行必须原样保留：重复推进会伪造状态变化历史。
	if state, _, version := candidateState(t, db, alreadyOp); state != "rejected" || version != 1 {
		t.Fatalf("终态行不得被再次推进：state=%q version=%d", state, version)
	}
	// 推进不删行：候选是登记历史。
	if n := countTable(t, db, "private_admission_candidate"); n != 2 {
		t.Fatalf("候选行数 = %d，期望 2（推进不删行）", n)
	}
}

// TestTerminalSweepSelection 钉住终态字节清扫的选取与标记闭环：
// published/rejected/expired 三种终态都入选——终态内容已无任何推进方，
// 只进不出会把磁盘喂给攻击者；未完成态（awaiting_review 等）绝不入选；
// 活跃保全命中的终态行被豁免；标记后不再出现，避免每轮重扫全部历史行。
func TestTerminalSweepSelection(t *testing.T) {
	t.Parallel()
	db := openAdmissionTestDB(t)
	candidates := repository.NewAdmissionCandidateRepo(db)
	now := time.Now().Unix()

	pubKey := strings.Repeat("c", 32)
	pubOp := insertCandidate(t, db, "published", "cur-boot", pubKey, now-100, now+3600)
	rejKey := strings.Repeat("d", 32)
	rejOp := insertCandidate(t, db, "rejected", "cur-boot", rejKey, now-100, now+3600)
	expKey := strings.Repeat("e", 32)
	expOp := insertCandidate(t, db, "expired", "cur-boot", expKey, now-100, now+3600)
	// 未完成态即使行龄很长也不参与清扫：它仍可能推进。
	insertCandidate(t, db, "awaiting_review", "cur-boot", strings.Repeat("f", 32), now-100, now+3600)

	var rows []repository.AdmissionCandidateRow
	err := candidates.Read(context.Background(), func(tx *sqlx.Tx) error {
		var selErr error
		rows, selErr = candidates.SelectUnsweptTerminalKeysTx(context.Background(), tx)
		return selErr
	})
	if err != nil {
		t.Fatalf("选取终态：%v", err)
	}
	got := make(map[string]bool, len(rows))
	for _, row := range rows {
		got[row.ObjectKey] = true
	}
	for _, key := range []string{pubKey, rejKey, expKey} {
		if !got[key] {
			t.Fatalf("终态行 %s 应入选清扫，实际 %v", key, rows)
		}
	}
	if len(rows) != 3 {
		t.Fatalf("未完成态不得入选，期望 3 行，实际 %v", rows)
	}

	// 标记后必须从后续选取中消失。
	err = candidates.Write(context.Background(), func(tx *sqlx.Tx) error {
		return candidates.MarkBytesSweptTx(context.Background(), tx, []string{pubOp, rejOp, expOp})
	}, func(commit func() error) error { return commit() })
	if err != nil {
		t.Fatalf("标记：%v", err)
	}
	rows = nil
	err = candidates.Read(context.Background(), func(tx *sqlx.Tx) error {
		var selErr error
		rows, selErr = candidates.SelectUnsweptTerminalKeysTx(context.Background(), tx)
		return selErr
	})
	if err != nil {
		t.Fatalf("再次选取：%v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("标记后不应再有待清扫行，实际 %v", rows)
	}

	// 行本身保留作登记历史——标记只动 bytes_swept，不删行。
	if n := countTable(t, db, "private_admission_candidate"); n != 4 {
		t.Fatalf("候选行数 = %d，期望 4（终态与未完成行均保留）", n)
	}
}

// 大量历史记录不能拖住首个上传，生效中的保全也不能纳入清扫。
func TestAdmissionSweepBatchAndHolds(t *testing.T) {
	t.Parallel()
	db := openAdmissionTestDB(t)
	r := repository.NewAdmissionCandidateRepo(db)
	now := time.Now().Unix()
	uid, err := repository.NewUserRepo(db).Create("hold-owner", "hash", "user")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO security_action(action_id,action_type,state,actor_user_id,reason,action_digest,idempotency_key,expires_at,created_at)
		VALUES ('hold','hold_evidence','applied',?,'保全测试','digest','once',?,?)`, uid, now+60, now); err != nil {
		t.Fatal(err)
	}
	for i, prefix := range []string{"", "sha256:"} {
		key := fmt.Sprintf("%08x%024x", i, i)
		op := insertCandidate(t, db, "published", "previous", key, now-60, now+3600)
		digest := strings.Repeat(fmt.Sprint(i+1), 64)
		if _, err := db.Exec(`UPDATE private_admission_candidate SET blob_hash=? WHERE operation_id=?`, digest, op); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO evidence_hold(hold_id,object_id,digest,action_id,created_at) VALUES (?,?,?,'hold',?)`, key, op, prefix+digest, now); err != nil {
			t.Fatal(err)
		}
	}
	const count = 260
	for i := 2; i < count+2; i++ {
		insertCandidate(t, db, "published", "previous", fmt.Sprintf("%08x%024x", i, i), now-60, now+3600)
	}
	pass := func(want int) {
		t.Helper()
		err := r.Write(t.Context(), func(tx *sqlx.Tx) error {
			rows, err := r.SelectUnsweptTerminalKeysTx(t.Context(), tx)
			if err != nil {
				return err
			}
			if len(rows) != want {
				return fmt.Errorf("本轮应选 %d 条，实际 %d", want, len(rows))
			}
			var ids []string
			for _, row := range rows {
				ids = append(ids, row.OperationID)
			}
			return r.MarkBytesSweptTx(t.Context(), tx, ids)
		}, func(commit func() error) error { return commit() })
		if err != nil {
			t.Fatal(err)
		}
	}
	pass(256)
	pass(count - 256)
	pass(0)
	if _, err := db.Exec(`UPDATE evidence_hold SET state='released'`); err != nil {
		t.Fatal(err)
	}
	pass(2)
}
