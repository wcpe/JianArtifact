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

// AssetMutation 是资产变更的持久化 intent 状态。
type AssetMutation struct {
	ID                      string `db:"id"`
	Status                  string `db:"status"`
	Origin                  string `db:"origin"`
	ReceiptStreamGeneration string `db:"receipt_stream_generation"`
	ReceiptSourceNode       string `db:"receipt_source_node"`
	ReceiptSourceSeq        int64  `db:"receipt_source_seq"`
	ReceiptManifestSHA256   string `db:"receipt_manifest_sha256"`
	ReceiptItemCount        int    `db:"receipt_item_count"`
	CreatedAt               string `db:"created_at"`
	UpdatedAt               string `db:"updated_at"`
	Error                   string `db:"error"`
}

// AssetMutationItem 保存单个资产的前镜像与目标镜像。
type AssetMutationItem struct {
	OperationID  string
	Ordinal      int
	RepositoryID int64
	Path         string
	Before       *Asset
	After        *Asset
}

// MutationCompletionHook 在资产视图已写入、intent 完成前运行，供格式元数据等同库状态
// 与资产变更保持同一短事务。
type MutationCompletionHook func(tx *sqlx.Tx) error

// BlobQuarantine 是隔离区记录，路径仅用于恢复，不对外提供下载。
type BlobQuarantine struct {
	OperationID    string `db:"operation_id"`
	BlobHash       string `db:"blob_hash"`
	QuarantinePath string `db:"quarantine_path"`
	Status         string `db:"status"`
	Error          string `db:"error"`
}

// AssetMutationRepo 持久化资产操作 intent、前镜像与隔离区状态。
type AssetMutationRepo struct{ db *persistence.DB }

// NewAssetMutationRepo 构造资产操作仓储。
func NewAssetMutationRepo(db *persistence.DB) *AssetMutationRepo { return &AssetMutationRepo{db: db} }

// DB 返回底层数据库，供资产完成事务接入复制 outbox。
func (r *AssetMutationRepo) DB() *persistence.DB { return r.db }

// Begin 写入 prepared intent 与全部前镜像；不执行文件系统操作。
func (r *AssetMutationRepo) Begin(id string, items []AssetMutationItem) error {
	return r.begin(id, items, nil)
}

// BeginReceived 在 prepared intent 首次落盘时固化远端 operation 身份，供 standby
// 崩溃恢复后只处理 received intent，并在重试时拒绝同 ID 的不同载荷。
func (r *AssetMutationRepo) BeginReceived(id string, items []AssetMutationItem, receipt OperationEnvelope) error {
	return r.begin(id, items, &receipt)
}

