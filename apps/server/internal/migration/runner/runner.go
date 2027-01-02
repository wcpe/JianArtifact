// Package runner 异步执行迁移任务：按 plan 流式写入 hosted + blob，支持冲突策略与协作取消。
package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/netip"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/auditctx"
	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/migration/credential"
	"github.com/wcpe/jianartifact/apps/server/internal/migration/discover"
	"github.com/wcpe/jianartifact/apps/server/internal/migration/offline"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
	"github.com/wcpe/jianartifact/apps/server/internal/upstream"
)

// AssetWriter 写入目标 hosted 仓库（由 domain.AssetService 满足）。
type AssetWriter interface {
	Put(repoName, path string, r io.Reader, contentType string) (*repository.Asset, error)
	// PutWithTimestamps 在写入资产的同时将 created_at/updated_at 固定为源端时间（在线迁移保留源时间戳）；
	// sourceModified 为零值时行为等同 Put。
	PutWithTimestamps(repoName, path string, r io.Reader, contentType string, sourceModified time.Time) (*repository.Asset, error)
	// Exists 返回路径是否已存在。
	Exists(repoName, path string) (bool, error)
	// LoadPathSet 一次加载仓库全部路径集合（skip 策略批量预检，可返回 nil 表示不支持）。
	LoadPathSet(repoName string) (map[string]bool, error)
	// ImmutableRelease 返回仓库是否禁止迁移覆盖已有制品。
	ImmutableRelease(repoName string) (bool, error)
}

// RepoAdmin 确保目标 hosted 仓库存在。
type RepoAdmin interface {
	PreflightMigration([]domain.MigrationRepositorySpec) error
	EnsureMigrationRepository(domain.MigrationRepositorySpec) error
}

type migrationRollbackAdmin interface {
	RepoAdmin
	RepositoryExists(name string) (bool, error)
	DeleteMigrationRepository(name string) error
}

// TaskStore 任务读写。
type TaskStore interface {
	GetByID(id int64) (*repository.MigrationTask, error)
	UpdateStatus(id int64, status string, errMsg *string, setStarted, setFinished bool) error
	SaveCheckpoint(id int64, checkpointJSON string) error
	SaveReportMeta(id int64, reportJSON string) error
}

// Runner 后台执行器。
type Runner struct {
	tasks    TaskStore
	assets   AssetWriter
	repos    RepoAdmin
	importer domain.MigrationFormatImporter
	audit    *repository.AuditLogRepo
	// 离线目录持久化索引（可选）：就绪时枚举走索引
	offlineIndex *repository.OfflineIndexRepo
	// 私有候选准入：获准格式 hosted 写回逐项接收，principalFn 按任务发起人还原主体。
	admission   *domain.AdmissionService
	srcVersion  string
	principalFn func(task *repository.MigrationTask) (*auth.Principal, error)
	// onlineHTTP 是在线 Nexus 列表与下载共用的安全出站客户端。
	onlineHTTP       *upstream.Client
	credentialSealer *credential.Sealer

	mu      sync.Mutex
	running map[int64]context.CancelFunc
	// 任务级互斥：同一 task 不并发跑两次
	locks sync.Map // int64 -> *sync.Mutex
}

// New 构造 Runner。
func New(tasks TaskStore, assets AssetWriter, repos RepoAdmin) *Runner {
	return &Runner{
		tasks:      tasks,
		assets:     assets,
		repos:      repos,
		running:    make(map[int64]context.CancelFunc),
		onlineHTTP: upstream.NewClient(5 * time.Minute),
	}
}

// SetOnlineHTTP 在启动任务前替换在线迁移出站客户端，测试可传 NewTestClient。
func (r *Runner) SetOnlineHTTP(client *upstream.Client) {
	if client == nil {
		client = upstream.NewClient(5 * time.Minute)
	}
	r.onlineHTTP = client
}

// SetCredentialSealer 注入 online REST 任务认证的 AES-256-GCM 密封器。
func (r *Runner) SetCredentialSealer(sealer *credential.Sealer) { r.credentialSealer = sealer }

// SetOfflineIndex 注入离线索引（可空）。
func (r *Runner) SetOfflineIndex(idx *repository.OfflineIndexRepo) {
	r.offlineIndex = idx
}

// SetFormatImporter 注入需要协议元数据的格式迁移器。
func (r *Runner) SetFormatImporter(importer domain.MigrationFormatImporter) {
	r.importer = importer
}

// SetAdmission 装配私有候选准入与发起人主体构造。
// principalFn 按任务发起人还原主体；返回错误即暂停该项写回。
func (r *Runner) SetAdmission(a *domain.AdmissionService, sourceVersion string, principalFn func(task *repository.MigrationTask) (*auth.Principal, error)) {
	r.admission, r.srcVersion, r.principalFn = a, sourceVersion, principalFn
}

// SetAuditLogRepo 注入异步迁移结果审计仓储；nil 表示不记录，保持测试与旧装配兼容。
func (r *Runner) SetAuditLogRepo(audit *repository.AuditLogRepo) { r.audit = audit }

// StartAsync 实现 domain.MigrationRunner：后台 goroutine 执行。
func (r *Runner) StartAsync(taskID int64) {
	go r.run(taskID)
}

// Preflight 在任务状态改为 running 前校验计划，不写入仓库或资产。
func (r *Runner) Preflight(task *repository.MigrationTask) error {
	plan, err := migrationPlan(task)
	if err != nil {
		return err
	}
	_, err = r.topology(plan, false)
	return err
}

