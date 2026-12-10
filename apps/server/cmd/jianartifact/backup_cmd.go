package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/archive"
	"github.com/wcpe/jianartifact/apps/server/internal/config"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
	"golang.org/x/term"
)

// backupLinkTTL 约束与 Web 端 /link 保持一致，避免 CLI 签出超长有效期链接。
const (
	backupLinkCLIMinTTL = time.Minute
	backupLinkCLIMaxTTL = 24 * time.Hour
)

// backupCmd 执行备份包离线运维子命令。
func backupCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法：jianartifact backup <create|list|verify|drill|link|delete|import>")
	}
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("加载配置：%w", err)
	}
	svc, err := openServices(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = svc.db.Close() }()

	switch args[0] {
	case "create":
		return backupCreate(svc, args[1:])
	case "list":
		return backupList(svc, args[1:])
	case "verify":
		return backupVerify(svc, args[1:])
	case "drill":
		return backupDrill(svc, args[1:])
	case "link":
		return backupLink(svc, cfg, args[1:])
	case "delete":
		return backupDelete(svc, args[1:])
	case "import":
		return backupImport(svc, cfg, args[1:])
	default:
		return fmt.Errorf("未知 backup 子命令：%s（支持 create / list / verify / drill / link / delete / import）", args[0])
	}
}

// backupCreate 生成一个备份包并登记。
func backupCreate(svc *appServices, args []string) error {
	mode := optionalOption(args, "--mode")
	if mode == "" {
		mode = string(archive.ModeHot)
	}
	if mode != string(archive.ModeHot) && mode != string(archive.ModeFrozen) {
		return fmt.Errorf("--mode 只能是 hot 或 frozen，实际 %q", mode)
	}
	if mode == string(archive.ModeFrozen) {
		fmt.Fprintln(os.Stderr, "提示：frozen 模式假定本地写入已停止。CLI 无法冻结运行中的服务；")
		fmt.Fprintln(os.Stderr, "      若服务仍在运行，请改用 Web 的冻结窗口，或先停止服务再执行本命令。")
	}

	base := optionalOption(args, "--base")
	if base != "" {
		fmt.Fprintf(os.Stderr, "提示：以基线包 %s 生成增量差包，只携带新增 blob，缩短传输窗口。\n", base)
	}

	started := time.Now()
	rec, err := svc.backupSvc.Generate(context.Background(), domain.CreateBackupOptions{
		Mode:          archive.Mode(mode),
		Label:         optionalOption(args, "--label"),
		BasePackageID: base,
	})
	if err != nil {
		return fmt.Errorf("生成备份包：%w", err)
	}
	fmt.Printf("已生成备份包 %s\n", rec.PackageID)
	fmt.Printf("  模式：%s\n", rec.Mode)
	if rec.BasePackageID != "" {
		fmt.Printf("  基线：%s（增量差包）\n", rec.BasePackageID)
	}
	fmt.Printf("  大小：%d 字节\n", rec.SizeBytes)
	fmt.Printf("  耗时：%s\n", time.Since(started).Round(time.Millisecond))
	fmt.Printf("  路径：%s\n", svc.backupSvc.PackagePath(rec.PackageID))
	return nil
}

// backupList 列出本机备份包。
func backupList(svc *appServices, args []string) error {
	items, err := svc.backupSvc.List(500, 0)
	if err != nil {
		return fmt.Errorf("读取备份列表：%w", err)
	}
	if flagPresent(args, "--json") {
		data, err := json.MarshalIndent(items, "", "  ")
		if err != nil {
			return fmt.Errorf("序列化备份列表：%w", err)
		}
		fmt.Println(string(data))
		return nil
	}
	if len(items) == 0 {
		fmt.Println("暂无备份包。")
		return nil
	}
	fmt.Printf("%-34s %-6s %-12s %14s  %s\n", "包标识", "模式", "状态", "大小(字节)", "创建时间")
	for _, it := range items {
		summary := it.ErrorSummary
		if summary != "" {
			summary = "  " + summary
		}
		base := ""
		if it.BasePackageID != "" {
			base = "  基线=" + it.BasePackageID
		}
		fmt.Printf("%-34s %-6s %-12s %14d  %s%s%s\n", it.PackageID, it.Mode, it.Status, it.SizeBytes, it.CreatedAt, summary, base)
	}
	return nil
}