func (r *AssetMutationRepo) begin(id string, items []AssetMutationItem, receipt *OperationEnvelope) error {
	tx, err := r.db.Beginx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	origin, generation, sourceNode, manifest := "local", "", "", ""
	var sourceSeq int64
	var itemCount int
	if receipt != nil {
		origin, generation, sourceNode, sourceSeq, manifest, itemCount = "received", receipt.StreamGeneration, receipt.SourceNode, receipt.Seq, receipt.ManifestSHA256, receipt.ItemCount
	}
	if _, err := tx.Exec(`INSERT INTO asset_mutation
		(id, status, origin, receipt_stream_generation, receipt_source_node, receipt_source_seq, receipt_manifest_sha256, receipt_item_count)
		VALUES (?, 'prepared', ?, ?, ?, ?, ?, ?)`, id, origin, generation, sourceNode, sourceSeq, manifest, itemCount); err != nil {
		return err
	}
	for _, item := range items {
		if err := insertMutationItem(tx, id, item); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func insertMutationItem(tx *sqlx.Tx, id string, item AssetMutationItem) error {
	before := item.Before
	after := item.After
	args := []any{id, item.Ordinal, item.RepositoryID, item.Path}
	if before == nil {
		args = append(args, false, "", 0, "", "", "", "", "")
	} else {
		args = append(args, true, before.BlobHash, before.Size, before.ContentType, before.Sha1, before.Md5, before.CreatedAt, before.UpdatedAt)
	}
	if after == nil {
		args = append(args, false, "", 0, "", "", "")
	} else {
		args = append(args, true, after.BlobHash, after.Size, after.ContentType, after.Sha1, after.Md5)
	}
	_, err := tx.Exec(`INSERT INTO asset_mutation_item (
		operation_id, ordinal, repository_id, path,
		before_exists, before_blob_hash, before_size, before_type, before_sha1, before_md5, before_created_at, before_updated_at,
		after_exists, after_blob_hash, after_size, after_type, after_sha1, after_md5)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, args...)
	return err
}

// MarkStaged 在所有文件移动成功后记录隔离路径并推进 staged。
func (r *AssetMutationRepo) MarkStaged(id string, entries []BlobQuarantine) error {
	tx, err := r.db.Beginx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, entry := range entries {
		if _, err := tx.Exec(`INSERT INTO blob_quarantine (operation_id, blob_hash, quarantine_path, status)
			VALUES (?, ?, ?, 'staged')
			ON CONFLICT(operation_id, blob_hash) DO UPDATE SET quarantine_path=excluded.quarantine_path, status='staged', error=''`,
			entry.OperationID, entry.BlobHash, entry.QuarantinePath); err != nil {
			return err
		}
	}
	if err := requireMutationTransition(tx.Exec(`UPDATE asset_mutation SET status='staged', updated_at=datetime('now') WHERE id=? AND status='prepared'`, id)); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkRollingBack 将失败 intent 标为恢复中，便于启动恢复继续处理。
func (r *AssetMutationRepo) MarkRollingBack(id, reason string) error {
	return requireMutationTransition(r.db.Exec(`UPDATE asset_mutation SET status='rolling_back', error=?, updated_at=datetime('now')
		WHERE id=? AND status IN ('prepared','staged','committing','rolling_back')`, reason, id))
}

// MarkRolledBack 仅结束已进入恢复的 intent，不可覆盖完成回执。
func (r *AssetMutationRepo) MarkRolledBack(id, reason string) error {
	return requireMutationTransition(r.db.Exec(`UPDATE asset_mutation SET status='rolled_back', error=?, updated_at=datetime('now')
		WHERE id=? AND status='rolling_back'`, reason, id))
}

// DeleteRolledBack 移除已经完整恢复的失败 intent，允许同一远端 operationId 幂等重试。
// 仅 rolled_back 可删除，级联的 item/quarantine 记录一并清理。
func (r *AssetMutationRepo) DeleteRolledBack(id string) error {
	result, err := r.db.Exec(`DELETE FROM asset_mutation WHERE id=? AND status='rolled_back'`, id)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return errors.New("远端 operation 尚未完成回滚，不能重试")
	}
	return nil
}

// Complete 在同一个短事务中应用资产视图并发布 completed 状态。
func (r *AssetMutationRepo) Complete(id string, items []AssetMutationItem) error {
	return r.complete(id, items, nil, nil)
}

// CompleteWithHook 在同一事务中应用资产视图并执行附加状态变更。
func (r *AssetMutationRepo) CompleteWithHook(id string, items []AssetMutationItem, hook MutationCompletionHook) error {
	return r.complete(id, items, nil, nil, hook)
}

// CompleteWithOutbox 在同一个短事务中应用资产视图、完成 intent 并写入 operation outbox。
func (r *AssetMutationRepo) CompleteWithOutbox(id string, items []AssetMutationItem, outbox *ReplicationOperationRepo, envelope OperationEnvelope) error {
	return r.complete(id, items, outbox, &envelope)
}

// CompleteWithOutboxAndHook 将资产、outbox 与源端审计作为同一事务提交。
func (r *AssetMutationRepo) CompleteWithOutboxAndHook(id string, items []AssetMutationItem, outbox *ReplicationOperationRepo, envelope OperationEnvelope, hook MutationCompletionHook) error {
	return r.complete(id, items, outbox, &envelope, hook)
}

// CompleteWithHooks 在同一事务中应用资产视图并按顺序执行多个附加状态变更
// （如仓库存储配额复检 + 调用方附加元数据）。任一钩子报错即整批回滚。
func (r *AssetMutationRepo) CompleteWithHooks(id string, items []AssetMutationItem, hooks ...MutationCompletionHook) error {
	return r.complete(id, items, nil, nil, hooks...)
}

// CompleteWithOutboxAndHooks 在同一个短事务中应用资产视图、完成 intent、写入
// operation outbox 并按顺序执行多个附加状态变更。
func (r *AssetMutationRepo) CompleteWithOutboxAndHooks(id string, items []AssetMutationItem, outbox *ReplicationOperationRepo, envelope OperationEnvelope, hooks ...MutationCompletionHook) error {
	return r.complete(id, items, outbox, &envelope, hooks...)
}

// RollbackCompleted 恢复已提交但物理回收未完成的资产视图，并将 intent 标为 rolled_back。
// 仅协调器在持有节点写门时调用，避免外部读路径观察回滚中间态。
func (r *AssetMutationRepo) RollbackCompleted(id string, items []AssetMutationItem, reason string) error {
	tx, err := r.db.Beginx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := restoreRepositoryDeleteJournal(tx, id); err != nil {
		return err
	}
	for i := len(items) - 1; i >= 0; i-- {
		if err := restoreMutationItem(tx, items[i]); err != nil {
			return err
		}
	}
	res, err := tx.Exec(`UPDATE asset_mutation SET status='rolled_back', error=?, updated_at=datetime('now') WHERE id=? AND status='completed'`, reason, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return err
		}
		return fmt.Errorf("资产操作未处于可回滚完成状态：%s", id)
	}
	return tx.Commit()
}

func (r *AssetMutationRepo) complete(id string, items []AssetMutationItem, outbox *ReplicationOperationRepo, envelope *OperationEnvelope, hooks ...MutationCompletionHook) error {
	ctx := context.Background()
	conn, err := r.db.Connx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// 无物理隔离的旧调用方可直接从 prepared 完成；协调器仍从 staged 进入。
	if err := requireMutationTransition(tx.Exec(`UPDATE asset_mutation SET status='committing', updated_at=datetime('now')
		WHERE id=? AND status IN ('prepared','staged')`, id)); err != nil {
		return err
	}
	for _, item := range items {
		if err := applyMutationItem(tx, item); err != nil {
			return err
		}
	}
	if outbox != nil && envelope != nil {
		if _, err := outbox.Append(tx, *envelope); err != nil {
			return err
		}
	}
	for _, hook := range hooks {
		if hook != nil {
			if err := hook(tx); err != nil {
				return err
			}
		}
	}
	if err := requireMutationTransition(tx.Exec(`UPDATE asset_mutation SET status='completed', updated_at=datetime('now'), error=''
		WHERE id=? AND status='committing'`, id)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		// 驱动尝试回滚却不报告其失败；淘汰该连接，避免回读看到连接内未提交的标记。
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return errors.Join(ErrAssetMutationCommitUnconfirmed, err)
	}
	return nil
}

// applyMutationItem 在调用方事务内把单条资产变更应用到 asset 表，并同步维护全文索引
// （asset_path_fts，见 search_index_repo.go）。索引写与 asset 写同事务，任一步失败整批回滚。
//
// 各分支的索引处理口径：
//   - 删除：先删索引行（此时 asset 行仍在，external content 才取得到要移除的词），再删 asset 行；
//   - 路径变更（先插新、再删旧）：新行取到 id 后建索引，旧行按上面的顺序清索引；
//   - 同路径 upsert：path 未变，索引内容不变，因此**只有真正新插入的行**才需要建索引。
func applyMutationItem(tx *sqlx.Tx, item AssetMutationItem) error {
	var current Asset
	err := tx.Get(&current, `SELECT id, repository_id, path, blob_hash, size, content_type, sha1, md5, created_at, updated_at FROM asset WHERE repository_id=? AND path=?`, item.RepositoryID, item.Path)
	// exists 记录本次变更前该 (repository_id, path) 是否已有行：与上面 err 的四种组合一一对应，
	// 后面同路径 upsert 分支据此区分「覆盖写（索引无需变更）」与「新插入（需建索引）」。
	exists := err == nil
	if errors.Is(err, sql.ErrNoRows) {
		if item.Before != nil {
			return fmt.Errorf("资产前镜像不匹配：%d/%s", item.RepositoryID, item.Path)
		}
	} else if err != nil {
		return err
	} else if item.Before == nil || current.BlobHash != item.Before.BlobHash {
		return fmt.Errorf("资产已被其他操作修改：%d/%s", item.RepositoryID, item.Path)
	}
	if item.After == nil {
		if exists {
			if err := searchIndexDelete(tx, current.ID, current.Path); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`DELETE FROM asset WHERE repository_id=? AND path=?`, item.RepositoryID, item.Path)
		return err
	}
	if item.After.Path != item.Path {
		var target Asset
		err = tx.Get(&target, `SELECT id FROM asset WHERE repository_id=? AND path=?`, item.After.RepositoryID, item.After.Path)
		if err == nil {
			return fmt.Errorf("资产目标路径已存在：%d/%s", item.After.RepositoryID, item.After.Path)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		_, err = tx.Exec(`INSERT INTO asset (repository_id, path, blob_hash, size, content_type, sha1, md5, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, COALESCE(NULLIF(?,''), datetime('now')), COALESCE(NULLIF(?,''), datetime('now')))`,
			item.After.RepositoryID, item.After.Path, item.After.BlobHash, item.After.Size, item.After.ContentType,
			item.After.Sha1, item.After.Md5, item.After.CreatedAt, item.After.UpdatedAt)
		if err != nil {
			return err
		}
		// 新路径的行刚插入，取回自增 id 作为索引 rowid 后建索引。
		newID, ok, err := assetRowID(tx, item.After.RepositoryID, item.After.Path)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("资产目标路径写入后查不到：%d/%s", item.After.RepositoryID, item.After.Path)
		}
		if err := searchIndexInsert(tx, newID, item.After.Path); err != nil {
			return err
		}
		// 旧路径的行随后删除：先清索引（此时旧 asset 行仍在），再删行。
		if exists {
			if err := searchIndexDelete(tx, current.ID, current.Path); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`DELETE FROM asset WHERE repository_id=? AND path=?`, item.RepositoryID, item.Path)
		return err
	}
	_, err = tx.Exec(`INSERT INTO asset (repository_id, path, blob_hash, size, content_type, sha1, md5, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, COALESCE(NULLIF(?,''), datetime('now')), COALESCE(NULLIF(?,''), datetime('now')))
		ON CONFLICT(repository_id, path) DO UPDATE SET blob_hash=excluded.blob_hash, size=excluded.size,
		content_type=excluded.content_type, sha1=excluded.sha1, md5=excluded.md5, updated_at=excluded.updated_at`,
		item.After.RepositoryID, item.After.Path, item.After.BlobHash, item.After.Size, item.After.ContentType,
		item.After.Sha1, item.After.Md5, item.After.CreatedAt, item.After.UpdatedAt)
	if err != nil {
		return err
	}
	if exists {
		return refreshPackageHeads(tx, current.ID, current.ID, 0)
	}
	newID, ok, err := assetRowID(tx, item.After.RepositoryID, item.After.Path)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("资产写入后查不到：%d/%s", item.After.RepositoryID, item.After.Path)
	}
	return searchIndexInsert(tx, newID, item.After.Path)
}

// restoreMutationItem 在调用方事务内把单条资产变更回滚到前镜像，并同步维护全文索引。
// 索引处理与 applyMutationItem 对称：删 After 行前先清索引；回插 Before 行时只有真正新插入
// 的行才建索引（同路径覆盖写时 path 未变、索引内容不变）。
func restoreMutationItem(tx *sqlx.Tx, item AssetMutationItem) error {
	if item.After != nil {
		var current Asset
		err := tx.Get(&current, `SELECT id, repository_id, path, blob_hash, size, content_type, sha1, md5, created_at, updated_at FROM asset WHERE repository_id=? AND path=?`, item.After.RepositoryID, item.After.Path)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && current.BlobHash != item.After.BlobHash {
			return fmt.Errorf("资产回滚前镜像不匹配：%d/%s", item.After.RepositoryID, item.After.Path)
		}
		if err == nil {
			// 先清索引再删行：external content 表需要内容行才能定位要移除的词。
			if err := searchIndexDelete(tx, current.ID, current.Path); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM asset WHERE repository_id=? AND path=?`, item.After.RepositoryID, item.After.Path); err != nil {
				return err
			}
		}
	}
	if item.Before == nil {
		return nil
	}
	// 回插前先判存在性：上面若已删掉 After 行，这里通常是新插入（需要建索引）；
	// 若 After 为 nil 且该行仍在（apply 未删成），则是覆盖写，索引内容不变。
	oldID, existed, err := assetRowID(tx, item.Before.RepositoryID, item.Before.Path)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO asset (repository_id, path, blob_hash, size, content_type, sha1, md5, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, COALESCE(NULLIF(?,''), datetime('now')), COALESCE(NULLIF(?,''), datetime('now')))
		ON CONFLICT(repository_id, path) DO UPDATE SET blob_hash=excluded.blob_hash, size=excluded.size,
		content_type=excluded.content_type, sha1=excluded.sha1, md5=excluded.md5,
		created_at=excluded.created_at, updated_at=excluded.updated_at`,
		item.Before.RepositoryID, item.Before.Path, item.Before.BlobHash, item.Before.Size, item.Before.ContentType,
		item.Before.Sha1, item.Before.Md5, item.Before.CreatedAt, item.Before.UpdatedAt); err != nil {
		return err
	}
	if existed {
		return refreshPackageHeads(tx, oldID, oldID, 0)
	}
	newID, ok, err := assetRowID(tx, item.Before.RepositoryID, item.Before.Path)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("资产回滚写入后查不到：%d/%s", item.Before.RepositoryID, item.Before.Path)
	}
	return searchIndexInsert(tx, newID, item.Before.Path)
}

// GetIncomplete 返回尚未完成的 intent，供进程启动恢复。
func (r *AssetMutationRepo) GetIncomplete() ([]AssetMutation, error) {
	var items []AssetMutation
	err := r.db.Select(&items, `SELECT id, status, origin, receipt_stream_generation, receipt_source_node, receipt_source_seq,
		receipt_manifest_sha256, receipt_item_count, created_at, updated_at, error
		FROM asset_mutation WHERE status NOT IN ('completed','rolled_back') ORDER BY created_at, id`)
	return items, err
}

// GetIncompleteReceived 只返回复制接收产生的未完成 intent。
func (r *AssetMutationRepo) GetIncompleteReceived() ([]AssetMutation, error) {
	var items []AssetMutation
	err := r.db.Select(&items, `SELECT id, status, origin, receipt_stream_generation, receipt_source_node, receipt_source_seq,
		receipt_manifest_sha256, receipt_item_count, created_at, updated_at, error
		FROM asset_mutation WHERE origin='received' AND status NOT IN ('completed','rolled_back') ORDER BY created_at, id`)
	return items, err
}

// Get 按 operationId 读取 intent。
func (r *AssetMutationRepo) Get(id string) (*AssetMutation, error) {
	var item AssetMutation
	err := r.db.Get(&item, `SELECT id, status, origin, receipt_stream_generation, receipt_source_node, receipt_source_seq,
		receipt_manifest_sha256, receipt_item_count, created_at, updated_at, error FROM asset_mutation WHERE id=?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// ListItems 返回指定操作的前镜像清单。
func (r *AssetMutationRepo) ListItems(id string) ([]AssetMutationItem, error) {
	var rows []mutationItemRow
	if err := r.db.Select(&rows, `SELECT operation_id, ordinal, repository_id, path,
		before_exists, before_blob_hash, before_size, before_type, before_sha1, before_md5, before_created_at, before_updated_at,
		after_exists, after_blob_hash, after_size, after_type, after_sha1, after_md5
		FROM asset_mutation_item WHERE operation_id=? ORDER BY ordinal`, id); err != nil {
		return nil, err
	}
	items := make([]AssetMutationItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, row.item())
	}
	return items, nil
}

