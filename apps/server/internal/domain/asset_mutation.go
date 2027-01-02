package domain

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jmoiron/sqlx"

	"github.com/wcpe/jianartifact/apps/server/internal/blobstore"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// AssetMutationCoordinator 串行化本节点资产引用变更，并协调 SQLite intent 与 blob 隔离移动。
// 文件系统操作始终在 SQLite 写事务之外执行；读门保证读请求不会看到半完成视图。
type AssetMutationCoordinator struct {
	supply               *supply
	mutations            *repository.AssetMutationRepo
	blobs                *blobstore.Store
	finalize             func(blobstore.QuarantineEntry) error
	finalizeSnapshot     func(blobstore.RollbackSnapshot) error
	removeUnreferenced   func(string) error
	completeMutation     func(string, []repository.AssetMutationItem, *repository.OperationEnvelope, ...repository.MutationCompletionHook) error
	readCompletionStatus func(context.Context, string) (string, error)
	// quotaCheck 是提交点权威的仓库存储配额复检：与资产写入同一事务执行，
	// 越限返回错误即整批回滚。nil 表示不做存储配额判定。
	quotaCheck StorageQuotaGuard
	gate       sync.RWMutex
}

var operationIDFallback atomic.Uint64

// NewAssetMutationCoordinator 构造节点级资产变更协调器并恢复未完成 intent。
func NewAssetMutationCoordinator(db *persistence.DB, blobs *blobstore.Store) (*AssetMutationCoordinator, error) {
	c := NewAssetMutationCoordinatorDeferred(db, blobs)
	if err := c.Recover(); err != nil {
		return nil, err
	}
	return c, nil
}

// NewAssetMutationCoordinatorDeferred 构造节点级资产变更协调器，但不处理既有
// intent。调用方必须在确认当前节点允许恢复本地业务历史后显式调用 Recover。
func NewAssetMutationCoordinatorDeferred(db *persistence.DB, blobs *blobstore.Store) *AssetMutationCoordinator {
	mutations := repository.NewAssetMutationRepo(db)
	return &AssetMutationCoordinator{
		mutations: mutations, blobs: blobs, finalize: blobs.Finalize,
		finalizeSnapshot: blobs.FinalizeRollbackSnapshot, removeUnreferenced: blobs.Remove,
		readCompletionStatus: mutations.ReadCompletionStatus,
		completeMutation: func(id string, items []repository.AssetMutationItem, envelope *repository.OperationEnvelope, hooks ...repository.MutationCompletionHook) error {
			if envelope == nil {
				return mutations.CompleteWithHooks(id, items, hooks...)
			}
			outbox := repository.NewReplicationOperationRepo(db)
			return mutations.CompleteWithOutboxAndHooks(id, items, outbox, *envelope, hooks...)
		},
	}
}

const assetCompletionReadBudget = 250 * time.Millisecond

var (
	errAssetCommitUnknown   = errors.New("资产提交结果暂不可判")
	errAssetRecoveryPending = errors.New("资产回滚尚待恢复")
)

// SetStorageQuotaCheck 注入仓库级存储配额的提交点复检。
// 复检与资产写入处于同一事务：判定失败即整批回滚，已提交状态永不越界。
// nil 表示不做存储配额判定（兼容既有装配与只读部署）。
func (c *AssetMutationCoordinator) SetStorageQuotaCheck(check StorageQuotaGuard) {
	c.quotaCheck = check
}

// Read 在读门内执行元数据与 blob 打开，确保不会观察 staged/committing 中间状态。
func (c *AssetMutationCoordinator) Read(fn func() error) error {
	c.gate.RLock()
	defer c.gate.RUnlock()
	return fn()
}

// quarantineNeedsRecovery 为只读预览判断目录是否需要保全。不把读错当作无人引用。
func (c *AssetMutationCoordinator) quarantineNeedsRecovery(operationID string) bool {
	if c == nil {
		return true
	}
	pending, err := c.mutations.HasPendingQuarantine(operationID)
	return err != nil || pending
}

