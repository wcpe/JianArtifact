// Package offindex 离线目录（Nexus blob）前置索引：全量/更新/重建扫描。
package offindex

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/migration/discover"
	"github.com/wcpe/jianartifact/apps/server/internal/migration/offline"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// Scanner 管理离线索引扫描任务。
type Scanner struct {
	repo *repository.OfflineIndexRepo

	mu      sync.Mutex
	running map[string]context.CancelFunc // root -> cancel
}

// New 构造 Scanner。
func New(repo *repository.OfflineIndexRepo) *Scanner {
	return &Scanner{
		repo:    repo,
		running: make(map[string]context.CancelFunc),
	}
}

// ScanMode full=清空重建；update=合并扫描并删失效；rebuild=同 full。
type ScanMode string

const (
	ModeFull    ScanMode = "full"
	ModeUpdate  ScanMode = "update"
	ModeRebuild ScanMode = "rebuild"
)

// StartScan 异步启动扫描；mode 为 full|update|rebuild；同一 path 已在扫则返回错误。
func (s *Scanner) StartScan(root string, mode string) error {
	src, err := offline.Open(root)
	if err != nil {
		return err
	}
	content, ok, err := src.BlobDir()
	if err != nil || !ok {
		src.Close()
		return fmt.Errorf("未找到可读的 Nexus 内容目录")
	}
	m := ScanMode(strings.TrimSpace(mode))
	if m == "" || m == ModeRebuild {
		m = ModeFull
	}
	if m != ModeFull && m != ModeUpdate {
		src.Close()
		return fmt.Errorf("mode 须为 full / update / rebuild")
	}
	abs := src.Key
	s.mu.Lock()
	if _, ok := s.running[abs]; ok {
		s.mu.Unlock()
		src.Close()
		return fmt.Errorf("该目录索引正在扫描中")
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.running[abs] = cancel
	s.mu.Unlock()

	meta := repository.OfflineDirIndex{
		RootPath:  abs,
		Status:    repository.OfflineIndexScanning,
		Mode:      string(m),
		Message:   "扫描启动…",
		StartedAt: sql.NullString{String: time.Now().UTC().Format("2006-01-02 15:04:05"), Valid: true},
	}
	_ = s.repo.UpsertMeta(meta)

	go s.run(ctx, src, content, m)
	return nil
}

// Ensure StartScan 签名与 domain.OfflineIndexScanner 一致。
var _ interface {
	StartScan(root string, mode string) error
	Cancel(root string)
	Status(root string) (*repository.OfflineDirIndex, error)
} = (*Scanner)(nil)

// Cancel 取消扫描。
func (s *Scanner) Cancel(root string) {
	base, rel, err := offline.Resolve(root)
	if err != nil {
		return
	}
	abs := filepath.Join(base, rel)
	s.mu.Lock()
	cancel, ok := s.running[abs]
	s.mu.Unlock()
	if ok && cancel != nil {
		cancel()
	}
}

// Status 返回索引元数据；无记录时构造 idle。
func (s *Scanner) Status(root string) (*repository.OfflineDirIndex, error) {
	base, rel, err := offline.Resolve(root)
	if err != nil {
		return nil, &discover.ErrInvalidConfig{Msg: err.Error()}
	}
	abs := filepath.Join(base, rel)
	row, err := s.repo.Get(abs)
	if err == nil {
		return row, nil
	}
	if err == repository.ErrNotFound {
		return &repository.OfflineDirIndex{
			RootPath: abs,
			Status:   repository.OfflineIndexIdle,
			Message:  "尚未建立索引",
		}, nil
	}
	return nil, err
}

func (s *Scanner) run(ctx context.Context, src *offline.Source, contentRoot string, mode ScanMode) {
	defer src.Close()
	abs := src.Key
	defer func() {
		s.mu.Lock()
		delete(s.running, abs)
		s.mu.Unlock()
	}()

	clearFirst := mode == ModeFull || mode == ModeRebuild
	if clearFirst {
		if err := s.repo.ClearEntries(abs); err != nil {
			s.fail(abs, mode, "清空旧索引失败: "+err.Error())
			return
		}
	}

	var (
		scanned int64
		batch   []repository.OfflineDirIndexEntry
		keep    []string
		flushN  = 200
	)
	lastFlush := time.Time{}
	saveProgress := func(force bool, msg string) {
		now := time.Now()
		if !force && !lastFlush.IsZero() && now.Sub(lastFlush) < 400*time.Millisecond {
			return
		}
		lastFlush = now
		total, _ := s.repo.TotalEntries(abs)
		counts, _ := s.repo.CountByRepo(abs)
		_ = s.repo.UpsertMeta(repository.OfflineDirIndex{
			RootPath:     abs,
			Status:       repository.OfflineIndexScanning,
			Mode:         string(mode),
			TotalEntries: total,
			ScannedProps: scanned,
			RepoCount:    int64(len(counts)),
			Message:      msg,
			StartedAt:    sql.NullString{String: now.UTC().Format("2006-01-02 15:04:05"), Valid: true},
		})
	}

	flushBatch := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := s.repo.InsertEntries(batch); err != nil {
			return err
		}
		batch = batch[:0]
		return nil
	}

	err := src.WalkBlobs(ctx, contentRoot, func(blob offline.Blob, ok bool) error {
		scanned++
		if !ok {
			return nil
		}
		path := filepath.Join(abs, filepath.FromSlash(blob.Property))
		batch = append(batch, repository.OfflineDirIndexEntry{
			RootPath: abs, Repo: blob.Repo, AssetPath: blob.Asset, BytesPath: filepath.Join(abs, filepath.FromSlash(blob.Bytes)), PropPath: path, PropMtime: blob.Modified,
		})
		if mode == ModeUpdate {
			keep = append(keep, path)
		}
		if len(batch) >= flushN {
			if err := flushBatch(); err != nil {
				return err
			}
		}
		if scanned%50 == 0 {
			saveProgress(false, fmt.Sprintf("扫描中… 已处理 properties=%d", scanned))
		}
		return nil
	})

	if err != nil && err != context.Canceled {
		s.fail(abs, mode, "扫描失败: "+err.Error())
		return
	}
	if ctx.Err() != nil {
		s.fail(abs, mode, "用户取消扫描")
		return
	}
	if err := flushBatch(); err != nil {
		s.fail(abs, mode, "写入索引失败: "+err.Error())
		return
	}
	if mode == ModeUpdate {
		if _, err := s.repo.DeleteMissingProps(abs, keep); err != nil {
			log.Printf("离线索引清理失效条目：%v", err)
		}
	}

	total, _ := s.repo.TotalEntries(abs)
	counts, _ := s.repo.CountByRepo(abs)
	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	_ = s.repo.UpsertMeta(repository.OfflineDirIndex{
		RootPath:     abs,
		Status:       repository.OfflineIndexReady,
		Mode:         string(mode),
		TotalEntries: total,
		ScannedProps: scanned,
		RepoCount:    int64(len(counts)),
		Message:      fmt.Sprintf("索引就绪：%d 资产 / %d 仓库", total, len(counts)),
		StartedAt:    sql.NullString{String: now, Valid: true},
		FinishedAt:   sql.NullString{String: now, Valid: true},
	})
	log.Printf("离线索引完成 entries=%d repos=%d", total, len(counts))
}