type mutationItemRow struct {
	OperationID     string `db:"operation_id"`
	Ordinal         int    `db:"ordinal"`
	RepositoryID    int64  `db:"repository_id"`
	Path            string `db:"path"`
	BeforeExists    bool   `db:"before_exists"`
	BeforeBlobHash  string `db:"before_blob_hash"`
	BeforeSize      int64  `db:"before_size"`
	BeforeType      string `db:"before_type"`
	BeforeSha1      string `db:"before_sha1"`
	BeforeMd5       string `db:"before_md5"`
	BeforeCreatedAt string `db:"before_created_at"`
	BeforeUpdatedAt string `db:"before_updated_at"`
	AfterExists     bool   `db:"after_exists"`
	AfterBlobHash   string `db:"after_blob_hash"`
	AfterSize       int64  `db:"after_size"`
	AfterType       string `db:"after_type"`
	AfterSha1       string `db:"after_sha1"`
	AfterMd5        string `db:"after_md5"`
}

func (r mutationItemRow) item() AssetMutationItem {
	item := AssetMutationItem{OperationID: r.OperationID, Ordinal: r.Ordinal, RepositoryID: r.RepositoryID, Path: r.Path}
	if r.BeforeExists {
		item.Before = &Asset{RepositoryID: r.RepositoryID, Path: r.Path, BlobHash: r.BeforeBlobHash, Size: r.BeforeSize, ContentType: r.BeforeType, Sha1: r.BeforeSha1, Md5: r.BeforeMd5, CreatedAt: r.BeforeCreatedAt, UpdatedAt: r.BeforeUpdatedAt}
	}
	if r.AfterExists {
		item.After = &Asset{RepositoryID: r.RepositoryID, Path: r.Path, BlobHash: r.AfterBlobHash, Size: r.AfterSize, ContentType: r.AfterType, Sha1: r.AfterSha1, Md5: r.AfterMd5}
	}
	return item
}