// withReclaimableQuarantine 在资产变更和恢复的同一个写门内重检，再执行单项移动。
// 状态查询结束后才调用 move，不在 SQLite 事务中操作文件。
func (c *AssetMutationCoordinator) withReclaimableQuarantine(operationID string, move func() error) error {
	if c == nil {
		return fmt.Errorf("%w：无法确认隔离目录可回收，请重新预览", ErrValidation)
	}
	c.gate.Lock()
	defer c.gate.Unlock()
	if c.quarantineNeedsRecovery(operationID) {
		return fmt.Errorf("%w：无法确认隔离目录可回收，请重新预览", ErrValidation)
	}
	return move()
}

// Apply 原子应用一组资产变更。items 必须按确定顺序传入；空批次拒绝。
func (c *AssetMutationCoordinator) Apply(items []repository.AssetMutationItem) error {
	_, err := c.ApplyWithID(items)
	return err
}

// ApplyWithID 原子应用一组资产变更并返回可关联审计与复制的操作标识。
func (c *AssetMutationCoordinator) ApplyWithID(items []repository.AssetMutationItem) (string, error) {
	if len(items) == 0 {
		return "", fmt.Errorf("%w: 资产操作不能为空", ErrValidation)
	}
	if e := c.supply.verifyIncoming(items); e != nil {
		return "", e
	}
	c.gate.Lock()
	defer c.gate.Unlock()
	return c.applyLockedWithID(items)
}

// ApplyWithOperationID 使用调用方预先分配的操作标识原子应用资产变更。
// 统一资产操作需在规划失败时也返回同一标识，成功时则将其写入持久化操作记录。
func (c *AssetMutationCoordinator) ApplyWithOperationID(operationID string, items []repository.AssetMutationItem) (string, error) {
	return c.ApplyWithOperationIDAndHook(operationID, items, nil)
}

// ApplyWithOperationIDAndHook 在本地资产操作与附加审计同一事务内完成。
func (c *AssetMutationCoordinator) ApplyWithOperationIDAndHook(operationID string, items []repository.AssetMutationItem, hook repository.MutationCompletionHook) (string, error) {
	if len(items) == 0 {
		return operationID, fmt.Errorf("%w: 资产操作不能为空", ErrValidation)
	}
	if e := c.supply.verifyIncoming(items); e != nil {
		return operationID, e
	}
	c.gate.Lock()
	defer c.gate.Unlock()
	return c.applyLockedWithEnvelopeAndHook(items, nil, operationID, hook)
}

// ApplyWithOperationIDAndHookKeepBlobs 与 ApplyWithOperationIDAndHook 相同，
// 但**跳过孤立 blob 的隔离搬移**：删除的资产所引用的 blob 原样留在活动目录。
//
// 唯一的使用场景是软删除（资产回收站）：软删除的定义就是"元数据消失、内容保留、
// 可随时恢复"。走常规路径会在删除前判定引用——那一刻回收站记录尚未写入，
// 于是 blob 被判成孤立并搬进隔离区，恢复时拿到的是一条指向隔离区文件的资产行。
//
// 为什么用独立方法而不是给 Item 加标记位：标记位会被所有既有调用点传播、
// 也需要在事务中断恢复路径里一并判断；而"保留 blob"是整体语义，
// 不可能只对其中一条 item 生效。独立入口把这件事收在一个调用点上。
//
// 安全性：blob 不会被永久泄漏——回收站条目本身参与 CountBlobReferences 计数
// （见 AssetMutationRepo.CountBlobReferences），条目被 purged 后计数归零，
// 随后的 RemoveIfUnreferenced / 定时 blob-gc 会正常回收。
func (c *AssetMutationCoordinator) ApplyWithOperationIDAndHookKeepBlobs(operationID string, items []repository.AssetMutationItem, hook repository.MutationCompletionHook) (string, error) {
	if len(items) == 0 {
		return operationID, fmt.Errorf("%w: 资产操作不能为空", ErrValidation)
	}
	if e := c.supply.verifyIncoming(items); e != nil {
		return operationID, e
	}
	c.gate.Lock()
	defer c.gate.Unlock()
	return c.applyLockedWithEnvelopeAndHookKeepBlobs(items, nil, operationID, hook)
}