// Finalize 对 completed 任务同步做增量：再枚举源，仅复制目标不存在的路径，写入 report.delta。
// finalizeLockBudget 是收尾窗口等锁上界：工作者写 completed 后、放锁前的尾部窗口
// 只有毫秒级，3 秒余量足够覆盖；真正执行中的任务在预算内依旧拿不到锁，拒绝语义不变。
const finalizeLockBudget = 3 * time.Second
const finalizeLockPoll = 25 * time.Millisecond

// acquireTaskLock 在有界预算内等待任务锁释放。返回 true 表示已持锁。
func (r *Runner) acquireTaskLock(taskID int64, budget, poll time.Duration) bool {
	lk := r.taskLock(taskID)
	if lk.TryLock() {
		return true
	}
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		time.Sleep(poll)
		if lk.TryLock() {
			return true
		}
	}
	return false
}

func (r *Runner) Finalize(ctx context.Context, taskID int64) error {
	// 收尾窗口竞态：工作者写 completed 状态先于释放任务锁，紧随其后的 Finalize
	// 用裸 TryLock 会把「刚完成」误判为「执行中」。给一段有界等待——真正执行中的
	// 任务在预算内依旧拿不到锁，拒绝语义不变。
	lk := r.taskLock(taskID)
	if !r.acquireTaskLock(taskID, finalizeLockBudget, finalizeLockPoll) {
		return fmt.Errorf("任务 %d 正在执行", taskID)
	}
	defer lk.Unlock()

	task, err := r.tasks.GetByID(taskID)
	if err != nil {
		return err
	}
	if task.Status != repository.MigrationStatusCompleted {
		return fmt.Errorf("仅 completed 可 finalize，当前 %s", task.Status)
	}

	plan, err := migrationPlan(task)
	if err != nil {
		return err
	}
	src, err := openOfflineSource(task)
	if err != nil {
		return err
	}
	if src != nil {
		defer src.Close()
	}
	if _, err := r.topology(plan, true); err != nil {
		return err
	}
	items, err := r.enumerate(ctx, task, src, nil)
	if err != nil {
		return err
	}
	orderMigrationItems(items)
	var copied, skipped int64
	for _, item := range items {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		exists, err := r.assets.Exists(item.Repo, item.Path)
		if err != nil {
			return err
		}
		if exists {
			skipped++
			continue
		}
		if err := r.importItem(ctx, item, task); err != nil {
			return err
		}
		copied++
	}
	report := loadReport(task.ReportJSON)
	// delta 累计而非覆盖：并发到达的第二次增量在拿到锁后会重扫（多半一无所获），
	// 直接覆盖会把上一次真实增量抹成 0；累加保持「finalize 累计新搬了多少」口径。
	var prevDelta struct {
		Copied  int64 `json:"copied"`
		Skipped int64 `json:"skipped"`
	}
	var prevRaw struct {
		Delta json.RawMessage `json:"delta"`
	}
	_ = json.Unmarshal([]byte(task.ReportJSON), &prevRaw)
	if len(prevRaw.Delta) > 0 {
		_ = json.Unmarshal(prevRaw.Delta, &prevDelta)
	}
	raw := map[string]interface{}{
		"copied":   report.Copied,
		"skipped":  report.Skipped,
		"failed":   report.Failed,
		"failures": report.Failures,
		"delta": map[string]interface{}{
			"copied":  prevDelta.Copied + copied,
			"skipped": prevDelta.Skipped + skipped,
		},
	}
	return r.tasks.SaveReportMeta(taskID, mustJSON(raw))
}

// Cancel 协作取消：取消 context；若未在跑则无操作。
func (r *Runner) Cancel(taskID int64) {
	r.mu.Lock()
	cancel, ok := r.running[taskID]
	r.mu.Unlock()
	if ok && cancel != nil {
		cancel()
	}
}

func (r *Runner) taskLock(id int64) *sync.Mutex {
	v, _ := r.locks.LoadOrStore(id, &sync.Mutex{})
	return v.(*sync.Mutex)
}

