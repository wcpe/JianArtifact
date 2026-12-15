package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
)

// ErrAdmissionCommitUnknown 只表示 COMMIT 回报不明，调用方须重新查询原操作。
var ErrAdmissionCommitUnknown = errors.New("候选提交结果未知")

// AdmissionCandidateRow 是库内私有状态，不能作为 HTTP 响应序列化。
type AdmissionCandidateRow struct {
	OperationID        string  `db:"operation_id" json:"-"`
	ObjectKey          string  `db:"object_key" json:"-"`
	BootID             string  `db:"boot_id" json:"-"`
	RepositoryID       int64   `db:"repository_id" json:"-"`
	ActorUserID        int64   `db:"actor_user_id" json:"-"`
	SessionID          string  `db:"session_id" json:"-"`
	AuthMethod         string  `db:"auth_method" json:"-"`
	AccountEpoch       int64   `db:"account_epoch" json:"-"`
	OriginRequestID    string  `db:"origin_request_id" json:"-"`
	ClientIP           string  `db:"client_ip" json:"-"`
	ProxyTrust         string  `db:"proxy_trust" json:"-"`
	SourceTrustVersion string  `db:"source_trust_version" json:"-"`
	CanonicalPath      string  `db:"canonical_path" json:"-"`
	ContentType        string  `db:"content_type" json:"-"`
	State              string  `db:"state" json:"-"`
	TargetVersion      int64   `db:"target_version" json:"-"`
	ManifestVersion    *int64  `db:"manifest_version" json:"-"`
	ManifestDigest     *string `db:"manifest_digest" json:"-"`
	BlobHash           *string `db:"blob_hash" json:"-"`
	SizeBytes          *int64  `db:"size_bytes" json:"-"`
	StagedEventID      *string `db:"staged_event_id" json:"-"`
	ErrorCode          string  `db:"error_code" json:"-"`
	ExpiresUnix        int64   `db:"expires_unix" json:"-"`
	PublishedAssetID   *int64  `db:"published_asset_id" json:"-"`
	CreatedUnix        int64   `db:"created_unix" json:"-"`
	BytesSwept         *bool   `db:"bytes_swept" json:"-"`
}

type AdmissionCandidateRepo struct{ db *persistence.DB }

func NewAdmissionCandidateRepo(db *persistence.DB) *AdmissionCandidateRepo {
	return &AdmissionCandidateRepo{db: db}
}

// Read 让资格和对象的读取使用同一 SQLite 快照。
func (r *AdmissionCandidateRepo) Read(ctx context.Context, fn func(*sqlx.Tx) error) error {
	tx, err := r.db.BeginTxx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	return fn(tx)
}

// Write 只运行短事务；候选文件读写必须在此方法外。
func (r *AdmissionCandidateRepo) Write(ctx context.Context, fn func(*sqlx.Tx) error, gate func(func() error) error) error {
	conn, err := r.db.Connx(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return gate(func() error {
		if err := tx.Commit(); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			return fmt.Errorf("%w：%v", ErrAdmissionCommitUnknown, err)
		}
		return nil
	})
}

func (r *AdmissionCandidateRepo) GetTx(ctx context.Context, tx *sqlx.Tx, operationID string, owner int64) (AdmissionCandidateRow, error) {
	var row AdmissionCandidateRow
	err := tx.GetContext(ctx, &row, `SELECT * FROM private_admission_candidate WHERE operation_id=? AND actor_user_id=?`, operationID, owner)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return row, err
}

func (r *AdmissionCandidateRepo) InsertTx(ctx context.Context, tx *sqlx.Tx, row AdmissionCandidateRow) error {
	_, err := tx.NamedExecContext(ctx, `INSERT INTO private_admission_candidate
 (operation_id,object_key,boot_id,repository_id,actor_user_id,session_id,auth_method,account_epoch,origin_request_id,client_ip,proxy_trust,source_trust_version,canonical_path,content_type,state,expires_unix,created_unix)
 VALUES (:operation_id,:object_key,:boot_id,:repository_id,:actor_user_id,:session_id,:auth_method,:account_epoch,:origin_request_id,:client_ip,:proxy_trust,:source_trust_version,:canonical_path,:content_type,'receiving',:expires_unix,:created_unix)`, row)
	return err
}