// ApplyWithOutbox 在资产完成事务中同时写入不可拆分的复制 operation outbox。
// 调用方应提供完整、已排序的 operation items；空清单不能建立复制记录。
func (c *AssetMutationCoordinator) ApplyWithOutbox(items []repository.AssetMutationItem, envelope repository.OperationEnvelope) error {
	return c.ApplyWithOutboxAndHook(items, envelope, nil)
}

// ApplyWithOutboxAndHook 在资产、operation outbox 与源端审计同一事务内完成。
func (c *AssetMutationCoordinator) ApplyWithOutboxAndHook(items []repository.AssetMutationItem, envelope repository.OperationEnvelope, hook repository.MutationCompletionHook) error {
	if len(items) == 0 || len(envelope.Items) == 0 {
		return fmt.Errorf("%w: 资产操作和 operation 清单不能为空", ErrValidation)
	}
	if envelope.OperationID == "" {
		envelope.OperationID = newOperationID()
	}
	if envelope.ItemCount == 0 {
		envelope.ItemCount = len(envelope.Items)
	}
	if e := c.supply.verifyIncoming(items); e != nil {
		return e
	}
	c.gate.Lock()
	defer c.gate.Unlock()
	_, err := c.applyLockedWithEnvelopeAndHook(items, &envelope, "", hook)
	return err
}

func (c *AssetMutationCoordinator) applyLocked(items []repository.AssetMutationItem) error {
	_, err := c.applyLockedWithID(items)
	return err
}

func (c *AssetMutationCoordinator) applyLockedWithID(items []repository.AssetMutationItem) (string, error) {
	return c.applyLockedWithEnvelope(items, nil)
}

func (c *AssetMutationCoordinator) applyLockedWithHook(items []repository.AssetMutationItem, hook repository.MutationCompletionHook) (string, error) {
	return c.applyLockedWithEnvelopeAndHook(items, nil, "", hook)
}

func (c *AssetMutationCoordinator) applyLockedWithEnvelope(items []repository.AssetMutationItem, envelope *repository.OperationEnvelope) (string, error) {
	return c.applyLockedWithEnvelopeAndID(items, envelope, "")
}

func (c *AssetMutationCoordinator) applyLockedWithEnvelopeAndID(items []repository.AssetMutationItem, envelope *repository.OperationEnvelope, operationID string) (string, error) {
	return c.applyLockedWithEnvelopeAndHook(items, envelope, operationID, nil)
}

func (c *AssetMutationCoordinator) applyLockedWithEnvelopeAndHook(items []repository.AssetMutationItem, envelope *repository.OperationEnvelope, operationID string, hook repository.MutationCompletionHook) (string, error) {
	return c.applyLockedInternal(items, envelope, operationID, hook, true)
}

// applyLockedWithEnvelopeAndHookKeepBlobs 是保留 blob 的提交路径，见
// ApplyWithOperationIDAndHookKeepBlobs 的说明。除"不做孤立隔离"外与前者完全一致：
// 同样走 intent 前置、快照、完成事务与失败回滚，不另建一套事务机制。
func (c *AssetMutationCoordinator) applyLockedWithEnvelopeAndHookKeepBlobs(items []repository.AssetMutationItem, envelope *repository.OperationEnvelope, operationID string, hook repository.MutationCompletionHook) (string, error) {
	return c.applyLockedInternal(items, envelope, operationID, hook, false)
}