func (r *Runner) run(taskID int64) {
	lk := r.taskLock(taskID)
	if !lk.TryLock() {
		log.Printf("迁移任务 %d 已在执行，跳过", taskID)
		return
	}
	defer lk.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	r.running[taskID] = cancel
	r.mu.Unlock()
	defer func() {
		cancel()
		r.mu.Lock()
		delete(r.running, taskID)
		r.mu.Unlock()
	}()

	task, err := r.tasks.GetByID(taskID)
	if err != nil {
		log.Printf("迁移任务 %d 加载失败：%v", taskID, err)
		return
	}
	if task.Status != repository.MigrationStatusRunning {
		log.Printf("迁移任务 %d 状态为 %s，跳过执行", taskID, task.Status)
		return
	}
	plan, err := migrationPlan(task)
	if err != nil {
		r.fail(taskID, err.Error(), loadReport(task.ReportJSON))
		return
	}
	src, err := openOfflineSource(task)
	if err != nil {
		r.fail(taskID, err.Error(), loadReport(task.ReportJSON))
		return
	}
	if src != nil {
		defer src.Close()
	}
	createdRepos, err := r.plannedNewRepositories(plan)
	if err != nil {
		r.fail(taskID, err.Error(), loadReport(task.ReportJSON))
		return
	}
	if _, err := r.topology(plan, true); err != nil {
		r.failAfterRollback(taskID, err.Error(), loadReport(task.ReportJSON), createdRepos)
		return
	}

	report := loadReport(task.ReportJSON)
	cp := loadCheckpoint(task.CheckpointJSON)

	// plan 估算作为枚举阶段分母（发现时已统计过）
	var planEst int64
	if task.PlanJSON != "" && task.PlanJSON != "{}" {
		var plan discover.Plan
		if json.Unmarshal([]byte(task.PlanJSON), &plan) == nil {
			for _, pr := range plan.Repositories {
				planEst += pr.EstimatedAssets
			}
		}
	}

	// 时间节流写 report：约 300ms，前端 1s 轮询几乎每帧有变化
	lastFlush := time.Time{}
	flushReport := func(force bool) {
		now := time.Now()
		if !force && !lastFlush.IsZero() && now.Sub(lastFlush) < 300*time.Millisecond {
			return
		}
		lastFlush = now
		_ = r.tasks.SaveReportMeta(taskID, mustJSON(report))
	}

	// 枚举：写 phase + 中间 found（字段始终写入 JSON，便于前端）
	report.Phase = "enumerating"
	report.Found = 0
	report.Processed = 0
	report.Total = planEst
	report.Message = "正在枚举源…"
	report.Percent = 0
	flushReport(true)
	log.Printf("迁移任务 %d：正在枚举源…", taskID)

	items, err := r.enumerate(ctx, task, src, func(found int64, repo string) {
		report.Found = found
		if planEst > 0 {
			report.Total = planEst
			// 枚举阶段占总进度 0–50%
			report.Percent = int(min64(50, found*50/planEst))
		} else if found > 0 {
			report.Total = found
			report.Percent = int(min64(45, 5+found/10))
		}
		if repo != "" {
			report.Message = "枚举中：" + repo + "（已发现 " + itoa(found) + "）"
			report.CurrentRepo = repo
		} else {
			report.Message = "枚举中…（已发现 " + itoa(found) + "）"
		}
		flushReport(false)
	})
	if err != nil {
		r.failAfterRollback(taskID, fmt.Sprintf("枚举源失败：%v", err), report, createdRepos)
		return
	}
	orderMigrationItems(items)
	nItems := int64(len(items))
	report.Phase = "copying"
	report.Found = nItems
	report.Total = nItems
	report.Processed = 0
	report.Percent = 50
	report.Message = "枚举完成，开始处理 " + itoa(nItems) + " 项"
	report.CurrentRepo = ""
	flushReport(true)
	log.Printf("迁移任务 %d：枚举完成 items=%d，开始搬运", taskID, len(items))

	// 从 checkpoint 跳过已完成项
	done := map[string]bool{}
	for _, k := range cp.Done {
		done[k] = true
	}

	// skip/fail：按仓预加载路径集合，避免 N 次 Exists 查询
	pathCache := map[string]map[string]bool{}
	pathExists := func(repo, path string) (bool, error) {
		if set, ok := pathCache[repo]; ok {
			return set[path], nil
		}
		set, err := r.assets.LoadPathSet(repo)
		if err != nil {
			return false, err
		}
		if set == nil {
			// 不支持批量：回退单查
			return r.assets.Exists(repo, path)
		}
		pathCache[repo] = set
		return set[path], nil
	}

	const flushEvery = 20
	dirty := 0
	flushCP := func(force bool) {
		if !force && dirty < flushEvery {
			flushReport(false)
			return
		}
		_ = r.tasks.SaveCheckpoint(taskID, mustJSON(cp))
		flushReport(true)
		dirty = 0
	}

	processed := int64(0)
	for _, item := range items {
		select {
		case <-ctx.Done():
			msg := "用户取消"
			report.Message = msg
			flushCP(true)
			_ = r.tasks.UpdateStatus(taskID, repository.MigrationStatusCancelled, &msg, false, true)
			return
		default:
		}
		key := item.Repo + "\x00" + item.Path
		if done[key] {
			processed++
			report.Processed = processed
			if nItems > 0 {
				report.Percent = 50 + int(processed*50/nItems)
			}
			continue
		}

		report.CurrentRepo = item.Repo
		exists, err := pathExists(item.Repo, item.Path)
		if err != nil {
			report.Failed++
			flushCP(true)
			r.failAfterRollback(taskID, err.Error(), report, createdRepos)
			return
		}
		switch task.ConflictPolicy {
		case repository.MigrationConflictSkip:
			if exists {
				report.Skipped++
				done[key] = true
				cp.Done = append(cp.Done, key)
				processed++
				report.Processed = processed
				if nItems > 0 {
					report.Percent = 50 + int(processed*50/nItems)
				}
				report.Message = "跳过已存在 " + itoa(report.Skipped) + " / 处理 " + itoa(processed) + "/" + itoa(nItems)
				dirty++
				flushCP(false)
				continue
			}
		case repository.MigrationConflictFail:
			if exists {
				report.Failed++
				report.Failures = appendLimited(report.Failures, failEntry(item, "目标路径已存在"))
				flushCP(true)
				r.failAfterRollback(taskID, fmt.Sprintf("冲突：%s/%s", item.Repo, item.Path), report, createdRepos)
				return
			}
		case repository.MigrationConflictOverwrite:
			if exists {
				immutable, immutableErr := r.assets.ImmutableRelease(item.Repo)
				if immutableErr != nil {
					report.Failed++
					flushCP(true)
					r.failAfterRollback(taskID, immutableErr.Error(), report, createdRepos)
					return
				}
				if immutable {
					report.Failed++
					report.Failures = appendLimited(report.Failures, failEntry(item, "不可变 Release 不允许覆盖"))
					flushCP(true)
					r.failAfterRollback(taskID, fmt.Sprintf("不可变 Release 冲突：%s/%s", item.Repo, item.Path), report, createdRepos)
					return
				}
			}
		}

		report.Message = "写入 " + item.Repo + "（已复制 " + itoa(report.Copied) + "）"
		if err := r.importItem(ctx, item, task); err != nil {
			report.Failed++
			report.Failures = appendLimited(report.Failures, failEntry(item, err.Error()))
			flushCP(true)
			r.failAfterRollback(taskID, fmt.Sprintf("写入 %s/%s：%v", item.Repo, item.Path, err), report, createdRepos)
			return
		}
		// overwrite 时同步缓存
		if set, ok := pathCache[item.Repo]; ok {
			set[item.Path] = true
		}
		report.Copied++
		done[key] = true
		cp.Done = append(cp.Done, key)
		processed++
		report.Processed = processed
		if nItems > 0 {
			report.Percent = 50 + int(processed*50/nItems)
		}
		dirty++
		flushCP(false)
	}

	// 完成
	report.Phase = "completed"
	report.Message = "完成：复制 " + itoa(report.Copied) + "，跳过 " + itoa(report.Skipped) + "，失败 " + itoa(report.Failed)
	report.CurrentRepo = ""
	report.Percent = 100
	report.Processed = nItems
	_ = r.tasks.SaveReportMeta(taskID, mustJSON(report))
	_ = r.tasks.SaveCheckpoint(taskID, mustJSON(checkpoint{Done: cp.Done, Complete: true}))
	_ = r.tasks.UpdateStatus(taskID, repository.MigrationStatusCompleted, nil, false, true)
	r.auditResult(task, repository.MigrationStatusCompleted, false)
	log.Printf("迁移任务 %d 完成：copied=%d skipped=%d failed=%d", taskID, report.Copied, report.Skipped, report.Failed)
}

