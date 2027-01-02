package domain

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

const maxAssetOperationItems = 500

// AssetOperationAction 是统一制品操作的动作。
type AssetOperationAction string

const (
	AssetOperationDelete AssetOperationAction = "delete"
	AssetOperationMove   AssetOperationAction = "move"
	AssetOperationRename AssetOperationAction = "rename"
)

// AssetOperationTargetType 是管理端传入的格式感知目标类型。
type AssetOperationTargetType string

const (
	AssetTargetRawPath       AssetOperationTargetType = "raw_path"
	AssetTargetMavenVersion  AssetOperationTargetType = "maven_version"
	AssetTargetMavenArtifact AssetOperationTargetType = "maven_artifact"
	AssetTargetNpmPackage    AssetOperationTargetType = "npm_package"
	AssetTargetNpmVersion    AssetOperationTargetType = "npm_version"
	AssetTargetAssetPath     AssetOperationTargetType = "asset_path"
)

// AssetOperationTarget 是一个文件、目录或格式逻辑根。
type AssetOperationTarget struct {
	Type AssetOperationTargetType `json:"type"`
	Path string                   `json:"path"`
}

// AssetOperation 是统一原子资产 API 的领域请求。DestinationPath 是移动目录，
// NewPath 是单项重命名后的完整路径。
type AssetOperation struct {
	Revision        string // 删除预览版本，旧客户端留空。
	Action          AssetOperationAction
	Targets         []AssetOperationTarget
	DestinationPath string
	NewPath         string
	Audit           AssetOperationAudit
}

// AssetOperationAudit 持有源端身份快照与同事务审计回调，不包含密码或令牌。
type AssetOperationAudit struct {
	Actor  repository.OperationActor
	Commit func(operationID string, items []repository.AssetMutationItem) repository.MutationCompletionHook
}

// AssetOperationResult 返回操作标识以及实际影响的资产路径。
type AssetOperationResult struct {
	OperationID string
	Affected    int
	Paths       []string
}

var (
	// ErrLogicalDeleteRequired 表示请求必须使用格式感知的逻辑目标。
	ErrLogicalDeleteRequired = errors.New("需要格式感知的逻辑删除目标")
	// ErrOperationLimit 表示递归展开后的实际资产超过单批上限。
	ErrOperationLimit = errors.New("制品操作超过 500 条上限")
	// ErrOperationUnsupported 表示该格式不支持动作。
	ErrOperationUnsupported = errors.New("制品操作不支持")
	// ErrRepositoryNotWritable 表示该仓库类型不承载写入（proxy 缓存 / group 聚合），
	// 因此删除、移动、重命名这类写操作一律不可用。
	//
	// 为什么单列而不是直接复用 ErrConflict：proxy / group 仓库里**看得到**缓存或聚合出来的
	// 制品，用户点删除是完全合理的操作，回「资源已存在」既不成立也无法定位（此前正是如此）。
	//
	// 判定口径：同时满足 ErrConflict（协议层 raw / npm / nuget / oci / cargo 一律以它判定
	// 「仓库非 hosted → 409」，不能改）与 ErrOperationUnsupported（管理 API 据此给出更精确的
	// repository_not_writable）。文案只保留真实原因，不拼接被 join 的哨兵文本。
	ErrRepositoryNotWritable error = repositoryNotWritableError{}
	// ErrClusterPeerUpgradeRequired 表示活动复制对端未全部支持 v2 原子操作。
	ErrClusterPeerUpgradeRequired = fmt.Errorf("%w: 活动集群对端不支持 v2 原子操作", ErrConflict)
)

// repositoryNotWritableError 是「该仓库类型不承载写入」的哨兵错误。
//
// 为什么自定义而不是 fmt.Errorf 包一层：需要同时满足两个既有判定（ErrConflict、
// ErrOperationUnsupported），而 %w 只能包一个；errors.Join 虽能多包，但 Error() 会把
// 各哨兵文案用换行拼起来，回给用户的 message 会变成难读的多行串。
// 这里只让 Is 覆盖两个哨兵，Error() 保留单句真实原因。
type repositoryNotWritableError struct{}

func (repositoryNotWritableError) Error() string {
	return "该仓库类型不支持写入，仅 hosted 仓库可发布或删除"
}

func (repositoryNotWritableError) Is(target error) bool {
	return target == ErrOperationUnsupported || target == ErrConflict
}