// applyLockedInternal 是两条提交路径的共同实现。
//
// quarantineBlobs 为 true 时按既有语义把"删除后不再被引用"的 blob 搬进隔离区，
// 由完成后的快照清理统一回收；为 false 时完全跳过这一步，blob 保持在活动目录。
func (c *AssetMutationCoordinator) applyLockedInternal(items []repository.AssetMutationItem, envelope *repository.OperationEnvelope, operationID string, hook repository.MutationCompletionHook, quarantineBlobs bool) (string, error) {
	id := operationID
	if id == "" {
		id = newOperationID()
	}
	if envelope != nil {
		id = envelope.OperationID
	}
	for i := range items {
		items[i].OperationID = id
		items[i].Ordinal = i
	}
	gate, decisionErr := c.supply.prepare(items)
	if decisionErr != nil {
		return id, decisionErr
	}
	beginErr := c.mutations.Begin(id, items)
	if beginErr != nil {
		return id, beginErr
	}
	var entries []blobstore.QuarantineEntry
	if quarantineBlobs {
		var err error
		entries, err = c.stageUnreferenced(id, items)
		if err != nil {
			return id, c.rollbackUnrecordedStaging(id, entries, err)
		}
	}
	if err := c.mutations.MarkStaged(id, quarantineRecords(entries)); err != nil {
		if errors.Is(err, repository.ErrAssetMutationTransition) {
			return id, errors.Join(errAssetRecoveryPending, err)
		}
		return id, c.rollbackUnrecordedStaging(id, entries, err)
	}
	snapshot, err := c.blobs.CreateRollbackSnapshot(entries)
	if err != nil {
		return id, c.rollbackBeforeCompletion(id, entries, blobstore.RollbackSnapshot{}, err)
	}
	for _, entry := range entries {
		if err := c.mutations.MarkQuarantine(id, entry.Hash, "pending_gc", ""); err != nil {
			return id, c.rollbackBeforeCompletion(id, entries, snapshot, err)
		}
		if err := c.finalize(entry); err != nil {
			return id, c.rollbackBeforeCompletion(id, entries, snapshot, err)
		}
	}
	// 完成事务的钩子顺序：先做仓库存储配额权威复检，再执行调用方的附加
	// 元数据 / 审计钩子。越限时复检返回错误使整个事务回滚，附加状态一律不落库。
	hooks := make([]repository.MutationCompletionHook, 0, 2)
	if gate != nil {
		hooks = append(hooks, gate)
	}
	if c.quotaCheck != nil {
		hooks = append(hooks, func(tx *sqlx.Tx) error { return c.quotaCheck(tx, items) })
	}
	if hook != nil {
		hooks = append(hooks, hook)
	}
	if err := c.completeMutation(id, items, envelope, hooks...); err != nil {
		if !errors.Is(err, repository.ErrAssetMutationCommitUnconfirmed) {
			return id, c.rollbackBeforeCompletion(id, entries, snapshot, err)
		}
		// 仍在原写门内，独立于请求取消，只读回持久回执。
		// committing 与 completed 在同一事务，因此只有 staged 能证明此次完成事务未提交。
		ctx, cancel := context.WithTimeout(context.Background(), assetCompletionReadBudget)
		status, readErr := c.readCompletionStatus(ctx, id)
		cancel()
		switch {
		case readErr != nil:
			return id, errors.Join(errAssetCommitUnknown, err, fmt.Errorf("核对原提交回执：%w", readErr))
		case status == "staged":
			return id, c.rollbackBeforeCompletion(id, entries, snapshot, err)
		case status != "completed":
			return id, errors.Join(errAssetCommitUnknown, err, errors.New("原提交回执不在预期阶段"))
		}
	}
	if snapshot.OperationID != "" {
		if err := c.finalizeSnapshot(snapshot); err != nil {
			// 资产视图、outbox/receipt、实体版本和审计已经在同一事务提交。
			// 此后快照仅是冗余回滚副本，删除失败只能留给启动清理重试，
			// 不能再补偿回滚已发布的业务状态。
			for _, entry := range entries {
				_ = c.mutations.MarkQuarantine(id, entry.Hash, "pending_gc", err.Error())
			}
			return id, nil
		}
	}
	for _, entry := range entries {
		_ = c.mutations.MarkQuarantine(id, entry.Hash, "deleted", "")
	}
	return id, nil
}