func (r *Runner) fail(taskID int64, msg string, report *execReport) {
	r.failWithRollback(taskID, msg, report, false)
}

func (r *Runner) failWithRollback(taskID int64, msg string, report *execReport, rollback bool) {
	_ = r.tasks.SaveReportMeta(taskID, mustJSON(report))
	_ = r.tasks.UpdateStatus(taskID, repository.MigrationStatusFailed, &msg, false, true)
	if task, err := r.tasks.GetByID(taskID); err == nil {
		r.auditResult(task, repository.MigrationStatusFailed, rollback)
	} else {
		log.Printf("迁移任务 %d 读取失败，无法写结果审计：%v", taskID, err)
	}
	log.Printf("迁移任务 %d 失败：%s", taskID, msg)
}

func (r *Runner) failAfterRollback(taskID int64, msg string, report *execReport, names []string) {
	if err := r.rollbackCreatedRepositories(names); err != nil {
		msg += "；回滚本轮仓库失败：" + err.Error()
	}
	r.failWithRollback(taskID, msg, report, len(names) > 0)
}

func (r *Runner) auditResult(task *repository.MigrationTask, result string, rollback bool) {
	if r.audit == nil || task == nil {
		return
	}
	var userID *int64
	if task.InitiatorUserID.Valid {
		id := task.InitiatorUserID.Int64
		userID = &id
	}
	detail := fmt.Sprintf("taskId=%d result=%s rollback=%t", task.ID, result, rollback)
	if err := r.audit.Insert(repository.AuditLogEntry{
		TS:         time.Now().UTC().Format(time.RFC3339Nano),
		Actor:      task.InitiatorUsername,
		Action:     "migration.result",
		EntityType: "migration",
		EntityKey:  itoa(task.ID),
		Detail:     detail,
		Result:     result,
		UserID:     userID,
		AuthSource: task.InitiatorAuthSource,
	}); err != nil {
		log.Printf("迁移任务 %d 结果审计写入失败：%v", task.ID, err)
	}
}

func (r *Runner) plannedNewRepositories(plan discover.Plan) ([]string, error) {
	admin, ok := r.repos.(migrationRollbackAdmin)
	if !ok {
		return nil, nil
	}
	var names []string
	for _, spec := range plan.Repositories {
		exists, err := admin.RepositoryExists(spec.Name)
		if err != nil {
			return nil, err
		}
		if !exists {
			names = append(names, spec.Name)
		}
	}
	return names, nil
}

func (r *Runner) rollbackCreatedRepositories(names []string) error {
	admin, ok := r.repos.(migrationRollbackAdmin)
	if !ok {
		return nil
	}
	for i := len(names) - 1; i >= 0; i-- {
		if err := admin.DeleteMigrationRepository(names[i]); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
	}
	return nil
}

// sourceItem 待复制的一项。
type sourceItem struct {
	Repo   string
	Path   string
	Format string
	Open   func() (io.ReadCloser, error)
	// SourceModified 源端最后修改时间（在线迁移从 Nexus lastModified/blobCreated 解析）；
	// 离线或缺失时间戳时为零值，调用方据此回退到 Put 的本地时间语义。
	SourceModified time.Time
}

func orderMigrationItems(items []sourceItem) {
	positions := make([]int, 0)
	cargoItems := make([]sourceItem, 0)
	for i, item := range items {
		if item.Format == "cargo" {
			positions = append(positions, i)
			cargoItems = append(cargoItems, item)
		}
	}
	sort.SliceStable(cargoItems, func(i, j int) bool {
		return cargoMigrationOrder(cargoItems[i]) < cargoMigrationOrder(cargoItems[j])
	})
	for i, position := range positions {
		items[position] = cargoItems[i]
	}
}

func cargoMigrationOrder(item sourceItem) int {
	if item.Format != "cargo" {
		return 0
	}
	path := strings.Trim(item.Path, "/")
	if strings.HasPrefix(path, "cargo/crates/") || strings.HasPrefix(path, "api/v1/crates/") {
		return 0
	}
	return 1
}