func (r *AdmissionCandidateRepo) SealTx(ctx context.Context, tx *sqlx.Tx, row AdmissionCandidateRow) error {
	result, err := tx.NamedExecContext(ctx, `UPDATE private_admission_candidate SET state='staged',target_version=target_version+1,
 manifest_version=1,manifest_digest=:manifest_digest,blob_hash=:blob_hash,size_bytes=:size_bytes,staged_event_id=:staged_event_id
 WHERE operation_id=:operation_id AND object_key=:object_key AND boot_id=:boot_id AND target_version=:target_version AND state='receiving'`, row)
	return admissionCandidateUpdated(result, err)
}

func (r *AdmissionCandidateRepo) TransitionTx(ctx context.Context, tx *sqlx.Tx, row AdmissionCandidateRow, state, code string) error {
	result, err := tx.ExecContext(ctx, `UPDATE private_admission_candidate SET state=?,error_code=?,target_version=target_version+1,published_asset_id=COALESCE(?, published_asset_id)
 WHERE operation_id=? AND target_version=? AND state=?`, state, code, row.PublishedAssetID, row.OperationID, row.TargetVersion, row.State)
	return admissionCandidateUpdated(result, err)
}

// PublishedAssetIDTx 从完成事务读取实际写入的资产号。覆盖写会沿用原行号，不能用最近插入号。
func (r *AdmissionCandidateRepo) PublishedAssetIDTx(ctx context.Context, tx *sqlx.Tx, asset Asset, format string) (int64, error) {
	var id int64
	err := tx.GetContext(ctx, &id, `SELECT a.id FROM asset a JOIN repository r ON r.id=a.repository_id
 WHERE a.repository_id=? AND a.path=? AND a.blob_hash=? AND a.size=? AND a.id>0 AND r.format=?`,
		asset.RepositoryID, asset.Path, asset.BlobHash, asset.Size, format)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return id, err
}

func admissionCandidateUpdated(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrNotFound
	}
	return err
}

// AdmissionPublishGrantTx 按既有动作蕴含及当前用户/组授权读取，不按参数伪造组织权限。
func AdmissionPublishGrantTx(ctx context.Context, tx *sqlx.Tx, repoID, userID int64) (bool, error) {
	query, args, err := sqlx.In(`SELECT EXISTS (SELECT 1 FROM acl
 WHERE repository_id=? AND action IN (?) AND ((subject_type='user' AND subject_id=?) OR
 (subject_type='group' AND subject_group_id IN (SELECT group_id FROM user_group_member WHERE user_id=?))))`, repoID, satisfyingGrants(ActionPublish), userID, userID)
	if err != nil {
		return false, err
	}
	var allowed bool
	err = tx.GetContext(ctx, &allowed, query, args...)
	return allowed, err
}

// GetAnyTx 按操作号取候选（管理员裁决用，不限定发起者）。
// SumPendingTx 统计未决候选占用：接收中/已封存/待审的字节与条数。
func (r *AdmissionCandidateRepo) SumPendingTx(ctx context.Context, tx *sqlx.Tx, repositoryID int64) (repoBytes, totalBytes int64, repoCount, totalCount int64, err error) {
	row := tx.QueryRowxContext(ctx, `SELECT COALESCE(SUM(size_bytes),0), COUNT(*) FROM private_admission_candidate WHERE state IN ('receiving','staged','awaiting_review') AND repository_id=?`, repositoryID)
	if err = row.Scan(&repoBytes, &repoCount); err != nil {
		return 0, 0, 0, 0, err
	}
	row = tx.QueryRowxContext(ctx, `SELECT COALESCE(SUM(size_bytes),0), COUNT(*) FROM private_admission_candidate WHERE state IN ('receiving','staged','awaiting_review')`)
	err = row.Scan(&totalBytes, &totalCount)
	return repoBytes, totalBytes, repoCount, totalCount, err
}

// SelectStaleReceivingTx 选出不可能再完成接收的 receiving 候选，供上层推进为拒绝。
//
// 旧进程退出后无法继续接收。同进程超时的接收还须由调用方排除仍在传输的请求。
func (r *AdmissionCandidateRepo) SelectStaleReceivingTx(ctx context.Context, tx *sqlx.Tx, bootID string, stuckBeforeUnix int64) ([]AdmissionCandidateRow, error) {
	var rows []AdmissionCandidateRow
	if err := tx.SelectContext(ctx, &rows, `SELECT * FROM private_admission_candidate
 WHERE state='receiving' AND (boot_id<>? OR created_unix<?)`, bootID, stuckBeforeUnix); err != nil {
		return nil, err
	}
	return rows, nil
}