func (c *AssetMutationCoordinator) rollbackBeforeCompletion(id string, entries []blobstore.QuarantineEntry, snapshot blobstore.RollbackSnapshot, cause error) error {
	if err := c.mutations.MarkRollingBack(id, cause.Error()); err != nil {
		// 无法取得非终态的恢复权限时，不触碰任何恢复材料。
		return errors.Join(cause, errAssetRecoveryPending, err)
	}
	if err := c.restoreEntries(entries, snapshot); err != nil {
		return errors.Join(cause, errAssetRecoveryPending, fmt.Errorf("无法恢复 blob：%w", err))
	}
	return c.finishRollback(id, entries, cause)
}

func (c *AssetMutationCoordinator) finishRollback(id string, entries []blobstore.QuarantineEntry, cause error) error {
	for _, entry := range entries {
		if err := c.mutations.MarkQuarantine(id, entry.Hash, "restored", cause.Error()); err != nil {
			return errors.Join(cause, errAssetRecoveryPending, err)
		}
	}
	if err := c.mutations.MarkRolledBack(id, cause.Error()); err != nil {
		return errors.Join(cause, errAssetRecoveryPending, err)
	}
	return cause
}

func (c *AssetMutationCoordinator) restoreEntries(entries []blobstore.QuarantineEntry, snapshot blobstore.RollbackSnapshot) error {
	if snapshot.OperationID != "" {
		return c.blobs.RestoreRollbackSnapshot(snapshot)
	}
	for _, entry := range entries {
		if err := c.blobs.Restore(entry); err != nil {
			return err
		}
	}
	return nil
}

func quarantineRecords(entries []blobstore.QuarantineEntry) []repository.BlobQuarantine {
	result := make([]repository.BlobQuarantine, 0, len(entries))
	for _, entry := range entries {
		result = append(result, repository.BlobQuarantine{OperationID: entry.OperationID, BlobHash: entry.Hash, QuarantinePath: entry.Path})
	}
	return result
}

// Put 按当前读门内的前镜像覆盖写入单个资产，避免并发覆盖使用陈旧引用计数。
func (c *AssetMutationCoordinator) Put(asset *repository.Asset) error {
	if asset == nil {
		return fmt.Errorf("%w: 资产不能为空", ErrValidation)
	}
	if e := c.supply.verifyIncoming([]repository.AssetMutationItem{{After: asset}}); e != nil {
		return e
	}
	c.gate.Lock()
	defer c.gate.Unlock()
	before, err := c.current(asset.RepositoryID, asset.Path)
	if err != nil {
		return err
	}
	return c.applyLocked([]repository.AssetMutationItem{{RepositoryID: asset.RepositoryID, Path: asset.Path, Before: before, After: asset}})
}

// PutWithCommitHook 在资产视图和调用方附加元数据同一事务完成后才对外可见。
func (c *AssetMutationCoordinator) PutWithCommitHook(asset *repository.Asset, hook repository.MutationCompletionHook) error {
	if asset == nil || hook == nil {
		return fmt.Errorf("%w: 资产或提交回调不能为空", ErrValidation)
	}
	if e := c.supply.verifyIncoming([]repository.AssetMutationItem{{After: asset}}); e != nil {
		return e
	}
	c.gate.Lock()
	defer c.gate.Unlock()
	before, err := c.current(asset.RepositoryID, asset.Path)
	if err != nil {
		return err
	}
	_, err = c.applyLockedWithHook([]repository.AssetMutationItem{{RepositoryID: asset.RepositoryID, Path: asset.Path, Before: before, After: asset}}, hook)
	return err
}