// importItem 写回一个迁移制品。获准格式的 hosted 目标先经私有候选准入
// 接收：封存→完整性裁定→提升净字节进格式导入器，发布回执与资产同事务写入。
func (r *Runner) importItem(ctx context.Context, item sourceItem, task *repository.MigrationTask) error {
	var candRow repository.AdmissionCandidateRow
	var candP *auth.Principal
	open := func() (io.ReadCloser, error) {
		rc, err := item.Open()
		if err != nil {
			return nil, err
		}
		return r.admissionWrap(ctx, item, task, rc, &candRow, &candP)
	}
	commit := func() domain.AdmissionCommit {
		if candRow.OperationID == "" {
			return nil
		}
		return r.admission.BindCommit(ctx, candP, candRow)
	}
	var err error
	switch item.Format {
	case "pypi", "nuget", "cargo", "docker":
		if r.importer == nil {
			return fmt.Errorf("%w: %s 迁移器未配置", domain.ErrValidation, item.Format)
		}
		rc, e := open()
		if e != nil {
			return e
		}
		defer func() { _ = rc.Close() }()
		_, err = r.importer.ImportMigrationAsset(domain.MigrationAsset{
			Commit:         commit(),
			Repository:     item.Repo,
			Format:         item.Format,
			SourcePath:     item.Path,
			Body:           rc,
			SourceModified: item.SourceModified,
		})
	case "gomod":
		return fmt.Errorf("%w: %s 迁移尚未支持安全导入", domain.ErrValidation, item.Format)
	default:
		rc, e := open()
		if e != nil {
			return e
		}
		defer func() { _ = rc.Close() }()
		// 在线迁移保留源资产时间戳：把从 Nexus 解析的源端时间回填到 created_at/updated_at。
		if hook := commit(); hook != nil {
			writer, ok := r.assets.(interface {
				PutAdmitted(string, string, io.Reader, time.Time, domain.AdmissionCommit) error
			})
			if !ok {
				return domain.ErrAdmissionUnavailable
			}
			return writer.PutAdmitted(item.Repo, item.Path, rc, item.SourceModified, hook)
		}
		_, err = r.assets.PutWithTimestamps(item.Repo, item.Path, rc, "application/octet-stream", item.SourceModified)
	}
	return err
}

// admissionAssetLookup 准入所需的仓库查询能力（由 AssetServiceAdapter 满足）。
type admissionAssetLookup interface {
	RepoByName(name string) (*repository.Repository, error)
}

// admissionWrap 把获准格式的 hosted 写回字节先送入私有候选：返回提升后的净字节。
// 装配准入后，缺少主体、格式不一致或目标无效一律拒绝。
func (r *Runner) admissionWrap(ctx context.Context, item sourceItem, task *repository.MigrationTask, rc io.ReadCloser, rowOut *repository.AdmissionCandidateRow, pOut **auth.Principal) (io.ReadCloser, error) {
	if r.admission == nil {
		return rc, nil
	}
	defer rc.Close()
	if task == nil || r.principalFn == nil {
		return nil, domain.ErrAdmissionUnavailable
	}
	lk, ok := r.assets.(admissionAssetLookup)
	if !ok {
		return nil, domain.ErrAdmissionUnavailable
	}
	repo, err := lk.RepoByName(item.Repo)
	if err != nil || repo == nil || repo.Type != "hosted" || !domain.AdmissionFormatAllowed(repo.Format) || (item.Format != "" && item.Format != repo.Format) {
		return nil, domain.ErrAdmissionForbidden
	}
	// 安全治理 §3.6：每次提升复核原发起人身份与权限；无法证明可放行时拒绝。
	p, err := r.principalFn(task)
	if err != nil {
		return nil, err
	}
	src := auditctx.Source{
		RequestID:          fmt.Sprintf("migration-%d", task.ID),
		ClientIP:           netip.MustParseAddr("127.0.0.1"),
		ProxyTrust:         auditctx.ProxyTrustDirect,
		SourceTrustVersion: r.srcVersion,
	}
	row, err := r.admission.IntakeInternalCandidate(ctx, p, src, repo.ID, strings.Trim(item.Path, "/"), "application/octet-stream", rc)
	if err != nil {
		return nil, err
	}
	prc, _, err := r.admission.PromoteBytes(ctx, row)
	if err != nil {
		return nil, err
	}
	*rowOut, *pOut = row, p
	return prc, nil
}

func (r *Runner) enumerate(ctx context.Context, task *repository.MigrationTask, src *offline.Source, onProg discover.EnumProgress) ([]sourceItem, error) {
	var plan discover.Plan
	if task.PlanJSON != "" && task.PlanJSON != "{}" {
		if err := json.Unmarshal([]byte(task.PlanJSON), &plan); err != nil {
			return nil, fmt.Errorf("解析 plan：%w", err)
		}
	}
	var cfg map[string]any
	_ = json.Unmarshal([]byte(task.SourceConfig), &cfg)
	cfg, err := discover.PersistedSourceConfig(task.SourceType, cfg)
	if err != nil {
		return nil, errors.New("迁移任务来源配置无效")
	}

	urlStr := ""
	if task.SourceType == repository.MigrationSourceOnlineREST {
		if directURL, ok := cfg["url"].(string); ok {
			urlStr = directURL
		} else {
			ref, _ := cfg["sourceRef"].(string)
			resolved, err := discover.ResolveSourceRef(ref)
			if err != nil {
				return nil, err
			}
			urlStr = resolved
		}
	}

	switch task.SourceType {
	case repository.MigrationSourceOfflineBundle:
		return enumerateOfflineBundle(ctx, src, plan)
	case repository.MigrationSourceOfflineDir:
		return r.enumerateOfflineDir(ctx, src, plan, onProg)
	case repository.MigrationSourceOnlineREST:
		auth, err := r.sourceAuth(task)
		if err != nil {
			return nil, err
		}
		// allowPrivateSource 仅当用户在来源中显式声明可信内网站时放行，默认用安全出站客户端。
		client := r.onlineHTTP
		if allowPriv, _ := cfg["allowPrivateSource"].(bool); allowPriv {
			client = upstream.NewClientWithPolicy(5*time.Minute, true)
		}
		return enumerateOnlineREST(ctx, client, urlStr, auth, plan, onProg)
	default:
		return nil, fmt.Errorf("不支持的 sourceType %s", task.SourceType)
	}
}