// ApplyOperation 在 hosted 仓库中规划并原子执行删除、Raw 移动或单项重命名。
func (s *AssetService) ApplyOperation(repoName string, op AssetOperation) (*AssetOperationResult, error) {
	id := newOperationID()
	fail := func(err error) (*AssetOperationResult, error) {
		return &AssetOperationResult{OperationID: id}, err
	}
	if err := s.requireBusinessWrite(); err != nil {
		return fail(err)
	}
	if op.Revision != "" && op.Action != AssetOperationDelete {
		return fail(ErrValidation)
	}
	repo, err := s.repos.GetByName(repoName)
	if err != nil {
		if op.Revision != "" {
			return fail(deletePlanError(mapNotFound(err)))
		}
		return fail(mapNotFound(err))
	}
	if repo.Type != "hosted" {
		return fail(fmt.Errorf("%w（当前为 %s 仓库）", ErrRepositoryNotWritable, repo.Type))
	}
	if s.mutator == nil {
		return fail(fmt.Errorf("%w: 资产事务引擎未就绪", ErrConflict))
	}
	if len(op.Targets) == 0 {
		return fail(fmt.Errorf("%w: targets 不能为空", ErrValidation))
	}
	if len(op.Targets) > maxAssetOperationItems {
		return fail(ErrOperationLimit)
	}
	nodeID := s.NodeID()

	var items []repository.AssetMutationItem
	var created []string
	planner := deletePlanner{AssetService: s}
	committed := false
	defer func() {
		for _, hash := range planner.staged {
			s.releaseStagedBlob(hash)
		}
		if !committed {
			for _, hash := range created {
				_ = s.mutator.RemoveIfUnreferenced(hash)
			}
		}
	}()
	var errPlan error
	switch op.Action {
	case AssetOperationDelete:
		items, created, errPlan = planner.planDelete(repo, op.Targets)
	case AssetOperationMove, AssetOperationRename:
		items, errPlan = s.planRawMove(repo, op)
	default:
		errPlan = fmt.Errorf("%w: 未知动作 %q", ErrValidation, op.Action)
	}
	if errPlan != nil {
		if op.Revision != "" {
			errPlan = deletePlanError(errPlan)
		}
		return fail(errPlan)
	}
	if len(items) == 0 || len(items) > maxAssetOperationItems {
		return fail(ErrOperationLimit)
	}

	// 复制退役：批量资产操作恒走原子 operation 信封路径。
	envelope, envelopeErr := assetOperationEnvelope(repoName, id, nodeID, op.Audit.Actor, items)
	if envelopeErr != nil {
		return fail(envelopeErr)
	}
	hook := operationAuditHook(op.Audit, id, items)
	if op.Revision != "" {
		err = s.applyConfirmedDelete(repo, op, items, envelope, hook)
	} else {
		err = s.mutator.ApplyWithOutboxAndHook(items, envelope, hook)
	}
	if err != nil {
		return &AssetOperationResult{OperationID: id}, err
	}
	committed = true
	// 批量操作的级联失效必须与单条写入对齐：删除/移动/重命名后若不失效父 group，
	// 恢复或重新上传的同路径制品会被 group 级旧 404 继续遮蔽（与本轮修的毒缓存同一缺陷类）。
	// 这里收集全部受影响路径后一次算父 group 集合，避免按条目数放大成 N 次仓库表遍历。
	affected := make([]string, 0, len(items)*2)
	for _, item := range items {
		if item.Before != nil {
			affected = append(affected, item.Before.Path)
		}
		if item.After != nil {
			affected = append(affected, item.After.Path)
		}
	}
	s.invalidatePathsWithGroups(repo.ID, affected)
	paths := make([]string, 0, len(items))
	for _, item := range items {
		paths = append(paths, item.Path)
	}
	sort.Strings(paths)
	return &AssetOperationResult{OperationID: id, Affected: len(items), Paths: paths}, nil
}

func operationAuditHook(audit AssetOperationAudit, operationID string, items []repository.AssetMutationItem) repository.MutationCompletionHook {
	if audit.Commit == nil {
		return nil
	}
	return audit.Commit(operationID, items)
}

func assetOperationEnvelope(repoName, operationID, sourceNode string, actor repository.OperationActor, items []repository.AssetMutationItem) (repository.OperationEnvelope, error) {
	version := repository.ReplicationVersion{NodeID: sourceNode, TS: time.Now().UTC().Format(time.RFC3339Nano)}
	operationItems := make([]repository.OperationItem, 0, len(items)*2)
	for _, item := range items {
		if item.Before != nil && (item.After == nil || item.Before.Path != item.After.Path) {
			operationItems = append(operationItems, repository.OperationItem{
				Type: EntityAsset, Key: AssetKey(repoName, item.Before.Path), Op: OpDelete,
				DependsOn: []string{RepoKey(repoName)}, Version: version,
			})
		}
		if item.After == nil {
			continue
		}
		data, err := json.Marshal(AssetChangeData{
			Path: item.After.Path, BlobHash: item.After.BlobHash, Size: item.After.Size,
			ContentType: item.After.ContentType, Sha1: item.After.Sha1, Md5: item.After.Md5,
			CreatedAt: item.After.CreatedAt, UpdatedAt: item.After.UpdatedAt,
		})
		if err != nil {
			return repository.OperationEnvelope{}, err
		}
		operationItems = append(operationItems, repository.OperationItem{
			Type: EntityAsset, Key: AssetKey(repoName, item.After.Path), Op: OpPut, Data: string(data),
			BlobHashes: []string{item.After.BlobHash}, DependsOn: []string{RepoKey(repoName)}, Version: version,
		})
	}
	sort.Slice(operationItems, func(i, j int) bool { return operationItems[i].Key < operationItems[j].Key })
	manifest, err := repository.OperationManifestSHA256(operationItems)
	if err != nil {
		return repository.OperationEnvelope{}, err
	}
	return repository.OperationEnvelope{
		Kind: "operation", OperationID: operationID, SourceNode: sourceNode, Version: version,
		ItemCount: len(operationItems), ManifestSHA256: manifest, Actor: actor, Items: operationItems,
	}, nil
}