// Delete 按当前读门内的前镜像删除单个资产。
func (c *AssetMutationCoordinator) Delete(repositoryID int64, path string) error {
	c.gate.Lock()
	defer c.gate.Unlock()
	before, err := c.current(repositoryID, path)
	if err != nil {
		return err
	}
	if before == nil {
		return repository.ErrNotFound
	}
	return c.applyLocked([]repository.AssetMutationItem{{RepositoryID: repositoryID, Path: path, Before: before}})
}

// RemoveIfUnreferenced 清理失败发布留下的孤立活动 blob；有任一活动引用时保持不动。
func (c *AssetMutationCoordinator) RemoveIfUnreferenced(hash string) error {
	finish, ok := c.blobs.BeginUnreferencedRemoval(hash)
	if !ok {
		return nil
	}
	defer finish()
	c.gate.Lock()
	count, err := c.mutations.CountBlobReferences(hash)
	if err == nil && count == 0 {
		// 活跃证据保全对摘要构成删除预约：字节不得回收。
		count, err = c.mutations.CountActiveHoldReferences(hash)
	}
	c.gate.Unlock()
	if err != nil || count != 0 {
		return err
	}
	// 孤立删除预约已阻止同 hash 暂存写入；磁盘 IO 必须在元数据门外执行。
	return c.removeUnreferenced(hash)
}

func (c *AssetMutationCoordinator) current(repositoryID int64, path string) (*repository.Asset, error) {
	// AssetMutationRepo 只负责操作状态；读取当前资产经其底层数据库执行，避免另建连接。
	return c.mutations.GetAsset(repositoryID, path)
}