func (r *Runner) sourceAuth(task *repository.MigrationTask) (credential.SourceAuth, error) {
	if task.CredentialRef.Valid && task.CredentialRef.String != "" {
		raw, err := resolveCred(task.CredentialRef.String)
		if err != nil {
			return credential.SourceAuth{}, err
		}
		return credential.FromLegacy(raw), nil
	}
	if !task.SourceAuthType.Valid || task.SourceAuthType.String == "" {
		return credential.SourceAuth{Type: credential.TypeAnonymous}, nil
	}
	if task.SourceAuthType.String == credential.TypeAnonymous {
		return credential.SourceAuth{Type: credential.TypeAnonymous}, nil
	}
	if r.credentialSealer == nil || len(task.SourceAuthCiphertext) == 0 {
		return credential.SourceAuth{}, errors.New("迁移任务认证材料不可用")
	}
	auth, err := r.credentialSealer.Open(task.SourceAuthCiphertext, domain.MigrationCredentialAAD(task))
	if err != nil || auth.Type != task.SourceAuthType.String {
		return credential.SourceAuth{}, errors.New("迁移任务认证材料不可用")
	}
	return auth, nil
}

// 每次启动、续传与最终增量都重新授权，枚举和延迟读取共用同一个目录句柄。
func openOfflineSource(task *repository.MigrationTask) (*offline.Source, error) {
	if task.SourceType != repository.MigrationSourceOfflineBundle && task.SourceType != repository.MigrationSourceOfflineDir {
		return nil, nil
	}
	var cfg struct{ Path string }
	if json.Unmarshal([]byte(task.SourceConfig), &cfg) != nil {
		return nil, offline.ErrSource
	}
	return offline.Open(cfg.Path)
}

func offlineItem(src *offline.Source, name, format, asset, relative string) sourceItem {
	return sourceItem{Repo: name, Path: asset, Format: format, Open: func() (io.ReadCloser, error) {
		return src.File(relative)
	}}
}

func offlineFormats(plan discover.Plan, fallback string) (map[string]string, error) {
	formats := map[string]string{}
	for _, r := range plan.Repositories {
		if r.MigrationMode != "" && r.MigrationMode != "assets" {
			continue
		}
		if !offline.Segment(r.Name) {
			return nil, offline.ErrSource
		}
		formats[r.Name] = r.Format
		if r.Format == "" {
			formats[r.Name] = fallback
		}
	}
	return formats, nil
}

func enumerateOfflineBundle(ctx context.Context, src *offline.Source, plan discover.Plan) ([]sourceItem, error) {
	formats, err := offlineFormats(plan, "raw")
	if err != nil || len(formats) == 0 {
		return nil, err
	}
	var items []sourceItem
	err = src.Walk(ctx, "content", func(name string) error {
		repo, asset, ok := strings.Cut(strings.TrimPrefix(name, "content/"), "/")
		if format, selected := formats[repo]; ok && selected {
			items = append(items, offlineItem(src, repo, format, asset, name))
		}
		return nil
	})
	return items, err
}

