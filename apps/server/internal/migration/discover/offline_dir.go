package discover

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strings"

	"github.com/wcpe/jianartifact/apps/server/internal/migration/offline"
)

// OfflineDir 扫描离线源。支持两种布局：
//
// 1) 验收夹具：
//
//	<root>/repositories/<repo>/.format + content/
//
// 2) Nexus 3.x 原生 blob store（用户真机）：
//
//	<root>/content/vol-*/chap-*/{uuid}.properties
//	  @Bucket.repo-name=...
//	  @BlobStore.blob-name=...
//	同 stem 的 .bytes 为内容
//
// 当存在 content/vol-* 时走 blob store 路径；否则走夹具布局。
type OfflineDir struct{}

// Discover 实现 Source。
func (OfflineDir) Discover(ctx context.Context, cfg Config) (Plan, error) {
	src, err := offline.Open(cfg.Path)
	if err != nil {
		return Plan{}, &ErrInvalidConfig{Msg: err.Error()}
	}
	defer src.Close()
	dir, isBlob, err := src.BlobDir()
	if err != nil {
		return Plan{}, &ErrInvalidConfig{Msg: "离线来源布局无效"}
	}
	if isBlob {
		return discoverNexusBlobStore(ctx, src, dir, cfg)
	}
	return discoverFixtureDir(ctx, src, cfg)
}

func discoverNexusBlobStore(ctx context.Context, src *offline.Source, contentRoot string, cfg Config) (Plan, error) {
	include, formats, types, configs := cfg.IncludeRepositories, cfg.RepositoryFormats, cfg.RepositoryTypes, cfg.RepositoryConfigs
	allow := includeSet(include)
	// 真机 blob 极大：必须带 include，否则拒绝全盘扫描以免卡住
	if len(allow) == 0 {
		return Plan{}, &ErrInvalidConfig{Msg: "Nexus blob store 发现必须指定 includeRepositories（避免全量扫描占满磁盘/时间）"}
	}
	if len(formats) == 0 {
		return Plan{}, &ErrInvalidConfig{Msg: "Nexus blob store 缺少可信 repositoryFormats 映射"}
	}

	counts := map[string]int64{}
	err := src.WalkBlobs(ctx, contentRoot, func(b offline.Blob, ok bool) error {
		if ok && allow[b.Repo] {
			counts[b.Repo]++
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return Plan{}, ctx.Err()
		}
		return Plan{}, &ErrInvalidConfig{Msg: "无法读取离线索引来源"}
	}

	plan := emptyPlan()
	plan.Estimated = false
	for name, n := range counts {
		format, ok := mapNexusFormat(strings.ToLower(strings.TrimSpace(formats[name])))
		if !ok || !supportedFormat(format) {
			plan.Warnings = append(plan.Warnings, "跳过缺少可信 format 映射的仓库："+name)
			continue
		}
		typ := normalizeRepoType(types[name])
		mode := migrationMode(format, typ)
		if mode == "unsupported" {
			plan.Warnings = append(plan.Warnings, "跳过不支持的仓库类型："+name+"（Go modules 仅允许 proxy）")
			continue
		}
		config, configuredMode, warning := migrationConfigSummary(typ, configs[name])
		if warning != "" {
			plan.Warnings = append(plan.Warnings, name+": "+warning)
		}
		if configuredMode == "unsupported" {
			mode = configuredMode
		}
		plan.Repositories = append(plan.Repositories, PlanRepository{
			Name:            name,
			Format:          format,
			Type:            typ,
			EstimatedAssets: n,
			Config:          config,
			MigrationMode:   mode,
		})
	}
	if len(plan.Repositories) == 0 {
		plan.Warnings = append(plan.Warnings, "blob store 中未匹配到 includeRepositories 内仓库")
	} else {
		plan.Warnings = append(plan.Warnings, "Nexus blob store：已按可信 format/type 映射；已跳过 deleted 资产")
	}
	return finalizePlan(plan), nil
}

func discoverFixtureDir(ctx context.Context, src *offline.Source, cfg Config) (Plan, error) {
	include, formats, types, configs := cfg.IncludeRepositories, cfg.RepositoryFormats, cfg.RepositoryTypes, cfg.RepositoryConfigs
	reposRoot, err := src.Repositories()
	if err != nil {
		return Plan{}, &ErrInvalidConfig{Msg: "离线仓库根目录无效"}
	}
	entries, err := src.Entries(reposRoot)
	if err != nil {
		return Plan{}, &ErrInvalidConfig{Msg: "无法读取仓库目录"}
	}

	plan := emptyPlan()
	allow := includeSet(include)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "content" || name == "blobs" || strings.HasPrefix(name, ".") {
			continue
		}
		if len(allow) > 0 && !allow[name] {
			continue
		}
		if !offline.Segment(name) {
			return Plan{}, &ErrInvalidConfig{Msg: "离线仓库名无效"}
		}
		repoDir := path.Join(reposRoot, name)
		format := formats[name]
		if format == "" {
			format, err = readFormatFile(src, path.Join(repoDir, ".format"))
			if err != nil {
				return Plan{}, err
			}
		}
		if format == "" {
			format = FormatRaw
			plan.Warnings = append(plan.Warnings, name+": 无 .format，默认 raw")
		}
		mapped, ok := mapNexusFormat(strings.ToLower(format))
		if !ok || !supportedFormat(mapped) {
			plan.Warnings = append(plan.Warnings, "跳过不支持的 format: "+name+" ("+format+")")
			continue
		}
		typValue := types[name]
		if typValue == "" {
			typValue, err = readFormatFile(src, path.Join(repoDir, ".type"))
			if err != nil {
				return Plan{}, err
			}
		}
		typ := normalizeRepoType(typValue)
		mode := migrationMode(mapped, typ)
		if mode == "unsupported" {
			plan.Warnings = append(plan.Warnings, "跳过不支持的仓库类型："+name+"（Go modules 仅允许 proxy）")
			continue
		}
		content, err := src.Content(reposRoot, name)
		if err != nil {
			return Plan{}, &ErrInvalidConfig{Msg: "离线仓库内容目录不可用"}
		}
		count, err := countFilesUnder(ctx, src, content, content == repoDir)
		if err != nil {
			return Plan{}, err
		}
		config, configuredMode, warning := migrationConfigSummary(typ, configs[name])
		if warning != "" {
			plan.Warnings = append(plan.Warnings, name+": "+warning)
		}
		if configuredMode == "unsupported" {
			mode = configuredMode
		}
		plan.Repositories = append(plan.Repositories, PlanRepository{
			Name:            name,
			Format:          mapped,
			Type:            typ,
			EstimatedAssets: count,
			Config:          config,
			MigrationMode:   mode,
		})
	}
	plan.Estimated = false
	return finalizePlan(plan), nil
}

func readFormatFile(src *offline.Source, name string) (string, error) {
	b, err := src.Metadata(name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", &ErrInvalidConfig{Msg: "离线仓库配置不可读"}
	}
	return strings.TrimSpace(string(b)), nil
}