func (c *AssetMutationCoordinator) stageUnreferenced(id string, items []repository.AssetMutationItem) ([]blobstore.QuarantineEntry, error) {
	removed := make(map[string]int)
	added := make(map[string]int)
	for _, item := range items {
		beforeBlobHash := afterHash(item.Before)
		afterBlobHash := afterHash(item.After)
		if beforeBlobHash == afterBlobHash {
			continue
		}
		if beforeBlobHash != "" {
			removed[beforeBlobHash]++
		}
		if afterBlobHash != "" {
			added[afterBlobHash]++
		}
	}
	var entries []blobstore.QuarantineEntry
	for hash, removeCount := range removed {
		count, err := c.mutations.CountBlobReferences(hash)
		if err != nil {
			return entries, err
		}
		if count-removeCount+added[hash] != 0 {
			continue
		}
		entry, err := c.blobs.Stage(hash, id)
		if err != nil {
			return entries, err
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func afterHash(asset *repository.Asset) string {
	if asset == nil {
		return ""
	}
	return asset.BlobHash
}

func (c *AssetMutationCoordinator) rollbackUnrecordedStaging(id string, entries []blobstore.QuarantineEntry, cause error) error {
	// 还未调用完成事务，写门内持有实际移动清单；若清单尚未持久化，
	// 即使数据库刚失效也应按该清单还原，不等待无法重建清单的启动恢复。
	if err := c.restoreEntries(entries, blobstore.RollbackSnapshot{}); err != nil {
		return errors.Join(cause, errAssetRecoveryPending, err)
	}
	if err := c.mutations.MarkRollingBack(id, cause.Error()); err != nil {
		return errors.Join(cause, errAssetRecoveryPending, err)
	}
	return c.finishRollback(id, entries, cause)
}

// Recover 恢复进程崩溃时遗留的全部 intent，并重试已完成操作的快照清理。
func (c *AssetMutationCoordinator) Recover() error { return c.recover(false) }

// RecoverReceived 只恢复 standby 当前父流接收产生的 intent，不触碰旧角色留下的本地 intent。
func (c *AssetMutationCoordinator) RecoverReceived() error { return c.recover(true) }

func (c *AssetMutationCoordinator) recover(receivedOnly bool) error {
	c.gate.Lock()
	defer c.gate.Unlock()
	var incomplete []repository.AssetMutation
	var err error
	if receivedOnly {
		incomplete, err = c.mutations.GetIncompleteReceived()
	} else {
		incomplete, err = c.mutations.GetIncomplete()
	}
	if err != nil {
		return err
	}
	for _, op := range incomplete {
		if err := c.mutations.MarkRollingBack(op.ID, "进程恢复回滚未完成资产操作"); err != nil {
			return err
		}
		entries, err := c.mutations.ListQuarantine(op.ID)
		if err != nil {
			return err
		}
		staged := make([]blobstore.QuarantineEntry, 0, len(entries))
		for _, entry := range entries {
			if entry.Status == "staged" || entry.Status == "pending_gc" {
				staged = append(staged, blobstore.QuarantineEntry{OperationID: entry.OperationID, Hash: entry.BlobHash, Path: entry.QuarantinePath})
			}
		}
		if len(staged) > 0 {
			snapshot := c.blobs.RollbackSnapshot(op.ID)
			if _, err := os.Stat(snapshot.Path); err == nil {
				if err := c.restoreEntries(staged, snapshot); err != nil {
					return err
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			} else if err := c.restoreEntries(staged, blobstore.RollbackSnapshot{}); err != nil {
				return err
			}
			for _, entry := range staged {
				if err := c.mutations.MarkQuarantine(op.ID, entry.Hash, "restored", ""); err != nil {
					return err
				}
			}
		}
		if err := c.mutations.MarkRolledBack(op.ID, "进程恢复回滚未完成资产操作"); err != nil {
			return err
		}
	}
	pending, err := c.mutations.ListPendingQuarantine()
	if err != nil {
		return err
	}
	for _, entry := range pending {
		op, err := c.mutations.Get(entry.OperationID)
		if err != nil {
			return err
		}
		if op.Status != "completed" {
			continue
		}
		entries, err := c.mutations.ListQuarantine(entry.OperationID)
		if err != nil {
			return err
		}
		staged := make([]blobstore.QuarantineEntry, 0, len(entries))
		for _, item := range entries {
			staged = append(staged, blobstore.QuarantineEntry{OperationID: item.OperationID, Hash: item.BlobHash, Path: item.QuarantinePath})
		}
		snapshot := c.blobs.RollbackSnapshot(entry.OperationID)
		if _, err := os.Stat(snapshot.Path); err == nil {
			if err := c.finalizeSnapshot(snapshot); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		} else if c.quarantineEntriesGone(staged) {
			for _, item := range staged {
				if err := c.mutations.MarkQuarantine(item.OperationID, item.Hash, "deleted", ""); err != nil {
					return err
				}
			}
			continue
		} else {
			return errors.New("已完成资产操作的回滚快照缺失但隔离文件仍存在")
		}
		for _, item := range staged {
			if err := c.mutations.MarkQuarantine(item.OperationID, item.Hash, "deleted", ""); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *AssetMutationCoordinator) quarantineEntriesGone(entries []blobstore.QuarantineEntry) bool {
	for _, entry := range entries {
		if _, err := os.Stat(entry.Path); err == nil || !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

func newOperationID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		sequence := operationIDFallback.Add(1)
		for i := len(b) - 1; i >= 8; i-- {
			b[i] = byte(sequence)
			sequence >>= 8
		}
	}
	millis := uint64(time.Now().UnixMilli())
	for i := 5; i >= 0; i-- {
		b[i] = byte(millis)
		millis >>= 8
	}
	b[6] = b[6]&0x0f | 0x70
	b[8] = b[8]&0x3f | 0x80
	encoded := hex.EncodeToString(b[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:]
}

// NewOperationID 为尚未进入领域执行阶段的统一制品操作生成追踪标识。
func NewOperationID() string {
	return newOperationID()
}