func (s *AssetService) planRawMove(repo *repository.Repository, op AssetOperation) ([]repository.AssetMutationItem, error) {
	if repo.Format != "raw" {
		return nil, fmt.Errorf("%w: Maven/npm 不支持移动或重命名", ErrOperationUnsupported)
	}
	if op.Action == AssetOperationRename && len(op.Targets) != 1 {
		return nil, fmt.Errorf("%w: 重命名只允许单项", ErrValidation)
	}
	if op.Action == AssetOperationMove && strings.TrimSpace(op.DestinationPath) == "" {
		return nil, fmt.Errorf("%w: destinationPath 不能为空", ErrValidation)
	}
	if op.Action == AssetOperationRename && strings.TrimSpace(op.NewPath) == "" {
		return nil, fmt.Errorf("%w: newPath 不能为空", ErrValidation)
	}
	destinationPath := ""
	if op.Action == AssetOperationMove {
		var err error
		destinationPath, err = normalizeOperationPath(op.DestinationPath)
		if err != nil {
			return nil, err
		}
	}
	type movePair struct {
		asset   repository.Asset
		newPath string
	}
	pairs := make([]movePair, 0)
	for _, target := range op.Targets {
		if target.Type != AssetTargetRawPath {
			return nil, fmt.Errorf("%w: Raw 操作目标必须为 raw_path", ErrValidation)
		}
		root, err := normalizeOperationPath(target.Path)
		if err != nil {
			return nil, err
		}
		if op.Action == AssetOperationMove && (destinationPath == root || strings.HasPrefix(destinationPath, root+"/")) {
			return nil, fmt.Errorf("%w: 目标目录不能位于源目录子树", ErrConflict)
		}
		assets, err := s.expandPath(repo.ID, target.Path)
		if err != nil {
			return nil, err
		}
		for _, asset := range assets {
			newPath := op.NewPath
			if op.Action == AssetOperationMove {
				relative := path.Base(asset.Path)
				if asset.Path != root {
					relative = strings.TrimPrefix(asset.Path, root+"/")
				}
				newPath = destinationPath + "/" + relative
			}
			newPath, err = normalizeOperationPath(newPath)
			if err != nil {
				return nil, err
			}
			pairs = append(pairs, movePair{asset: asset, newPath: newPath})
		}
	}
	if len(pairs) > maxAssetOperationItems {
		return nil, ErrOperationLimit
	}
	if op.Action == AssetOperationRename && len(pairs) != 1 {
		return nil, fmt.Errorf("%w: 重命名目标必须是单个文件", ErrValidation)
	}
	items := make([]repository.AssetMutationItem, 0, len(pairs))
	seen := make(map[string]struct{}, len(pairs))
	seenSources := make(map[string]struct{}, len(pairs))
	for _, pair := range pairs {
		asset, newPath := pair.asset, pair.newPath
		sourceKey := fmt.Sprintf("%d/%s", asset.RepositoryID, asset.Path)
		if _, ok := seenSources[sourceKey]; ok {
			return nil, fmt.Errorf("%w: 重叠移动目标", ErrConflict)
		}
		seenSources[sourceKey] = struct{}{}
		if _, ok := seen[newPath]; ok || newPath == asset.Path {
			return nil, fmt.Errorf("%w: 目标路径冲突", ErrConflict)
		}
		seen[newPath] = struct{}{}
		if _, err := s.assets.GetByPath(repo.ID, newPath); err == nil {
			return nil, fmt.Errorf("%w: 目标路径已存在 %s", ErrConflict, newPath)
		} else if !errors.Is(err, repository.ErrNotFound) {
			return nil, err
		}
		after := asset
		after.Path = newPath
		items = append(items, repository.AssetMutationItem{RepositoryID: repo.ID, Path: asset.Path, Before: &asset, After: &after})
	}
	return items, nil
}

