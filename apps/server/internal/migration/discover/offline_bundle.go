package discover

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"path"
	"strings"

	"github.com/wcpe/jianartifact/apps/server/internal/migration/offline"
)

// OfflineBundle 扫描自有离线包：
//
//	bundle/
//	  manifest.json   # { "repositories": [ { "name", "format", "type" } ] }
//	  content/
//	    <repo>/<path...>
type OfflineBundle struct{}

type bundleRepository struct {
	Name      string   `json:"name"`
	Format    string   `json:"format"`
	Type      string   `json:"type"`
	RemoteURL string   `json:"remoteUrl,omitempty"`
	Members   []string `json:"members,omitempty"`
}

type bundleManifest struct {
	Repositories []bundleRepository `json:"repositories"`
}

// Discover 实现 Source。
func (OfflineBundle) Discover(ctx context.Context, cfg Config) (Plan, error) {
	src, err := offline.Open(cfg.Path)
	if err != nil {
		return Plan{}, &ErrInvalidConfig{Msg: err.Error()}
	}
	defer src.Close()
	plan := emptyPlan()
	const contentDir = "content"
	allow := includeSet(cfg.IncludeRepositories)

	// 优先 manifest
	raw, err := src.Metadata("manifest.json")
	if err == nil {
		var m bundleManifest
		if err := json.Unmarshal(raw, &m); err != nil {
			return Plan{}, &ErrInvalidConfig{Msg: "manifest.json 解析失败"}
		}
		byName := make(map[string]bundleRepository, len(m.Repositories))
		for _, item := range m.Repositories {
			if !offline.Segment(item.Name) {
				return Plan{}, &ErrInvalidConfig{Msg: "离线包仓库名无效"}
			}
			byName[item.Name] = item
		}
		for _, r := range m.Repositories {
			if len(allow) > 0 && !allow[r.Name] {
				continue
			}
			format, ok := mapNexusFormat(strings.ToLower(r.Format))
			if !ok || !supportedFormat(format) {
				plan.Warnings = append(plan.Warnings, "跳过不支持的 format: "+r.Name+" ("+r.Format+")")
				continue
			}
			typ := normalizeRepoType(r.Type)
			mode := migrationMode(format, typ)
			if mode == "unsupported" {
				plan.Warnings = append(plan.Warnings, "跳过不支持的仓库类型："+r.Name+"（Go modules 仅允许 proxy）")
				continue
			}
			count := int64(0)
			if mode == "assets" {
				dir := path.Join(contentDir, r.Name)
				if exists, e := src.Dir(dir); e != nil {
					return Plan{}, &ErrInvalidConfig{Msg: "离线包内容目录不可用"}
				} else if exists {
					count, err = countFilesUnder(ctx, src, dir, false)
					if err != nil {
						return Plan{}, err
					}
				}
			}
			config := map[string]any{}
			if typ == "group" {
				config["members"] = append([]string(nil), r.Members...)
			}
			if typ == "proxy" && strings.TrimSpace(r.RemoteURL) == "" {
				mode = "unsupported"
				plan.Warnings = append(plan.Warnings, r.Name+": proxy 缺少上游配置，需管理员补充")
			} else if typ == "proxy" {
				if _, err := validateSourceURL(r.RemoteURL); err != nil {
					mode = "unsupported"
					plan.Warnings = append(plan.Warnings, r.Name+": proxy 上游配置无效，需管理员补充")
				} else {
					config["remoteUrl"] = strings.TrimRight(strings.TrimSpace(r.RemoteURL), "/")
				}
			}
			if typ == "group" {
				if warning := validateGroup(r, byName); warning != "" {
					mode = "unsupported"
					plan.Warnings = append(plan.Warnings, r.Name+": "+warning)
				}
			}
			plan.Repositories = append(plan.Repositories, PlanRepository{
				Name:            r.Name,
				Format:          format,
				Type:            typ,
				EstimatedAssets: count,
				Config:          config,
				MigrationMode:   mode,
			})
		}
		plan.Estimated = false
		return finalizePlan(plan), nil
	}

	// 无 manifest：扫描 content/* 一级目录为仓库，format 默认 raw
	if !errors.Is(err, fs.ErrNotExist) {
		return Plan{}, &ErrInvalidConfig{Msg: "无法读取离线包清单"}
	}
	entries, err := src.Entries(contentDir)
	if err != nil {
		return Plan{}, &ErrInvalidConfig{Msg: "无法读取 content/"}
	}
	plan.Warnings = append(plan.Warnings, "无 manifest.json，仓库 format 默认 raw")
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if len(allow) > 0 && !allow[name] {
			continue
		}
		if !offline.Segment(name) {
			return Plan{}, &ErrInvalidConfig{Msg: "离线包仓库名无效"}
		}
		count, err := countFilesUnder(ctx, src, path.Join(contentDir, name), false)
		if err != nil {
			return Plan{}, err
		}
		plan.Repositories = append(plan.Repositories, PlanRepository{
			Name:            name,
			Format:          FormatRaw,
			Type:            "hosted",
			EstimatedAssets: count,
		})
	}
	plan.Estimated = false
	return finalizePlan(plan), nil
}

func countFilesUnder(ctx context.Context, src *offline.Source, dir string, fixture bool) (int64, error) {
	var n int64
	err := src.Walk(ctx, dir, func(name string) error {
		if !fixture || (name != path.Join(dir, ".format") && name != path.Join(dir, ".type")) {
			n++
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, &ErrInvalidConfig{Msg: "离线内容目录不可读"}
	}
	return n, nil
}

func validateGroup(group bundleRepository, byName map[string]bundleRepository) string {
	if len(group.Members) == 0 {
		return "group 缺少成员"
	}
	for _, memberName := range group.Members {
		member, ok := byName[memberName]
		if !ok {
			return "group 成员不存在：" + memberName
		}
		memberFormat, mapped := mapNexusFormat(strings.ToLower(member.Format))
		groupFormat, _ := mapNexusFormat(strings.ToLower(group.Format))
		if !mapped || memberFormat != groupFormat {
			return "group 成员必须全部存在且同 format"
		}
		if memberName == group.Name {
			return "group 不允许自引用"
		}
		if normalizeRepoType(member.Type) == "group" && groupCycle(memberName, group.Name, byName, map[string]bool{}) {
			return "group 存在循环成员"
		}
	}
	return ""
}

func groupCycle(current, target string, byName map[string]bundleRepository, seen map[string]bool) bool {
	if current == target {
		return true
	}
	if seen[current] {
		return false
	}
	seen[current] = true
	item, ok := byName[current]
	if !ok || normalizeRepoType(item.Type) != "group" {
		return false
	}
	for _, member := range item.Members {
		if groupCycle(member, target, byName, seen) {
			return true
		}
	}
	return false
}