// backupVerify 校验备份包；target 可以是已登记的包标识，也可以是归档文件路径
// （用于校验通过其他通道拿到的包）。
func backupVerify(svc *appServices, args []string) error {
	target := positionalArg(args)
	if target == "" {
		return fmt.Errorf("用法：jianartifact backup verify <包标识|归档路径> [--deep]")
	}
	deep := flagPresent(args, "--deep")

	path := target
	if _, err := svc.backupSvc.Get(target); err == nil {
		path = svc.backupSvc.PackagePath(target)
	} else if _, statErr := os.Stat(target); statErr != nil {
		return fmt.Errorf("既不是已登记的包标识，也不是可读文件：%s", target)
	}

	reader, manifest, err := archive.Open(path)
	if err != nil {
		return fmt.Errorf("打开备份包：%w", err)
	}
	if err := reader.Verify(deep); err != nil {
		return fmt.Errorf("校验未通过：%w", err)
	}
	level := "快速（校验 db 与索引摘要）"
	if deep {
		level = "深度（逐 blob 比对内容摘要）"
	}
	fmt.Printf("校验通过：%s\n", manifest.PackageID)
	fmt.Printf("  校验强度：%s\n", level)
	fmt.Printf("  制品 %d 件，blob %d 个（%d 字节）\n",
		manifest.Counts.Assets, manifest.Blobs.Count, manifest.Blobs.TotalBytes)
	return nil
}

// backupDrill 对已登记的备份包执行一次恢复演练：在隔离临时目录里真解包、真校验，
// 产出结构化报告并落库。CLI 走同步等待，包大时会跑一会儿。
//
// 与 backup verify 的区别：verify 只校验归档自身（可对任意文件路径），
// drill 额外真解包、对解出的 SQLite 跑 quick_check、写报告落库——
// 它回答的是"这份包真的能恢复吗"，而不是"这个归档字节完整吗"。
// 演练是**只读路径**：绝不写 restore.pending / restore-staging/（那是真导入的副作用）。
func backupDrill(svc *appServices, args []string) error {
	packageID := positionalArg(args)
	if packageID == "" {
		return fmt.Errorf("用法：jianartifact backup drill <包标识> [--level shallow|deep]（默认 deep）")
	}
	level := optionalOption(args, "--level")
	if level == "" {
		// 与服务端 / API 默认一致：默认深校验。浅校验对"内容被篡改但结构完好"的包会漏判。
		level = repository.VerificationLevelDeep
	}
	if level != repository.VerificationLevelShallow && level != repository.VerificationLevelDeep {
		return fmt.Errorf("--level 只能是 shallow 或 deep，实际 %q", level)
	}

	started := time.Now()
	result, err := svc.backupDrillSvc.Drill(context.Background(), packageID, domain.DrillBackupOptions{Level: level})
	if err != nil {
		return fmt.Errorf("恢复演练：%w", err)
	}

	fmt.Printf("恢复演练完成：%s\n", result.PackageID)
	fmt.Printf("  级别：%s\n", result.Level)
	fmt.Printf("  结论：%s\n", drillVerdict(result.OK))
	fmt.Printf("  耗时：%s\n", time.Since(started).Round(time.Millisecond))
	fmt.Printf("  报告：编号 %d（已落库，可查历史）\n", result.Verification.ID)
	for _, check := range result.Checks {
		mark := "通过"
		if !check.OK {
			mark = "失败"
		}
		fmt.Printf("  - [%s] %s：%s\n", mark, check.Name, check.Detail)
	}
	if !result.OK {
		fmt.Fprintf(os.Stderr, "演练未通过：%s\n", result.ErrorSummary)
		fmt.Fprintln(os.Stderr, "提示：报告已如实记录失败原因，未做任何修饰；包体未被修改。")
		// 非零退出，便于脚本与 CI 判定。
		return fmt.Errorf("演练结论为失败：%s", result.ErrorSummary)
	}
	return nil
}

// drillVerdict 把布尔结论翻成中文，避免输出裸 true/false。
func drillVerdict(ok bool) string {
	if ok {
		return "通过（该包可恢复）"
	}
	return "未通过（该包存在不可恢复的问题）"
}

