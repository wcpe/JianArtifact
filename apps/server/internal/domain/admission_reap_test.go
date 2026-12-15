package domain

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/wcpe/jianartifact/apps/server/internal/blobstore"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// newAdmissionReapHarness 装配可回收的最小准入服务：真实 SQLite（全量迁移）、
// 真实 blobstore（临时目录）、空冻结控制器。回收路径不触碰用户/仓库仓储，
// 但构造签名要求传入，这里给真实实例而不是 nil——防止将来有人在回收路径
// 加依赖时测试静默绕过。
func newAdmissionReapHarness(t *testing.T) (*AdmissionService, *persistence.DB, *blobstore.Store) {
	t.Helper()
	db, err := persistence.Open(migratedTestDBPath(t, t.TempDir(), "reap.db"))
	if err != nil {
		t.Fatalf("打开数据库：%v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	blobs := blobstore.NewStore(t.TempDir())
	svc := NewAdmissionService(db, blobs, repository.NewUserRepo(db), repository.NewRepoRepo(db), NewFreezeController(nil))
	return svc, db, blobs
}

// insertReapCandidate 直接落一行候选，绕开接收管线只为覆盖回收判定。
// 约束同仓储层测试：非 receiving 需清单四件套与 staged_event_id，published 需资产号；
// created_unix 必须显式给——缺省 0 会让所有行立刻超龄，测不出「未超龄必留」。
func insertReapCandidate(t *testing.T, db *persistence.DB, state, bootID, objectKey string, createdUnix, expiresUnix int64) string {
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

// stageReapBytes 在私有暂存区落一份真实字节，验证回收对磁盘的影响。
func stageReapBytes(t *testing.T, blobs *blobstore.Store, key string) {
	t.Helper()
	if _, err := blobs.StageRegisteredPrivateCandidate(context.Background(), key, strings.NewReader("reap test payload"), 1<<20); err != nil {
		t.Fatalf("暂存字节：%v", err)
	}
}

// privateCandidateReadable 以公开 API 探测字节是否还在——回收断言不看内部目录结构。
func privateCandidateReadable(blobs *blobstore.Store, key string) bool {
	rc, _, err := blobs.OpenRegisteredPrivateCandidate(context.Background(), key)
	if err != nil {
		return false
	}
	_ = rc.Close()
	return true
}

// candidateState 读取候选当前状态与失败码，验证回收推进了状态机而非删除行。
func candidateState(t *testing.T, db *persistence.DB, operationID string) (state, errorCode string, targetVersion int64) {
	t.Helper()
	if err := db.QueryRowContext(context.Background(),
		`SELECT state, error_code, target_version FROM private_admission_candidate WHERE operation_id=?`,
		operationID).Scan(&state, &errorCode, &targetVersion); err != nil {
		t.Fatalf("读取候选 %s：%v", operationID, err)
	}
	return state, errorCode, targetVersion
}

// TestReapStaleCrossBootReceivingRejected 钉住跨重启残留接收行的回收语义：
// 旧进程退出后无人能再封存它，必须推进到 rejected 归还条数配额；
// 行本身是登记历史，不得删除——原发起人重启后仍要能按原操作号查询，
// 「查不到」会让上传方无法解释自己的字节去了哪里。
// 接收中断从未封存，error_code 必须留空：它既不是完整性失败也不是人工驳回。
// 中断接收的残留是未封存的残缺字节，没有任何事实与保全可依附，
// 同轮回收即归还磁盘——只进不出会把磁盘喂给反复投递垃圾的攻击者。
func TestReapStaleCrossBootReceivingRejected(t *testing.T) {
	t.Parallel()
	svc, db, blobs := newAdmissionReapHarness(t)
	now := time.Now().Unix()

	key := strings.Repeat("1", 32)
	opID := insertReapCandidate(t, db, "receiving", "old-boot", key, now-60, now+3600)
	stageReapBytes(t, blobs, key)

	reaped, err := svc.ReapStale(context.Background())
	if err != nil {
		t.Fatalf("回收：%v", err)
	}
	if reaped != 1 {
		t.Fatalf("回收条数 = %d，期望 1", reaped)
	}
	state, code, version := candidateState(t, db, opID)
	if state != "rejected" || code != "" || version != 2 {
		t.Fatalf("跨重启残留接收行应转为 rejected（空失败码、版本递增）：state=%q code=%q version=%d", state, code, version)
	}
	// 行保留作登记历史，但残缺字节当轮归还。
	if n := countReapTable(t, db, "private_admission_candidate"); n != 1 {
		t.Fatalf("候选行应保留作登记历史，实际剩余 %d", n)
	}
	if privateCandidateReadable(blobs, key) {
		t.Fatal("中断接收的残缺字节必须归还，不得永久占用磁盘")
	}
}

// TestReapStaleActiveReceivingExempt 钉住活跃接收豁免：本 boot 仍在流式接收的
// 行即使恰好满足超龄字面条件（超大文件慢速上传）也绝不能被推进；
// 一旦接收结束（离开活跃表），同一行必须能被正常回收。
func TestReapStaleActiveReceivingExempt(t *testing.T) {
	t.Parallel()
	svc, db, blobs := newAdmissionReapHarness(t)
	now := time.Now().Unix()

	key := strings.Repeat("2", 32)
	opID := insertReapCandidate(t, db, "receiving", svc.bootID, key, now-3700, now+3600)
	stageReapBytes(t, blobs, key)

	// 模拟进行中的接收流：Prepare 在写库前先登记活跃表，收尾才摘除。
	svc.receiving.Store(opID, struct{}{})
	reaped, err := svc.ReapStale(context.Background())
	if err != nil {
		t.Fatalf("回收：%v", err)
	}
	if reaped != 0 {
		t.Fatalf("活跃接收中的行被误推进 %d 条", reaped)
	}
	if state, _, _ := candidateState(t, db, opID); state != "receiving" {
		t.Fatalf("活跃接收中的候选必须保持 receiving，实际 %q", state)
	}
	if !privateCandidateReadable(blobs, key) {
		t.Fatal("活跃接收中的字节必须保留")
	}

	// 接收结束（连接断开、请求返回），同一行立刻变得可收。
	svc.receiving.Delete(opID)
	svc.lastReapUnix.Store(0) // 测试节律，跳过 60 秒节流
	reaped, err = svc.ReapStale(context.Background())
	if err != nil {
		t.Fatalf("二次回收：%v", err)
	}
	if reaped != 1 {
		t.Fatalf("接收结束后回收条数 = %d，期望 1", reaped)
	}
	if state, _, _ := candidateState(t, db, opID); state != "rejected" {
		t.Fatalf("接收结束后应转为 rejected，实际 %q", state)
	}
	// 接收中断的残缺字节无任何推进方，同轮归还磁盘；行保留作登记历史。
	if privateCandidateReadable(blobs, key) {
		t.Fatal("接收结束后残缺字节必须归还，不得永久占用磁盘")
	}
}

// TestReapStaleExpiredPendingExpired 钉住寿命到期的收敛方向：
// 已过 expires_unix 的未完成候选转为 expired（而非删除），配额归还且状态可查；
// 封存过的字节在同轮清扫归还——扫描事实与登记历史就是它们的全部证据，
// 字节本身不再承载任何待决语义。
func TestReapStaleExpiredPendingExpired(t *testing.T) {
	t.Parallel()
	svc, db, blobs := newAdmissionReapHarness(t)
	now := time.Now().Unix()

	stagedKey := strings.Repeat("3", 32)
	stagedOp := insertReapCandidate(t, db, "staged", svc.bootID, stagedKey, now-7200, now-1)
	stageReapBytes(t, blobs, stagedKey)
	reviewKey := strings.Repeat("4", 32)
	reviewOp := insertReapCandidate(t, db, "awaiting_review", "old-boot", reviewKey, now-7200, now-1)
	stageReapBytes(t, blobs, reviewKey)

	reaped, err := svc.ReapStale(context.Background())
	if err != nil {
		t.Fatalf("回收：%v", err)
	}
	if reaped != 2 {
		t.Fatalf("回收条数 = %d，期望 2", reaped)
	}
	for _, op := range []string{stagedOp, reviewOp} {
		if state, code, _ := candidateState(t, db, op); state != "expired" || code != "" {
			t.Fatalf("到期候选应转为 expired（空失败码）：state=%q code=%q", state, code)
		}
	}
	// 到期后字节归还，行与事实保留作登记历史。
	if n := countReapTable(t, db, "private_admission_candidate"); n != 2 {
		t.Fatalf("到期行应保留作登记历史，实际剩余 %d", n)
	}
	if privateCandidateReadable(blobs, stagedKey) || privateCandidateReadable(blobs, reviewKey) {
		t.Fatal("到期候选的字节必须归还，不得永久占用磁盘")
	}
}

// TestReapStalePublishedByteSweep 钉住终态字节清扫闭环：
// published 行的私有副本与活动存储重复，rejected 行的内容已无推进方——
// 两者的字节都应归还，否则每发布或每拒一个制品就泄漏一份磁盘；
// 清扫后 bytes_swept 置位，后续轮次不再重复扫描——没有这道标记，
// 清扫成本随运行时间无界增长。行本身保留作登记历史。
func TestReapStalePublishedByteSweep(t *testing.T) {
	t.Parallel()
	svc, db, blobs := newAdmissionReapHarness(t)
	now := time.Now().Unix()

	pubKey := strings.Repeat("5", 32)
	insertReapCandidate(t, db, "published", svc.bootID, pubKey, now-100, now+3600)
	stageReapBytes(t, blobs, pubKey)
	rejKey := strings.Repeat("6", 32)
	insertReapCandidate(t, db, "rejected", svc.bootID, rejKey, now-100, now+3600)
	stageReapBytes(t, blobs, rejKey)

	reaped, err := svc.ReapStale(context.Background())
	if err != nil {
		t.Fatalf("回收：%v", err)
	}
	if reaped != 0 {
		t.Fatalf("字节清扫不推进状态，返回条数应为 0，实际 %d", reaped)
	}
	if n := countReapTable(t, db, "private_admission_candidate"); n != 2 {
		t.Fatalf("终态行应保留作登记历史，实际剩余 %d", n)
	}
	if privateCandidateReadable(blobs, pubKey) {
		t.Fatal("已发布候选的私有字节应被归还")
	}
	if privateCandidateReadable(blobs, rejKey) {
		t.Fatal("rejected 终态字节必须归还，不得只进不出")
	}
	var swept int
	if err := db.GetContext(context.Background(), &swept,
		`SELECT COUNT(*) FROM private_admission_candidate WHERE bytes_swept=1`); err != nil {
		t.Fatalf("查询标记：%v", err)
	}
	if swept != 2 {
		t.Fatalf("bytes_swept 标记 = %d，期望 2（两类终态行都已归还）", swept)
	}

	// 第二轮：已标记，不应再有任何动作也不报错——幂等收敛。
	svc.lastReapUnix.Store(0)
	if _, err := svc.ReapStale(context.Background()); err != nil {
		t.Fatalf("二轮回收：%v", err)
	}
	if n := countReapTable(t, db, "private_admission_candidate"); n != 2 {
		t.Fatalf("二轮后终态行仍应保留，实际 %d", n)
	}
}

// TestReapStaleEvidenceHoldProtected 钉住保全先赢的裁决边界：
// 摘要被活跃保全命中的终态候选，字节必须原样保留——保全不随状态撤销；
// 保全释放后，同一行在下一轮自然入选归还。
func TestReapStaleEvidenceHoldProtected(t *testing.T) {
	t.Parallel()
	svc, db, blobs := newAdmissionReapHarness(t)
	now := time.Now().Unix()

	key := strings.Repeat("7", 32)
	opID := insertReapCandidate(t, db, "rejected", svc.bootID, key, now-100, now+3600)
	stageReapBytes(t, blobs, key)
	digest := strings.Repeat("0", 64) // insertReapCandidate 的固定 blob_hash
	uid, err := repository.NewUserRepo(db).Create("hold-owner", "hash", "user")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO security_action(action_id,action_type,state,actor_user_id,reason,action_digest,idempotency_key,expires_at,created_at)
		VALUES ('hold','hold_evidence','applied',?,'保全测试','digest','once',?,?)`, uid, now+60, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO evidence_hold(hold_id,object_id,digest,action_id,created_at) VALUES (?,?,?,'hold',?)`,
		"eh-1", opID, "sha256:"+digest, now); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.ReapStale(context.Background()); err != nil {
		t.Fatalf("回收：%v", err)
	}
	if !privateCandidateReadable(blobs, key) {
		t.Fatal("活跃保全命中的字节不得被清扫")
	}
	var swept int
	if err := db.GetContext(context.Background(), &swept,
		`SELECT COUNT(*) FROM private_admission_candidate WHERE operation_id=? AND bytes_swept=1`, opID); err != nil {
		t.Fatalf("查询标记：%v", err)
	}
	if swept != 0 {
		t.Fatal("保全中的行不得标记 bytes_swept")
	}

	// 保全释放后，下一轮正常归还。
	if _, err := db.Exec(`UPDATE evidence_hold SET state='released'`); err != nil {
		t.Fatal(err)
	}
	svc.lastReapUnix.Store(0)
	if _, err := svc.ReapStale(context.Background()); err != nil {
		t.Fatalf("二轮回收：%v", err)
	}
	if privateCandidateReadable(blobs, key) {
		t.Fatal("保全释放后字节应归还")
	}
}

// TestReapStaleThrottle 钉住 60 秒节流：热路径上每次写入都可能触发回收，
// 没有节流每轮都是全表扫描加潜在外部 I/O。测试重置节流钟模拟时间流逝。
func TestReapStaleThrottle(t *testing.T) {
	t.Parallel()
	svc, db, _ := newAdmissionReapHarness(t)
	now := time.Now().Unix()

	insertReapCandidate(t, db, "receiving", "old-boot", strings.Repeat("7", 32), now-60, now+3600)

	reaped, err := svc.ReapStale(context.Background())
	if err != nil {
		t.Fatalf("首轮回收：%v", err)
	}
	if reaped != 1 {
		t.Fatalf("首轮回收条数 = %d，期望 1", reaped)
	}

	// 节流窗口内的第二轮必须空转——即使此刻插入了新的僵尸。
	insertReapCandidate(t, db, "receiving", "old-boot", strings.Repeat("8", 32), now-60, now+3600)
	reaped, err = svc.ReapStale(context.Background())
	if err != nil {
		t.Fatalf("二轮回收：%v", err)
	}
	if reaped != 0 {
		t.Fatalf("节流窗口内不应回收，reaped=%d", reaped)
	}
	var pending int
	if err := db.GetContext(context.Background(), &pending,
		`SELECT COUNT(*) FROM private_admission_candidate WHERE state='receiving'`); err != nil {
		t.Fatalf("统计未处理：%v", err)
	}
	if pending != 1 {
		t.Fatalf("节流窗口内应留下 1 条未推进行，实际 %d", pending)
	}

	// 窗口过后（测试重置节流钟）新一轮正常回收。
	svc.lastReapUnix.Store(0)
	reaped, err = svc.ReapStale(context.Background())
	if err != nil {
		t.Fatalf("三轮回收：%v", err)
	}
	if reaped != 1 {
		t.Fatalf("窗口后回收条数 = %d，期望 1", reaped)
	}
}

// countReapTable 统计表内行数，验证回收「不删行」的边界。
func countReapTable(t *testing.T, db *persistence.DB, table string) int {
	t.Helper()
	var n int
	if err := db.GetContext(context.Background(), &n, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, table)); err != nil {
		t.Fatalf("计数 %s：%v", table, err)
	}
	return n
}

// 取消的请求不能耗掉回收机会，下一次上传可能正好需要最后一个名额。
func TestReapStaleRetriesAfterCancellation(t *testing.T) {
	t.Parallel()
	svc, db, _ := newAdmissionReapHarness(t)
	now := time.Now().Unix()
	insertReapCandidate(t, db, "receiving", "previous", strings.Repeat("a", 32), now-60, now+3600)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := svc.ReapStale(ctx); err == nil {
		t.Fatal("已取消的回收不应成功")
	}
	if n, err := svc.ReapStale(t.Context()); err != nil || n != 1 {
		t.Fatalf("重试应立刻收尾旧接收，实际 %d，错误 %v", n, err)
	}
}