// ListQuarantine 返回指定操作的隔离条目。
func (r *AssetMutationRepo) ListQuarantine(id string) ([]BlobQuarantine, error) {
	var entries []BlobQuarantine
	err := r.db.Select(&entries, `SELECT operation_id, blob_hash, quarantine_path, status, error FROM blob_quarantine WHERE operation_id=?`, id)
	return entries, err
}

// ListPendingQuarantine 返回仍需恢复或 GC 的隔离条目。
func (r *AssetMutationRepo) ListPendingQuarantine() ([]BlobQuarantine, error) {
	var entries []BlobQuarantine
	err := r.db.Select(&entries, `SELECT operation_id, blob_hash, quarantine_path, status, error FROM blob_quarantine WHERE status IN ('staged','pending_gc') ORDER BY updated_at, operation_id, blob_hash`)
	return entries, err
}

// MarkQuarantine 更新隔离条目的 GC/恢复状态。
func (r *AssetMutationRepo) MarkQuarantine(id, hash, status, reason string) error {
	_, err := r.db.Exec(`UPDATE blob_quarantine SET status=?, error=?, updated_at=datetime('now') WHERE operation_id=? AND blob_hash=?`, status, reason, id, hash)
	return err
}

// HasPendingQuarantine 报告隔离目录是否仍可能承担恢复职责。
// 非终态 intent 优先：原件即使已进入 pending_gc/deleted，回滚快照仍可能是唯一副本。
// 即使 intent 已终态，也保全仍登记为 staged 的隔离副本。查询出错时调用方不得回收。
func (r *AssetMutationRepo) HasPendingQuarantine(operationID string) (bool, error) {
	var pending bool
	err := r.db.Get(&pending, `SELECT EXISTS (
		SELECT 1 FROM asset_mutation WHERE id=? AND status NOT IN ('completed','rolled_back')
	) OR EXISTS (
		SELECT 1 FROM blob_quarantine WHERE operation_id=? AND status='staged'
	)`, operationID, operationID)
	return pending, err
}