// SelectExpiredPendingTx 选出已过登记寿命的未完成候选，供上层推进为到期。
// 三态都可能在寿命内没有任何推进方（请求中断、复核搁置），过期即按其原定
// 寿命收敛；终态行不在此列——它们只作历史登记保留。
func (r *AdmissionCandidateRepo) SelectExpiredPendingTx(ctx context.Context, tx *sqlx.Tx, now int64) ([]AdmissionCandidateRow, error) {
	var rows []AdmissionCandidateRow
	if err := tx.SelectContext(ctx, &rows, `SELECT * FROM private_admission_candidate
 WHERE state IN ('receiving','staged','awaiting_review') AND expires_unix<?`, now); err != nil {
		return nil, err
	}
	return rows, nil
}

// TransitionCandidatesTx 批量推进候选状态并递增 targetVersion，返回实际改动条数。
//
// 回收推进的是状态而不是删除行：候选是登记历史，规格要求「保全不随状态撤销」
// 且原发起人在重启后仍须能按原操作号查询自己的脱敏状态。删除行会让这些查询
// 变成 404——既抹掉证据，也让发布方无法解释自己的上传去了哪里。
// 副作用上，推进后行离开三态即不再计入 SumPendingTx，条数配额随之归还。
//
// 条件带 state 白名单是并发栅栏：同一行可能已被 Status 的惰性核验推进，
// 此处不得覆盖终态或回退状态；未命中则为已推进，静默跳过。
func (r *AdmissionCandidateRepo) TransitionCandidatesTx(ctx context.Context, tx *sqlx.Tx, operationIDs []string, state, code string) (int, error) {
	updated := 0
	for _, op := range operationIDs {
		result, err := tx.ExecContext(ctx, `UPDATE private_admission_candidate
 SET state=?, error_code=?, target_version=target_version+1
 WHERE operation_id=? AND state IN ('receiving','staged','awaiting_review')`, state, code, op)
		if err != nil {
			return updated, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return updated, err
		}
		updated += int(n)
	}
	return updated, nil
}

// SelectUnsweptTerminalKeysTx 每轮最多选择 256 份待清扫且无活跃保全的终态私有字节。
// published 行的私有副本与活动存储重复，确认回执后即归还；rejected/expired 行
// 的内容不再有推进方，扫描事实与登记历史保留在行内，字节必须归还——攻击者可以
// 反复投递被拒内容，若终态字节只进不出，磁盘会被无限填满而配额毫无察觉。
// 活跃保全先赢：命中保全的行本轮跳过，释放后下轮自然入选。
// 未封存的接收行 blob_hash 为空，不可能命中保全，一并归还其残留的部分字节。
func (r *AdmissionCandidateRepo) SelectUnsweptTerminalKeysTx(ctx context.Context, tx *sqlx.Tx) ([]AdmissionCandidateRow, error) {
	var rows []AdmissionCandidateRow
	err := tx.SelectContext(ctx, &rows, `SELECT c.operation_id, c.object_key
 FROM private_admission_candidate c
 WHERE c.bytes_swept=0
 AND ((c.state='published' AND c.published_asset_id>0) OR c.state IN ('rejected','expired'))
 AND NOT EXISTS (SELECT 1 FROM evidence_hold h WHERE h.state='active'
     AND h.digest IN (c.blob_hash, 'sha256:' || c.blob_hash))
 ORDER BY c.created_unix,c.operation_id LIMIT 256`)
	return rows, err
}

// MarkBytesSweptTx 把已确认归还字节的终态候选置 bytes_swept=1。
// 只在字节删除成功（含文件本就不存在）后调用；漏标的代价是下轮幂等重扫。
// published 行额外要求资产号已确认：旧回执资产号为空时宁可保留副本供离线核对。
func (r *AdmissionCandidateRepo) MarkBytesSweptTx(ctx context.Context, tx *sqlx.Tx, operationIDs []string) error {
	for _, op := range operationIDs {
		if _, err := tx.ExecContext(ctx, `UPDATE private_admission_candidate SET bytes_swept=1 WHERE operation_id=? AND bytes_swept=0
 AND ((state='published' AND published_asset_id>0) OR state IN ('rejected','expired'))`, op); err != nil {
			return err
		}
	}
	return nil
}

func (r *AdmissionCandidateRepo) GetAnyTx(ctx context.Context, tx *sqlx.Tx, operationID string) (AdmissionCandidateRow, error) {
	var row AdmissionCandidateRow
	err := tx.GetContext(ctx, &row, `SELECT * FROM private_admission_candidate WHERE operation_id=?`, operationID)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return row, err
}