func (s *deletePlanner) planDelete(repo *repository.Repository, targets []AssetOperationTarget) ([]repository.AssetMutationItem, []string, error) {
	var items []repository.AssetMutationItem
	var created []string
	// 每个制品只重建一次索引。nil 表示整件删除，优先于单独选中的版本。
	removed := make(map[string]map[string]bool)
	for _, target := range targets {
		var selected []repository.Asset
		var err error
		switch repo.Format {
		case "raw":
			if target.Type != AssetTargetRawPath {
				return nil, nil, fmt.Errorf("%w: Raw 删除目标必须为 raw_path", ErrValidation)
			}
			selected, err = s.expandPath(repo.ID, target.Path)
		case "maven":
			if target.Type != AssetTargetMavenVersion && target.Type != AssetTargetMavenArtifact && target.Type != AssetTargetAssetPath {
				return nil, nil, ErrLogicalDeleteRequired
			}
			logical := target
			if target.Type == AssetTargetAssetPath {
				// 文件路径按 npm 的同一先例解析回所属逻辑版本：Maven 制品是一组文件
				//（jar / pom / 校验和 / metadata），只删其中一个会让 metadata 与校验和
				// 指向不存在的文件，因此「删文件」在这里的语义是「删它所属的版本」。
				logical, err = s.resolveMavenAssetPath(repo.ID, target.Path)
			}
			effective := logical.Type
			if err == nil {
				selected, effective, err = s.expandMavenTarget(repo.ID, logical)
			}
			if err == nil {
				root := strings.Trim(strings.TrimSpace(logical.Path), "/")
				if effective == AssetTargetMavenArtifact {
					removed[root] = nil
				} else {
					parent := path.Dir(root)
					if _, seen := removed[parent]; !seen {
						removed[parent] = make(map[string]bool)
					}
					if removed[parent] != nil {
						removed[parent][path.Base(root)] = true
					}
				}
			}
		case "npm":
			if target.Type != AssetTargetNpmPackage && target.Type != AssetTargetNpmVersion && target.Type != AssetTargetAssetPath {
				return nil, nil, ErrLogicalDeleteRequired
			}
			logical := target
			if target.Type == AssetTargetAssetPath {
				logical, err = s.resolveNpmAssetPath(repo.ID, target.Path)
			}
			if err == nil {
				err = collectNpmTarget(removed, logical)
			}
		default:
			return nil, nil, fmt.Errorf("%w: 格式 %s 暂不支持格式感知删除", ErrOperationUnsupported, repo.Format)
		}
		if err != nil {
			return nil, nil, err
		}
		items = appendUniqueMutationItems(items, deleteMutationItems(selected)...)
		if len(items) > maxAssetOperationItems {
			return nil, nil, ErrOperationLimit
		}
	}
	// 等所有目标都通过归属校验再生成新索引，以免拒绝后遗留前面目标的暂存文件。
	for _, root := range slices.Sorted(maps.Keys(removed)) {
		if repo.Format == "npm" {
			selected, extra, next, err := s.planNpmTarget(repo.ID, root, removed[root], created)
			if err != nil {
				return nil, next, err
			}
			created = next
			items = appendUniqueMutationItems(items, deleteMutationItems(selected)...)
			items = appendUniqueMutationItems(items, extra...)
			if len(items) > maxAssetOperationItems {
				return nil, created, ErrOperationLimit
			}
			continue
		}
		if removed[root] == nil {
			continue
		}
		extra, next, err := s.planMavenMetadata(repo.ID, root, removed[root], created)
		if err != nil {
			return nil, next, err
		}
		created = next
		items = appendUniqueMutationItems(items, extra...)
	}
	return items, created, nil
}

func deleteMutationItems(assets []repository.Asset) []repository.AssetMutationItem {
	items := make([]repository.AssetMutationItem, 0, len(assets))
	for i := range assets {
		asset := assets[i]
		items = append(items, repository.AssetMutationItem{RepositoryID: asset.RepositoryID, Path: asset.Path, Before: &asset})
	}
	return items
}

func appendUniqueMutationItems(dst []repository.AssetMutationItem, src ...repository.AssetMutationItem) []repository.AssetMutationItem {
	seen := make(map[string]int, len(dst))
	for i, item := range dst {
		seen[fmt.Sprintf("%d/%s", item.RepositoryID, item.Path)] = i
	}
	for _, item := range src {
		key := fmt.Sprintf("%d/%s", item.RepositoryID, item.Path)
		if i, ok := seen[key]; ok {
			if dst[i].After == nil && item.After != nil {
				dst[i] = item
			}
			continue
		}
		seen[key] = len(dst)
		dst = append(dst, item)
	}
	return dst
}

func (s *AssetService) expandPath(repoID int64, raw string) ([]repository.Asset, error) {
	p, err := normalizeOperationPath(raw)
	if err != nil {
		return nil, err
	}
	if asset, err := s.assets.GetByPath(repoID, p); err == nil {
		return []repository.Asset{*asset}, nil
	}
	assets, err := s.assets.ListOperationChildren(repoID, p, maxAssetOperationItems+1, 0)
	if err != nil {
		return nil, err
	}
	if len(assets) == 0 {
		return nil, ErrNotFound
	}
	if len(assets) > maxAssetOperationItems {
		return nil, ErrOperationLimit
	}
	return assets, nil
}

// resolveMavenAssetPath 把 Maven 仓库里的**文件路径**解析回它所属的逻辑版本目标。
//
// 为什么要解析而不是只删该文件：Maven 的一个版本由一组文件构成（jar / pom / 各校验和，
// 以及 artifact 级 maven-metadata.xml）。只删其中一份会让 metadata 与校验和继续指向不存在
// 的文件，仓库进入半残状态，且后续部署会拿到 404 的校验和。语义与 npm 的 asset_path
// 解析（tarball → 所属版本）保持一致。
//
// 合法的文件形态是 group/artifact/version/<file>（至少 4 段）；不足 4 段无法确定版本，
// 按「必须使用格式感知的逻辑删除目标」拒绝，与既有的 maven 目标校验口径一致。
func (s *AssetService) resolveMavenAssetPath(repoID int64, raw string) (AssetOperationTarget, error) {
	p, err := normalizeOperationPath(raw)
	if err != nil {
		return AssetOperationTarget{}, err
	}
	parts := strings.Split(p, "/")
	if len(parts) < 4 || !isMavenFileTarget(parts[len(parts)-1]) {
		return AssetOperationTarget{}, fmt.Errorf("%w: Maven 文件必须位于 group/artifact/version 之下", ErrLogicalDeleteRequired)
	}
	versionPath := strings.Join(parts[:len(parts)-1], "/")
	// 必须确实存在，避免把拼错的文件路径静默当成「删整个版本」。
	if _, err := s.assets.GetByPath(repoID, p); err != nil {
		return AssetOperationTarget{}, mapNotFound(err)
	}
	// 文件入口只允许扩大到所属版本，不能从 artifact 级 XML 回退成删除整个制品。
	if !mavenFileBelongsToVersion(path.Base(p), path.Base(path.Dir(versionPath)), path.Base(versionPath)) {
		return AssetOperationTarget{}, ErrLogicalDeleteRequired
	}
	return AssetOperationTarget{Type: AssetTargetMavenVersion, Path: versionPath}, nil
}