func (s *Scanner) fail(abs string, mode ScanMode, msg string) {
	_ = s.repo.UpsertMeta(repository.OfflineDirIndex{
		RootPath:     abs,
		Status:       repository.OfflineIndexFailed,
		Mode:         string(mode),
		Message:      msg,
		ErrorMessage: sql.NullString{String: msg, Valid: true},
		FinishedAt:   sql.NullString{String: time.Now().UTC().Format("2006-01-02 15:04:05"), Valid: true},
	})
	log.Printf("离线索引失败：%s", msg)
}

// PlanFromIndex 用索引生成 discover Plan（ready 时）。
func PlanFromIndex(repo *repository.OfflineIndexRepo, root string, include []string, formats, types map[string]string) (discover.Plan, bool, error) {
	src, err := offline.Open(root)
	if err != nil {
		return discover.Plan{}, false, &discover.ErrInvalidConfig{Msg: err.Error()}
	}
	defer src.Close()
	abs := src.Key
	meta, err := repo.Get(abs)
	if err != nil {
		if err == repository.ErrNotFound {
			return discover.Plan{}, false, nil
		}
		return discover.Plan{}, false, err
	}
	if meta.Status != repository.OfflineIndexReady {
		return discover.Plan{}, false, nil
	}
	counts, err := repo.CountByRepo(abs)
	if err != nil {
		return discover.Plan{}, false, err
	}
	allow := map[string]bool{}
	for _, n := range include {
		if n != "" {
			allow[n] = true
		}
	}
	plan := discover.Plan{
		Repositories: []discover.PlanRepository{},
		Warnings:     []string{"使用离线目录索引（无需再扫 blob）"},
		Stats:        map[string]any{},
		Estimated:    false,
	}
	if len(formats) == 0 {
		return discover.Plan{}, false, &discover.ErrInvalidConfig{Msg: "离线目录索引缺少可信 repositoryFormats 映射"}
	}
	for name, n := range counts {
		if len(allow) > 0 && !allow[name] {
			continue
		}
		format, ok := discover.MapNexusFormatForIndex(formats[name])
		if !ok {
			plan.Warnings = append(plan.Warnings, "索引跳过缺少可信 format 映射的仓库："+name)
			continue
		}
		typ := types[name]
		if typ == "" {
			typ = "hosted"
		}
		if format == discover.FormatGoMod && typ != "proxy" {
			plan.Warnings = append(plan.Warnings, "索引跳过不支持的 Go modules 仓库类型："+name)
			continue
		}
		mode := "assets"
		switch typ {
		case "proxy":
			mode = "proxy_config"
		case "group":
			mode = "group_config"
		}
		plan.Repositories = append(plan.Repositories, discover.PlanRepository{Name: name, Format: format, Type: typ, EstimatedAssets: n, MigrationMode: mode})
	}
	if len(plan.Repositories) == 0 && len(allow) > 0 {
		plan.Warnings = append(plan.Warnings, "索引中未匹配 includeRepositories")
	}
	// finalize stats
	var total int64
	for _, r := range plan.Repositories {
		total += r.EstimatedAssets
	}
	plan.Stats["repositoryCount"] = len(plan.Repositories)
	plan.Stats["estimatedAssets"] = total
	plan.Stats["indexRoot"] = root
	return plan, true, nil
}