func (r *Runner) enumerateOfflineDir(ctx context.Context, src *offline.Source, plan discover.Plan, onProg discover.EnumProgress) ([]sourceItem, error) {
	formats, err := offlineFormats(plan, "maven")
	if err != nil || len(formats) == 0 {
		return nil, err
	}
	var items []sourceItem
	appendItem := func(repo, asset, relative string) {
		items = append(items, offlineItem(src, repo, formats[repo], asset, relative))
		if onProg != nil {
			onProg(int64(len(items)), repo)
		}
	}
	if r.offlineIndex != nil {
		if used, err := r.enumerateFromOfflineIndex(ctx, src, formats, appendItem); used || err != nil {
			return items, err
		}
	}
	content, isBlob, err := src.BlobDir()
	if err != nil {
		return nil, err
	}
	if isBlob {
		err = src.WalkBlobs(ctx, content, func(b offline.Blob, valid bool) error {
			if valid && formats[b.Repo] != "" {
				appendItem(b.Repo, b.Asset, b.Bytes)
			}
			return nil
		})
		return items, err
	}
	repos, err := src.Repositories()
	if err != nil {
		return nil, err
	}
	for name := range formats {
		dir, err := src.Content(repos, name)
		if err != nil {
			return nil, err
		}
		err = src.Walk(ctx, dir, func(file string) error {
			asset := strings.TrimPrefix(file, dir+"/")
			if dir == path.Join(repos, name) && (asset == ".format" || asset == ".type") {
				return nil
			}
			appendItem(name, asset, file)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return items, nil
}

// 旧索引保存的是绝对路径。必须按本次来源重新定位并核实属性和内容配对。
func (r *Runner) enumerateFromOfflineIndex(ctx context.Context, src *offline.Source, formats map[string]string, emit func(string, string, string)) (bool, error) {
	meta, err := r.offlineIndex.Get(src.Key)
	if errors.Is(err, repository.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if meta.Status != repository.OfflineIndexReady {
		return false, nil
	}
	repos := make([]string, 0, len(formats))
	for name := range formats {
		repos = append(repos, name)
	}
	entries, err := r.offlineIndex.ListEntries(src.Key, repos)
	if err != nil {
		return true, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return true, err
		}
		if _, ok := formats[entry.Repo]; !ok {
			continue
		}
		prop, err := src.Relative(entry.PropPath)
		if err != nil {
			return true, err
		}
		data, err := src.Relative(entry.BytesPath)
		if err != nil {
			return true, err
		}
		b, valid, err := src.BlobAt(prop)
		if err != nil || !valid || b.Bytes != data || b.Repo != entry.Repo || b.Asset != entry.AssetPath {
			return true, errors.New("离线索引与当前来源不一致，请重建索引")
		}
		emit(b.Repo, b.Asset, b.Bytes)
	}
	return true, nil
}

type checkpoint struct {
	Done     []string `json:"done"`
	Complete bool     `json:"complete,omitempty"`
}

type execReport struct {
	Copied  int64 `json:"copied"`
	Skipped int64 `json:"skipped"`
	Failed  int64 `json:"failed"`
	// Phase：enumerating | copying | completed（不 omitempty，前端始终可读）
	Phase string `json:"phase"`
	// Found：枚举阶段已发现条数
	Found int64 `json:"found"`
	// Processed：搬运阶段已处理条数
	Processed int64 `json:"processed"`
	// Total：估算或总数（进度分母）
	Total int64 `json:"total"`
	// Percent：0–100 综合进度
	Percent int `json:"percent"`
	// Message：人类可读阶段说明
	Message string `json:"message"`
	// CurrentRepo：当前处理仓库
	CurrentRepo string                   `json:"currentRepo"`
	Failures    []map[string]interface{} `json:"failures,omitempty"`
}

func itoa(n int64) string {
	return fmt.Sprintf("%d", n)
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func loadCheckpoint(s string) checkpoint {
	var c checkpoint
	if s == "" || s == "{}" {
		return c
	}
	_ = json.Unmarshal([]byte(s), &c)
	return c
}

func loadReport(s string) *execReport {
	r := &execReport{}
	if s == "" || s == "{}" {
		return r
	}
	_ = json.Unmarshal([]byte(s), r)
	return r
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func failEntry(item sourceItem, msg string) map[string]interface{} {
	return map[string]interface{}{"repo": item.Repo, "path": item.Path, "error": msg}
}

func appendLimited(list []map[string]interface{}, item map[string]interface{}) []map[string]interface{} {
	const max = 50
	if len(list) >= max {
		return list
	}
	return append(list, item)
}

func migrationPlan(task *repository.MigrationTask) (discover.Plan, error) {
	plan := discover.Plan{}
	if task == nil || task.PlanJSON == "" || task.PlanJSON == "{}" {
		return plan, nil
	}
	if err := json.Unmarshal([]byte(task.PlanJSON), &plan); err != nil {
		return discover.Plan{}, fmt.Errorf("解析 plan：%w", err)
	}
	return plan, nil
}

// topology 先校验全量计划，再按 hosted/proxy、group 的顺序创建目标仓库。
// 这样 group 永远不会在其成员之前出现，也避免错误计划先写入部分资产。
func (r *Runner) topology(plan discover.Plan, create bool) ([]domain.MigrationRepositorySpec, error) {
	specs, err := migrationTopologySpecs(plan)
	if err != nil {
		return nil, err
	}
	if err := r.repos.PreflightMigration(specs); err != nil {
		return nil, err
	}
	if !create {
		return specs, nil
	}
	for _, spec := range specs {
		if spec.Type == "group" {
			continue
		}
		if err := r.repos.EnsureMigrationRepository(spec); err != nil {
			return nil, fmt.Errorf("创建仓库 %s 失败：%w", spec.Name, err)
		}
	}
	groups := make(map[string]domain.MigrationRepositorySpec, len(specs))
	for _, spec := range specs {
		if spec.Type == "group" {
			groups[spec.Name] = spec
		}
	}
	created := map[string]bool{}
	var createGroup func(string) error
	createGroup = func(name string) error {
		if created[name] {
			return nil
		}
		spec := groups[name]
		for _, member := range spec.Config.Members {
			if _, isGroup := groups[member]; isGroup {
				if err := createGroup(member); err != nil {
					return err
				}
			}
		}
		if err := r.repos.EnsureMigrationRepository(spec); err != nil {
			return fmt.Errorf("创建仓库 %s 失败：%w", spec.Name, err)
		}
		created[name] = true
		return nil
	}
	for _, spec := range specs {
		if spec.Type == "group" {
			if err := createGroup(spec.Name); err != nil {
				return nil, err
			}
		}
	}
	return specs, nil
}

func migrationTopologySpecs(plan discover.Plan) ([]domain.MigrationRepositorySpec, error) {
	specs := make([]domain.MigrationRepositorySpec, 0, len(plan.Repositories))
	for _, item := range plan.Repositories {
		if item.MigrationMode == "unsupported" {
			return nil, fmt.Errorf("%w: 迁移计划含不可执行仓库 %s", domain.ErrValidation, item.Name)
		}
		typ := item.Type
		if typ == "" {
			typ = "hosted"
		}
		cfg, err := migrationRepositoryConfig(item.Config)
		if err != nil {
			return nil, fmt.Errorf("%w: 迁移计划仓库 %s 配置无效：%v", domain.ErrValidation, item.Name, err)
		}
		specs = append(specs, domain.MigrationRepositorySpec{Name: item.Name, Format: item.Format, Type: typ, Config: cfg})
	}
	return specs, nil
}

func migrationRepositoryConfig(raw map[string]any) (repository.RepositoryConfig, error) {
	if len(raw) == 0 {
		return repository.RepositoryConfig{}, nil
	}
	var cfg repository.RepositoryConfig
	for key, value := range raw {
		switch key {
		case "remoteUrl":
			text, ok := value.(string)
			if !ok {
				return repository.RepositoryConfig{}, errors.New("remoteUrl 必须为字符串")
			}
			cfg.RemoteURL = text
		case "members":
			members, err := migrationMembers(value)
			if err != nil {
				return repository.RepositoryConfig{}, err
			}
			cfg.Members = members
		default:
			return repository.RepositoryConfig{}, fmt.Errorf("不支持配置项 %q", key)
		}
	}
	return cfg, nil
}

func migrationMembers(raw any) ([]string, error) {
	switch values := raw.(type) {
	case []string:
		return append([]string(nil), values...), nil
	case []any:
		out := make([]string, 0, len(values))
		for _, value := range values {
			text, ok := value.(string)
			if !ok {
				return nil, errors.New("members 必须为字符串数组")
			}
			out = append(out, text)
		}
		return out, nil
	default:
		return nil, errors.New("members 必须为数组")
	}
}

// AssetServiceAdapter 适配 domain.AssetService。
type AssetServiceAdapter struct {
	Assets *domain.AssetService
	Repos  *repository.RepoRepo
	AssetR *repository.AssetRepo
}

func (a AssetServiceAdapter) Put(repoName, path string, r io.Reader, contentType string) (*repository.Asset, error) {
	return a.Assets.Put(repoName, path, r, contentType)
}

// PutWithTimestamps 透传到 domain.AssetService：在线迁移保留源资产时间戳。
func (a AssetServiceAdapter) PutWithTimestamps(repoName, path string, r io.Reader, contentType string, sourceModified time.Time) (*repository.Asset, error) {
	return a.Assets.PutWithTimestamps(repoName, path, r, contentType, sourceModified)
}

func (a AssetServiceAdapter) Exists(repoName, path string) (bool, error) {
	repo, err := a.Repos.GetByName(repoName)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	_, err = a.AssetR.GetByPath(repo.ID, path)
	if errors.Is(err, repository.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (a AssetServiceAdapter) LoadPathSet(repoName string) (map[string]bool, error) {
	repo, err := a.Repos.GetByName(repoName)
	if err != nil {
		if errors.Is(err, repository.ErrNotFound) {
			return map[string]bool{}, nil
		}
		return nil, err
	}
	paths, err := a.AssetR.ListAllPaths(repo.ID)
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		set[p] = true
	}
	return set, nil
}

// RepoByName 供准入裁决查询仓库格式与类型。
func (a AssetServiceAdapter) RepoByName(repoName string) (*repository.Repository, error) {
	return a.Repos.GetByName(repoName)
}

func (a AssetServiceAdapter) ImmutableRelease(repoName string) (bool, error) {
	repo, err := a.Repos.GetByName(repoName)
	if err != nil {
		return false, err
	}
	cfg, err := repo.DecodeConfig()
	if err != nil {
		return false, err
	}
	return cfg.ImmutableRelease, nil
}

// RepoAdminAdapter 确保 hosted 仓库。
type RepoAdminAdapter struct {
	Repos *domain.RepositoryService
}

func (a RepoAdminAdapter) PreflightMigration(specs []domain.MigrationRepositorySpec) error {
	return a.Repos.ValidateMigrationPlan(specs)
}

func (a RepoAdminAdapter) EnsureMigrationRepository(spec domain.MigrationRepositorySpec) error {
	_, err := a.Repos.Get(spec.Name)
	if err == nil {
		return nil
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if spec.Format == "" {
		spec.Format = "raw"
	}
	_, err = a.Repos.Create(spec.Name, spec.Format, spec.Type, "private", "", spec.Config)
	return err
}

func (a RepoAdminAdapter) RepositoryExists(name string) (bool, error) {
	_, err := a.Repos.Get(name)
	if errors.Is(err, domain.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (a RepoAdminAdapter) DeleteMigrationRepository(name string) error {
	return a.Repos.Delete(name)
}

// TaskStoreAdapter 适配 MigrationTaskRepo。
type TaskStoreAdapter struct {
	Repo *repository.MigrationTaskRepo
}

func (a TaskStoreAdapter) GetByID(id int64) (*repository.MigrationTask, error) {
	return a.Repo.GetByID(id)
}

func (a TaskStoreAdapter) UpdateStatus(id int64, status string, errMsg *string, setStarted, setFinished bool) error {
	return a.Repo.UpdateStatus(id, status, errMsg, setStarted, setFinished)
}

func (a TaskStoreAdapter) SaveCheckpoint(id int64, checkpointJSON string) error {
	return a.Repo.SaveCheckpoint(id, checkpointJSON)
}

func (a TaskStoreAdapter) SaveReportMeta(id int64, reportJSON string) error {
	return a.Repo.SaveReportMeta(id, reportJSON)
}

// PutAdmitted 迁移写入沿用源时间与迁移配额策略，提交时必须写入候选回执。
func (a AssetServiceAdapter) PutAdmitted(repo, path string, r io.Reader, modified time.Time, hook domain.AdmissionCommit) error {
	_, err := a.Assets.PutAdmittedWithTimestamps(repo, path, r, modified, hook)
	return err
}