// CountBlobReferences 返回全库对 hash 的**活引用**数。
//
// 活引用有且只有两个来源，必须一并统计：
//  1. asset 表——当前可见的制品；
//  2. asset_trash 表中 staged 的条目——已被软删除、但仍可恢复的制品。
//
// 为什么第二类必须算进来：软删除只移走元数据、把 blob 留着等恢复；若这里只数 asset 表，
// 每次删除都会让该 blob 立即「零引用」，随后被孤立回收（RemoveIfUnreferenced /
// 定时 blob-gc）物理删除。用户再点恢复，拿到的将是一条指向已消失 blob 的资产行——
// 恢复看起来成功，下载却失败，属于最隐蔽的数据丢失形态。
//
// 两者用 UNION ALL 后 SUM 而不是两次查询相加：SQLite 一次往返即可，
// 且不会因为两次查询之间的事务推进而读到不自洽的中间态。
func (r *AssetMutationRepo) CountBlobReferences(hash string) (int, error) {
	var count int
	err := r.db.Get(&count, `
		SELECT COALESCE((SELECT COUNT(*) FROM asset WHERE blob_hash = ?), 0)
		     + COALESCE((SELECT COUNT(*) FROM asset_trash WHERE blob_hash = ? AND status = ?), 0)`,
		hash, hash, AssetTrashStaged)
	return count, err
}

// CountActiveHoldReferences 返回指向该摘要的活跃证据保全数。
func (r *AssetMutationRepo) CountActiveHoldReferences(hash string) (int, error) {
	var count int
	err := r.db.Get(&count, `SELECT COUNT(*) FROM evidence_hold WHERE state='active' AND (digest=? OR digest=?)`, hash, "sha256:"+hash)
	if err != nil {
		return 0, err
	}
	return count, nil
}

// GetAsset 读取协调器进行并发快照时所需的当前资产；不存在返回 nil。
func (r *AssetMutationRepo) GetAsset(repositoryID int64, path string) (*Asset, error) {
	var item Asset
	err := r.db.Get(&item, `SELECT id, repository_id, path, blob_hash, size, content_type, sha1, md5, created_at, updated_at FROM asset WHERE repository_id=? AND path=?`, repositoryID, path)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}