func (s *AssetService) expandMavenTarget(repoID int64, target AssetOperationTarget) ([]repository.Asset, AssetOperationTargetType, error) {
	p, err := normalizeOperationPath(target.Path)
	if err != nil {
		return nil, "", err
	}
	parts := strings.Split(p, "/")
	switch target.Type {
	case AssetTargetMavenVersion:
		if len(parts) < 3 {
			return nil, "", fmt.Errorf("%w: Maven version 目标必须为 group/artifact/version", ErrLogicalDeleteRequired)
		}
	case AssetTargetMavenArtifact:
		if len(parts) < 2 {
			return nil, "", fmt.Errorf("%w: Maven artifact 目标必须为 group/artifact", ErrLogicalDeleteRequired)
		}
	default:
		return nil, "", ErrLogicalDeleteRequired
	}
	if isMavenFileTarget(parts[len(parts)-1]) {
		return nil, "", fmt.Errorf("%w: Maven 文件必须由逻辑制品删除", ErrLogicalDeleteRequired)
	}
	assets, err := s.assets.ListOperationChildren(repoID, p, maxAssetOperationItems+1, 0)
	if err != nil {
		return nil, "", err
	}
	if len(assets) == 0 {
		parent := strings.Join(parts[:len(parts)-1], "/")
		parentAssets, parentErr := s.assets.ListOperationChildren(repoID, parent, maxAssetOperationItems+1, 0)
		if parentErr != nil {
			return nil, "", parentErr
		}
		if len(parentAssets) > 0 && isMavenLogicalRoot(parent, target.Type, parentAssets) {
			return nil, "", fmt.Errorf("%w: Maven 删除目标必须是完整 artifact 或 version 根", ErrLogicalDeleteRequired)
		}
		return nil, "", ErrNotFound
	}
	// 不能从截断的清单推断目录归属或只删除版本的一部分。
	if len(assets) > maxAssetOperationItems {
		return nil, "", ErrOperationLimit
	}
	kind := target.Type
	artifact := isMavenLogicalRoot(p, AssetTargetMavenArtifact, assets)
	if kind == AssetTargetMavenVersion {
		version := isMavenLogicalRoot(p, AssetTargetMavenVersion, assets)
		// 前端按路径深度推断，只有一种解释成立时才可将多段 group 的目录回退为 artifact。
		if version && artifact {
			return nil, "", fmt.Errorf("%w: Maven 目录同时匹配版本与制品", ErrLogicalDeleteRequired)
		}
		if !version {
			kind = AssetTargetMavenArtifact
		}
	}
	if kind == AssetTargetMavenArtifact && !artifact {
		return nil, "", fmt.Errorf("%w: Maven 删除目标必须是完整 artifact 或 version 根", ErrLogicalDeleteRequired)
	}
	selected, err := s.selectMavenTargetAssets(p, kind, assets)
	return selected, kind, err
}