// backupLink 签发带时效的下载链接，供新机器直接拉取。
func backupLink(svc *appServices, cfg *config.Config, args []string) error {
	packageID := positionalArg(args)
	if packageID == "" {
		return fmt.Errorf("用法：jianartifact backup link <包标识> [--ttl 30m] [--base https://对外地址]")
	}
	if _, err := svc.backupSvc.Get(packageID); err != nil {
		return err
	}

	ttl := 30 * time.Minute
	if raw := optionalOption(args, "--ttl"); raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			return fmt.Errorf("--ttl 解析失败（示例 30m / 2h）：%w", err)
		}
		ttl = parsed
	}
	if ttl < backupLinkCLIMinTTL {
		ttl = backupLinkCLIMinTTL
	}
	if ttl > backupLinkCLIMaxTTL {
		ttl = backupLinkCLIMaxTTL
	}

	base := strings.TrimRight(optionalOption(args, "--base"), "/")
	if base == "" {
		base = strings.TrimRight(cfg.PublicURL, "/")
	}
	if base == "" {
		return fmt.Errorf("缺少对外基址：请用 --base 指定（例如 https://maven.example.com）")
	}

	exp := time.Now().Add(ttl)
	signer := domain.NewBackupLinkSigner(cfg.JWTSecret)
	fmt.Printf("%s/api/v1/backups/%s/download?exp=%d&token=%s\n",
		base, packageID, exp.Unix(), signer.Sign(packageID, exp))
	fmt.Fprintf(os.Stderr, "有效期至 %s（%s 后失效）\n", exp.Format(time.RFC3339), ttl)
	return nil
}

// backupDelete 删除备份包。
func backupDelete(svc *appServices, args []string) error {
	packageID := positionalArg(args)
	if packageID == "" {
		return fmt.Errorf("用法：jianartifact backup delete <包标识>")
	}
	if err := svc.backupSvc.Delete(packageID); err != nil {
		return err
	}
	fmt.Printf("已删除备份包 %s\n", packageID)
	return nil
}

// backupImport 导入一个节点备份包：校验 → 暂存 → 合并 blob → 写待生效标记，重启后生效。
func backupImport(svc *appServices, cfg *config.Config, args []string) error {
	src := positionalArg(args)
	if src == "" {
		return fmt.Errorf("用法：jianartifact backup import <归档路径> [--overwrite] [--deep] [--preserve-node-local] [--yes]")
	}
	overwrite := flagPresent(args, "--overwrite")
	deep := flagPresent(args, "--deep")
	yes := flagPresent(args, "--yes")
	// CLI 导入默认按同机灾难恢复处理（保真恢复是目的）；跨机搬迁显式加
	// --preserve-node-local，目标机自己的节点本地设置才不随来源快照回滚。
	preserveNodeLocal := flagPresent(args, "--preserve-node-local")

	restore := domain.NewRestoreService(svc.db, cfg.DataDir, cfg.DBPath, cfg.BlobDir)

	// 目标非空需二次确认：仅交互式终端且未显式 --yes 时提问；无 TTY 时 --overwrite 即视为已确认。
	targetNonEmpty, err := restore.TargetNonEmpty()
	if err != nil {
		return fmt.Errorf("检查目标实例：%w", err)
	}
	if targetNonEmpty {
		if !overwrite {
			return fmt.Errorf("目标实例非空，导入将覆盖现有数据；若确认覆盖请加 --overwrite")
		}
		if !yes && isInteractiveTerminal() {
			if !confirmOverwrite() {
				return fmt.Errorf("已取消：未确认覆盖目标实例")
			}
		}
	}

	res, err := restore.Stage(context.Background(), domain.RestoreRequest{
		SourcePath:        src,
		Origin:            "cli",
		Operator:          "cli",
		Overwrite:         overwrite,
		Deep:              deep,
		PreserveNodeLocal: preserveNodeLocal,
	})
	if err != nil {
		// 失败路径由 Stage 保证不留标记、不留暂存目录。
		return fmt.Errorf("导入备份包：%w", err)
	}

	fmt.Printf("已暂存备份包 %s，待重启生效\n", res.Manifest.PackageID)
	fmt.Printf("  制品 %d 件，blob 合并 %d / 跳过 %d\n", res.Manifest.Counts.Assets, res.BlobMerged, res.BlobSkipped)
	fmt.Printf("  暂存路径：%s\n", res.PendingPath)
	fmt.Fprintln(os.Stderr, "提示：需重启服务后生效（下次启动自动完成数据库原子替换，并保留 pre-restore 回滚备份）。")
	fmt.Fprintf(os.Stderr, "回滚备份将落于 %s/pre-restore-<UTC时间戳>/%s\n",
		cfg.DataDir, filepath.Base(cfg.DBPath))
	warnIfMarkerOwnerDiffers(res.PendingPath)
	return nil
}