func isMavenFileTarget(name string) bool {
	for _, suffix := range []string{".pom", ".xml", ".jar", ".war", ".ear", ".aar", ".zip", ".sha1", ".sha256", ".sha512", ".md5", ".asc", ".module"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

// isMavenLogicalRoot 判定 root 是否是一个完整的 Maven artifact 或 version 根。
//
// 判据是「该目录下存在至少一个属于本坐标的文件」，而不是「文件名恰好等于
// `<artifact>-<version>.<ext>`」。后者是曾经的写法，它漏掉了所有 classifier 与
// 时间戳构建形态——`demo-1.0-sources.jar`、`demo-1.0-20260317.215705-3.jar` 都不以
// `demo-1.0.` 起首，于是一个只含 classifier 的版本会被判定成"不是逻辑根"，
// 删除请求被拒（logical_delete_required），用户永远删不掉它。
//
// 新判据按前缀归属判断：文件名以 `<artifact>-<version>` 起首即属于本坐标
// （后续可能是 `.`、`-classifier.` 或 `-timestamp-build.`），这正好覆盖
// Maven 的全部命名形态。artifact 根同理，只要求位于某个版本子目录下。
func isMavenLogicalRoot(root string, targetType AssetOperationTargetType, assets []repository.Asset) bool {
	parts := strings.Split(root, "/")
	artifact := parts[len(parts)-1]
	version := ""
	if targetType == AssetTargetMavenVersion {
		artifact = parts[len(parts)-2]
		version = parts[len(parts)-1]
	}
	for _, asset := range assets {
		relative := strings.TrimPrefix(asset.Path, root+"/")
		segments := strings.Split(relative, "/")
		if targetType == AssetTargetMavenVersion {
			// 版本根下必须直接是文件（不是更深一层目录）。
			if len(segments) != 1 {
				continue
			}
			if mavenFileBelongsToVersion(segments[0], artifact, version) {
				return true
			}
			continue
		}
		// artifact 根下必须是 <version>/<file> 形态。
		if len(segments) == 2 && mavenFileBelongsToVersion(segments[1], artifact, segments[0]) {
			return true
		}
	}
	return false
}

func isMavenMetadataFile(name string) bool {
	for _, suffix := range checksumSuffixes {
		name = strings.TrimSuffix(name, suffix)
	}
	return name == mavenIndex || name == mavenIndex+".asc"
}

// mavenFileBelongsToVersion 判断文件名是否属于 `<artifact>:<version>` 这个坐标。
//
// 覆盖三种形态（与 classifyMavenVersionFile 的判定保持一致）：
//   - `<artifact>-<version>.<ext>`（主档）
//   - `<artifact>-<version>-<classifier>.<ext>`（classifier）
//   - `<artifact>-<version去SNAPSHOT>-<timestamp>-<build>[...].<ext>`（时间戳构建）
//
// 版本号可能自带 `-SNAPSHOT`，而时间戳构建的文件名里版本不含该后缀，
// 因此两种形态都要试；否则 SNAPSHOT 版本会被误判成"不是本坐标"。
func mavenFileBelongsToVersion(filename, artifact, version string) bool {
	prefix := artifact + "-"
	if isMavenMetadataFile(filename) || !strings.HasPrefix(filename, prefix) {
		return false
	}
	rest := strings.TrimPrefix(filename, prefix)
	for _, v := range []string{version, strings.TrimSuffix(version, "-SNAPSHOT")} {
		if v == "" {
			continue
		}
		// 版本之后必须是边界字符：`.`（主档）、`-`（classifier / 时间戳构建）。
		// 加这条是为了避免 `demo-1.0` 误吞 `demo-1.0.1.jar`（不同版本）。
		if after, ok := strings.CutPrefix(rest, v); ok {
			if after == "" || strings.HasPrefix(after, ".") || strings.HasPrefix(after, "-") {
				return true
			}
		}
	}
	return false
}

func normalizeOperationPath(raw string) (string, error) {
	p := strings.Trim(strings.TrimSpace(raw), "/")
	if p == "" || path.IsAbs(p) {
		return "", fmt.Errorf("%w: 路径不能为空或为绝对路径", ErrValidation)
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("%w: 路径非法", ErrValidation)
		}
	}
	return p, nil
}

type mavenOperationMetadata struct {
	XMLName    xml.Name  `xml:"metadata"`
	GroupID    string    `xml:"groupId,omitempty"`
	ArtifactID string    `xml:"artifactId,omitempty"`
	Version    string    `xml:"version,omitempty"`
	Plugins    *struct{} `xml:"plugins,omitempty"`
	Versioning struct {
		Snapshot         *struct{} `xml:"snapshot,omitempty"`
		SnapshotVersions *struct{} `xml:"snapshotVersions,omitempty"`
		Latest           string    `xml:"latest,omitempty"`
		Release          string    `xml:"release,omitempty"`
		Versions         struct {
			Version []string `xml:"version"`
		} `xml:"versions"`
		LastUpdated string `xml:"lastUpdated,omitempty"`
	} `xml:"versioning"`
}

func (s *deletePlanner) planMavenMetadata(repoID int64, artifactPrefix string, removed map[string]bool, created []string) ([]repository.AssetMutationItem, []string, error) {
	metadataPath := artifactPrefix + "/" + mavenIndex
	metadata, err := s.assets.GetByPath(repoID, metadataPath)
	if errors.Is(err, repository.ErrNotFound) {
		return nil, created, nil
	}
	if err != nil {
		return nil, created, err
	}
	doc, err := s.readOwnedMavenMetadata(metadata, artifactPrefix, artifactPrefix)
	if err != nil {
		return nil, created, err
	}
	original := doc.Versioning.Versions.Version
	remaining := original[:0]
	for _, v := range original {
		if !removed[v] {
			remaining = append(remaining, v)
		}
	}
	if len(remaining) == len(original) {
		return nil, created, nil
	}
	doc.Versioning.Versions.Version = remaining
	if len(remaining) == 0 {
		items, err := mavenMetadataDeletes(s.AssetService, repoID, metadata)
		return items, created, err
	}
	doc.Versioning.Latest = remaining[len(remaining)-1]
	doc.Versioning.Release = ""
	for i := len(remaining) - 1; i >= 0; i-- {
		if !strings.HasSuffix(remaining[i], "-SNAPSHOT") {
			doc.Versioning.Release = remaining[i]
			break
		}
	}
	doc.Versioning.LastUpdated = time.Now().UTC().Format("20060102150405")
	updated, err := xml.Marshal(doc)
	if err != nil {
		return nil, created, err
	}
	updated = append([]byte(xml.Header), updated...)
	return s.replaceMetadata(repoID, metadata, updated, created)
}

func mavenMetadataDeletes(s *AssetService, repoID int64, metadata *repository.Asset) ([]repository.AssetMutationItem, error) {
	result := deleteMutationItems([]repository.Asset{*metadata})
	for _, ext := range checksumSuffixes {
		if asset, err := s.assets.GetByPath(repoID, metadata.Path+ext); err != nil && !errors.Is(err, repository.ErrNotFound) {
			return nil, err
		} else if err == nil {
			result = append(result, deleteMutationItems([]repository.Asset{*asset})...)
		}
	}
	return result, nil
}

func (s *deletePlanner) replaceMetadata(repoID int64, old *repository.Asset, data []byte, created []string) ([]repository.AssetMutationItem, []string, error) {
	hash, sha1sum, md5sum, size, created, err := s.putPlannedBlob(data, created)
	if err != nil {
		return nil, created, err
	}
	updated := *old
	updated.BlobHash, updated.Sha1, updated.Md5, updated.Size = hash, sha1sum, md5sum, size
	items := []repository.AssetMutationItem{{RepositoryID: repoID, Path: old.Path, Before: old, After: &updated}}
	for _, ext := range checksumSuffixes {
		checksumAsset, err := s.assets.GetByPath(repoID, old.Path+ext)
		if errors.Is(err, repository.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, created, err
		}
		value, err := metadataChecksum(ext, data)
		if err != nil {
			return nil, created, err
		}
		checksumHash, checksumSHA1, checksumMD5, checksumSize, nextCreated, err := s.putPlannedBlob([]byte(value), created)
		if err != nil {
			return nil, created, err
		}
		created = nextCreated
		updatedChecksum := *checksumAsset
		updatedChecksum.BlobHash, updatedChecksum.Sha1, updatedChecksum.Md5, updatedChecksum.Size = checksumHash, checksumSHA1, checksumMD5, checksumSize
		items = append(items, repository.AssetMutationItem{RepositoryID: repoID, Path: checksumAsset.Path, Before: checksumAsset, After: &updatedChecksum})
	}
	return items, created, nil
}

// putPlannedBlob 为规划阶段的 blob 保留暂存保护，直至操作提交或失败回收。
func (s *deletePlanner) putPlannedBlob(data []byte, created []string) (string, string, string, int64, []string, error) {
	sum := sha256.Sum256(data)
	if s.preview {
		return hex.EncodeToString(sum[:]), "", "", int64(len(data)), created, nil
	}
	existed := s.blobs.Exists(hex.EncodeToString(sum[:]))
	hash, sha1sum, md5sum, size, err := s.putStagedBlob(bytes.NewReader(data))
	if err != nil {
		return "", "", "", 0, created, err
	}
	s.staged = append(s.staged, hash)
	if !existed {
		created = append(created, hash)
	}
	return hash, sha1sum, md5sum, size, created, nil
}

func metadataChecksum(ext string, data []byte) (string, error) {
	var sum hash.Hash
	switch ext {
	case ".md5":
		sum = md5.New()
	case ".sha1":
		sum = sha1.New()
	case ".sha256":
		sum = sha256.New()
	case ".sha512":
		sum = sha512.New()
	default:
		return "", fmt.Errorf("%w: 不支持的 Maven 校验和扩展名", ErrValidation)
	}
	_, _ = sum.Write(data)
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func (s *AssetService) readAsset(asset *repository.Asset) ([]byte, error) {
	rc, _, err := s.blobs.Open(asset.BlobHash)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(rc)
}

func (s *AssetService) resolveNpmAssetPath(repoID int64, raw string) (AssetOperationTarget, error) {
	p, err := normalizeOperationPath(raw)
	if err != nil {
		return AssetOperationTarget{}, err
	}
	if strings.Contains(p, "/-/") {
		pkg, file, _ := strings.Cut(p, "/-/")
		metadata, err := s.assets.GetByPath(repoID, pkg)
		if err != nil {
			return AssetOperationTarget{}, ErrNotFound
		}
		doc, err := s.readJSONAsset(metadata)
		if err != nil {
			return AssetOperationTarget{}, fmt.Errorf("%w: npm packument 非法", ErrConflict)
		}
		versions, _ := doc["versions"].(map[string]any)
		matches := make([]string, 0, 1)
		for version, rawVersion := range versions {
			vm, _ := rawVersion.(map[string]any)
			dist, _ := vm["dist"].(map[string]any)
			tarball, _ := dist["tarball"].(string)
			if path.Base(tarball) == file {
				matches = append(matches, version)
			}
		}
		if len(matches) != 1 {
			return AssetOperationTarget{}, fmt.Errorf("%w: tarball 未能唯一映射 npm 版本", ErrLogicalDeleteRequired)
		}
		return AssetOperationTarget{Type: AssetTargetNpmVersion, Path: pkg + "@" + matches[0]}, nil
	}
	if _, err := s.assets.GetByPath(repoID, p); err != nil {
		return AssetOperationTarget{}, mapNotFound(err)
	}
	return AssetOperationTarget{Type: AssetTargetNpmPackage, Path: p}, nil
}

// 同一包只读取和重写一次 packument。全包删除优先，重复版本按集合去重。
func collectNpmTarget(removed map[string]map[string]bool, target AssetOperationTarget) error {
	pkg, version := target.Path, ""
	if target.Type == AssetTargetNpmVersion {
		at := strings.LastIndex(pkg, "@")
		if at <= 0 || at == len(pkg)-1 {
			return fmt.Errorf("%w: npm_version 必须为 package@version", ErrValidation)
		}
		version, pkg = pkg[at+1:], pkg[:at]
	}
	pkg, err := normalizeOperationPath(pkg)
	if err != nil {
		return err
	}
	if version == "" {
		removed[pkg] = nil
		return nil
	}
	if _, ok := removed[pkg]; !ok {
		removed[pkg] = map[string]bool{}
	}
	if removed[pkg] != nil {
		removed[pkg][version] = true
	}
	return nil
}

func (s *deletePlanner) planNpmTarget(repoID int64, pkg string, removed map[string]bool, created []string) ([]repository.Asset, []repository.AssetMutationItem, []string, error) {
	packument, err := s.assets.GetByPath(repoID, pkg)
	if errors.Is(err, repository.ErrNotFound) {
		// 路径下还有资产说明这是目录而不是完整的 npm 包根（如 @scope 作用域目录、pkg/- 目录）：
		// 用户选中的目录确实存在，回「资源不存在」会误导（像是被并发删了或路径写错）。
		// 按「必须使用格式感知的逻辑删除目标」拒绝，与 Maven 选到非逻辑根时的口径一致。
		under, listErr := s.assets.ListOperationChildren(repoID, pkg, 1, 0)
		if listErr != nil {
			return nil, nil, created, listErr
		}
		if len(under) > 0 {
			return nil, nil, created, fmt.Errorf("%w: npm 删除目标必须是完整包名或 package@version", ErrLogicalDeleteRequired)
		}
	}
	if err != nil {
		return nil, nil, created, mapNotFound(err)
	}
	if removed == nil {
		assets, err := s.expandNpmPackage(repoID, pkg)
		return assets, nil, created, err
	}
	doc, err := s.readJSONAsset(packument)
	if err != nil {
		return nil, nil, created, fmt.Errorf("%w: npm packument 非法", ErrConflict)
	}
	versions, _ := doc["versions"].(map[string]any)
	paths := []repository.Asset{*packument}
	for _, version := range slices.Sorted(maps.Keys(removed)) {
		rawVersion, ok := versions[version]
		if !ok {
			return nil, nil, created, ErrNotFound
		}
		vm, _ := rawVersion.(map[string]any)
		dist, _ := vm["dist"].(map[string]any)
		if tarball, _ := dist["tarball"].(string); tarball != "" {
			asset, lookup := s.assets.GetByPath(repoID, pkg+"/-/"+path.Base(tarball))
			if lookup == nil {
				paths = append(paths, *asset)
			} else if !errors.Is(lookup, repository.ErrNotFound) {
				return nil, nil, created, lookup
			}
		}
		delete(versions, version)
		if times, ok := doc["time"].(map[string]any); ok {
			delete(times, version)
		}
	}
	if len(versions) == 0 {
		assets, err := s.expandNpmPackage(repoID, pkg)
		return assets, nil, created, err
	}
	if tags, ok := doc["dist-tags"].(map[string]any); ok {
		for tag, value := range tags {
			if v, ok := value.(string); ok && removed[v] {
				delete(tags, tag)
			}
		}
	}
	updated, err := json.Marshal(doc)
	if err != nil {
		return nil, nil, created, err
	}
	newHash, sha1sum, md5sum, size, created, err := s.putPlannedBlob(updated, created)
	if err != nil {
		return nil, nil, created, err
	}
	updatedAsset := *packument
	updatedAsset.BlobHash, updatedAsset.Sha1, updatedAsset.Md5, updatedAsset.Size = newHash, sha1sum, md5sum, size
	paths[0] = *packument
	return nil, npmVersionMutationItems(paths, updatedAsset), created, nil
}

func npmVersionMutationItems(paths []repository.Asset, updated repository.Asset) []repository.AssetMutationItem {
	items := deleteMutationItems(paths[1:])
	old := paths[0]
	items = append(items, repository.AssetMutationItem{RepositoryID: old.RepositoryID, Path: old.Path, Before: &old, After: &updated})
	return items
}

func (s *AssetService) expandNpmPackage(repoID int64, pkg string) ([]repository.Asset, error) {
	packument, err := s.assets.GetByPath(repoID, pkg)
	if err != nil {
		return nil, mapNotFound(err)
	}
	assets, err := s.assets.ListOperationChildren(repoID, pkg+"/-", maxAssetOperationItems+1, 0)
	if err != nil {
		return nil, err
	}
	assets = append([]repository.Asset{*packument}, assets...)
	if len(assets) > maxAssetOperationItems {
		return nil, ErrOperationLimit
	}
	return assets, nil
}

func (s *AssetService) readJSONAsset(asset *repository.Asset) (map[string]any, error) {
	data, err := s.readAsset(asset)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	return doc, nil
}