// warnIfMarkerOwnerDiffers 在导入成功后校验待生效标记的属主，必要时给出明确提示。
//
// 为什么要在这里查（实测事故）：用 sudo 跑 CLI 导入时，标记与暂存目录的属主成了 root，
// 而服务以普通用户运行、读不了它。旧实现会因此**起不来**（启动失败 → systemd 重启 →
// 仍读不了 → 再失败，现场只看到全站 502），重启计数在测试站上冲到过 86。
// 服务侧现已改为"读不了就跳过并告警、不阻止启动"，但**更该做的是在问题产生的当场就点出来**：
// 此时人还在终端前，改属主只是顺手一条命令；等到下次重启才发现，代价是整站停机。
//
// 判据是"标记属主 vs **数据目录属主**"，不是"标记属主 vs 当前进程"。
// 后者在 sudo 下会失效：此时 euid=0 与文件 uid=0 相等，被误判为"同属主"而静默放过——
// 这正是第一版实现漏报的原因（实测踩到）。数据目录的属主才是**服务身份**的可靠代理：
// 服务要能读写自己的数据目录，两者属主必然一致；而 sudo 建出的标记属主是 root。
func warnIfMarkerOwnerDiffers(markerPath string) {
	if msg := markerOwnerMismatchHint(markerPath); msg != "" {
		fmt.Fprint(os.Stderr, msg)
	}
}

// markerOwnerMismatchHint 返回"标记属主与服务身份不一致"的告警文案；一致或无法判定时返回空串。
//
// 抽成独立纯函数是为了**可被直接测试**两个分支：走真实文件需要构造"属主不同"的状态，
// 而那需要 root 或第二个用户，在开发机（Windows + 管理员）上根本造不出来——
// 一个只能在特定环境跑的守卫等于没有守卫。第一版实现正是因为没有这条测试，
// 把一个在 sudo 下永远不触发的判据（euid 比文件 uid）当成了正确实现，实测漏报。
func markerOwnerMismatchHint(markerPath string) string {
	info, err := os.Stat(markerPath)
	if err != nil {
		return ""
	}
	markerUID, ok := fileOwnerUID(info)
	if !ok {
		return "" // 平台不支持（Windows）或取不到：不猜、不打扰
	}
	// 数据目录（标记所在目录）的属主 = 服务运行身份。
	dirInfo, err := os.Stat(filepath.Dir(markerPath))
	if err != nil {
		return ""
	}
	dirUID, ok := fileOwnerUID(dirInfo)
	if !ok {
		return ""
	}
	if markerUID == dirUID {
		return "" // 与数据目录同属主：服务读得到，正常
	}
	return fmt.Sprintf(
		"\n⚠ 待生效标记的属主与数据目录不同，服务可能读不了它：\n"+
			"    %s：文件 uid=%d，数据目录 uid=%d\n"+
			"    若服务以数据目录的属主身份运行（常见），下次启动将无法应用这份恢复。\n"+
			"    这通常是因为用 sudo 跑了 CLI；请在重启前把属主改回数据目录的属主：\n"+
			"        sudo chown -R --reference=%s %s %s\n",
		markerPath, markerUID, dirUID,
		filepath.Dir(markerPath), filepath.Dir(markerPath), markerPath)
}

// isInteractiveTerminal 报告标准输入是否为交互式终端（TTY）。
func isInteractiveTerminal() bool {
	return term.IsTerminal(int(os.Stdin.Fd()))
}

// confirmOverwrite 向终端询问是否覆盖非空目标；非 y/yes 均视为拒绝。
func confirmOverwrite() bool {
	fmt.Fprint(os.Stderr, "目标实例非空，确认覆盖？[y/N] ")
	var ans string
	if _, err := fmt.Scanln(&ans); err != nil {
		return false
	}
	ans = strings.ToLower(strings.TrimSpace(ans))
	return ans == "y" || ans == "yes"
}

// optionalOption 读取形如 --key value 的可选参数；缺省返回空串。
func optionalOption(args []string, key string) string {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == key {
			return strings.TrimSpace(args[index+1])
		}
	}
	return ""
}

// flagPresent 判断布尔开关是否出现。
func flagPresent(args []string, name string) bool {
	for _, arg := range args {
		if arg == name {
			return true
		}
	}
	return false
}

// positionalArg 返回第一个位置参数，跳过开关及其取值（--key value 形式）。
func positionalArg(args []string) string {
	skipNext := false
	for _, arg := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if strings.HasPrefix(arg, "--") {
			skipNext = true
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		return arg
	}
	return ""
}
