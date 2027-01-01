package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"

	"github.com/wcpe/jianartifact/apps/server/internal/api"
	"github.com/wcpe/jianartifact/apps/server/internal/config"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/migration/runner"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// adminCmd 分发 admin 子命令：reset / backfill-checksums / backfill-times。
func adminCmd(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("用法：jianartifact admin <reset|backfill-checksums|backfill-times> [参数]")
	}
	switch args[0] {
	case "recovery":
		if len(args) > 1 && args[1] == "rebuild" {
			return adminRebuild(args[2:])
		}
		if len(args) != 2 {
			return fmt.Errorf("用法：admin recovery init|challenge|seal|rebuild")
		}
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		return domain.OfflineRecovery(cfg.DataDir, cfg.DBPath, args[1])
	case "reset":
		return adminReset(args[1:])
	case "backfill-checksums":
		return adminBackfillChecksums(args[1:])
	case "backfill-times":
		return adminBackfillTimes(args[1:])
	case "emit-asset-times":
		return adminEmitAssetTimes(args[1:])
	case "mfa-claim":
		return adminMfaClaim(args[1:])
	default:
		return fmt.Errorf("未知 admin 子命令：%s（支持 reset / backfill-checksums / backfill-times / emit-asset-times）", args[0])
	}
}

// adminBackfillChecksums 离线回填 asset 表中缺失的 sha1/md5：从内容寻址 blob 流式计算并写库。
// --batch 控制单批上限；--all 循环直到无剩余（或本批无更新）。
func adminBackfillChecksums(args []string) error {
	fs := flag.NewFlagSet("admin backfill-checksums", flag.ContinueOnError)
	batch := fs.Int("batch", 500, "单批最多处理条数")
	all := fs.Bool("all", false, "循环处理直至无剩余")
	if err := fs.Parse(args); err != nil {
		return err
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

	totalUpdated, totalSkipped := 0, 0
	for {
		res, err := svc.assetSvc.BackfillChecksums(*batch)
		if err != nil {
			return fmt.Errorf("回填校验和：%w", err)
		}
		totalUpdated += res.Updated
		totalSkipped += res.Skipped
		fmt.Printf("本批：扫描 %d，更新 %d，跳过 %d，剩余 %d\n",
			res.Scanned, res.Updated, res.Skipped, res.Remaining)
		if !*all || res.Remaining == 0 || res.Scanned == 0 {
			break
		}
		// 本批全跳过且仍有剩余 → 避免死循环（blob 缺失无法补）
		if res.Updated == 0 {
			fmt.Println("本批无成功更新，停止（可能 blob 缺失）。")
			break
		}
	}
	fmt.Printf("合计：更新 %d，跳过 %d。\n", totalUpdated, totalSkipped)
	return nil
}

// adminBackfillTimes 从源 Nexus 拉取资产元数据（blobCreated/lastModified），
// 回填本地 asset 的 created_at/updated_at，使时间与源完全对齐。
// --url 必填；--repos 逗号分隔（默认取本机全部 hosted 仓库）；--cred user:pass 可选；--batch 单批上限。
func adminBackfillTimes(args []string) error {
	fs := flag.NewFlagSet("admin backfill-times", flag.ContinueOnError)
	baseURL := fs.String("url", "", "源 Nexus 基址（如 https://maven.example.com）")
	repoList := fs.String("repos", "", "仓库名逗号分隔；空则取本机全部 hosted 仓库")
	cred := fs.String("cred", "", "源凭据 user:pass 或 token（可选，匿名拉取可省）")
	batch := fs.Int("batch", 1000, "单批最多处理条数")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *baseURL == "" {
		return errors.New("--url 必填（源 Nexus 基址）")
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

	// 确定仓库列表：--repos 优先，否则本机全部 hosted 仓库。
	var repoNames []string
	if *repoList != "" {
		for _, n := range strings.Split(*repoList, ",") {
			if n = strings.TrimSpace(n); n != "" {
				repoNames = append(repoNames, n)
			}
		}
	} else {
		repos, _, err := svc.repoSvc.List(1000, 0)
		if err != nil {
			return fmt.Errorf("列出仓库：%w", err)
		}
		for _, r := range repos {
			if r.Type == "hosted" {
				repoNames = append(repoNames, r.Name)
			}
		}
	}
	if len(repoNames) == 0 {
		return errors.New("没有可回填的仓库（--repos 未指定且本机无 hosted 仓库）")
	}

	ctx := context.Background()
	// 并行拉取各仓库源清单（分页经隧道较慢，仓库间并发可显著缩短总耗时）。
	var mu sync.Mutex
	var entries []domain.AssetTimeEntry
	var wg sync.WaitGroup
	for _, name := range repoNames {
		wg.Add(1)
		go func(repo string) {
			defer wg.Done()
			assets, err := runner.ListAllAssets(ctx, *baseURL, repo, *cred)
			if err != nil {
				fmt.Fprintf(os.Stderr, "仓库 %s 拉取清单失败：%v\n", repo, err)
				return
			}
			local := make([]domain.AssetTimeEntry, 0, len(assets))
			for _, a := range assets {
				created, err1 := parseNexusTime(a.BlobCreated)
				updated, err2 := parseNexusTime(a.LastModified)
				if err1 != nil || err2 != nil {
					continue
				}
				local = append(local, domain.AssetTimeEntry{
					RepoName: repo, Path: a.Path, CreatedAt: created, UpdatedAt: updated,
				})
			}
			mu.Lock()
			entries = append(entries, local...)
			mu.Unlock()
			fmt.Printf("仓库 %s：源清单 %d 条，有效时间 %d 条\n", repo, len(assets), len(local))
		}(name)
	}
	wg.Wait()

	if len(entries) == 0 {
		return errors.New("未拉取到任何带有效时间的资产（检查 --url/--repos/--cred）")
	}

	res, err := svc.assetSvc.BackfillTimes(entries, *batch)
	if err != nil {
		return fmt.Errorf("回填时间：%w", err)
	}
	fmt.Printf("回填完成：源条目 %d，更新时间 %d，跳过 %d（本地无此资产/时间非法）。\n",
		res.Scanned, res.Updated, res.Skipped)
	return nil
}

// adminEmitAssetTimes 为全部资产重新记录带创建/更新时间的 put 变更，
// 对端复制应用后自动同步 created_at/updated_at（无需在对端单独回填）。
func adminEmitAssetTimes(args []string) error {
	fs := flag.NewFlagSet("admin emit-asset-times", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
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

	res, err := svc.assetSvc.EmitTimeChanges()
	if err != nil {
		return fmt.Errorf("登记时间变更：%w", err)
	}
	fmt.Printf("已登记 %d 条带时间的资产变更，对端复制应用后时间自动同步。\n", res.Updated)
	return nil
}

// parseNexusTime 把 Nexus 的 RFC3339（如 2021-12-01T08:03:30.570+00:00）转为
// 与库内一致的 UTC "YYYY-MM-DD HH:MM:SS"；空或非法返回错误。
func parseNexusTime(s string) (string, error) {
	if s == "" {
		return "", errors.New("时间字段为空")
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return "", err
	}
	return t.UTC().Format("2006-01-02 15:04:05"), nil
}

// adminReset 离线直连 SQLite 重置 / 创建管理员账号与口令：
// 该用户名不存在则以 admin 角色创建；已存在则重置口令并确保 admin / active。
// 未提供 --password 时交互式安全录入（不回显）。用于账号锁死后的恢复。
// adminMfaClaim 本机受控出具一次性 claim_admin 认领票（仅 OS 授权操作者可执行本命令）。
// 票绑定目标账号当前代次，15 分钟/5 次尝试；明文仅此处展示一次，用于网页认领恢复重绑。
func adminMfaClaim(args []string) error {
	fs := flag.NewFlagSet("admin mfa-claim", flag.ContinueOnError)
	username := fs.String("username", "", "目标账号用户名")
	reason := fs.String("reason", "", "认领原因（审计留痕）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *username == "" {
		return errors.New("必须提供 --username")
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
	if svc.mfaSvc == nil {
		return errors.New("强认证服务未装配（因子密钥缺失）")
	}
	t, err := svc.mfaSvc.IssueClaimTicket(context.Background(), *username,
		repository.ClaimPurposeAdmin, "cli", *reason)
	if err != nil {
		return fmt.Errorf("出具认领票失败：%w", err)
	}
	fmt.Printf("已为账号 %q 出具一次性认领票（%s 过期，仅展示一次）：\n%s\n",
		t.Username, t.ExpiresAt.Local().Format("2006-01-02 15:04:05"), t.Ticket)
	return nil
}

func adminReset(args []string) error {
	fs := flag.NewFlagSet("admin reset", flag.ContinueOnError)
	username := fs.String("username", "admin", "管理员用户名")
	password := fs.String("password", "", "管理员口令；留空则交互式安全录入")
	if err := fs.Parse(args); err != nil {
		return err
	}

	pw := *password
	if pw == "" {
		entered, err := readPasswordTwice()
		if err != nil {
			return err
		}
		pw = entered
	}
	if pw == "" {
		return errors.New("口令不能为空")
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

	existing, err := svc.users.GetByUsername(*username)
	switch {
	case err == nil:
		if err := svc.userSvc.ChangePassword(existing.ID, pw); err != nil {
			return fmt.Errorf("重置口令：%w", err)
		}
		webLoginDisabled := false
		if _, err := svc.userSvc.Update(existing.ID, "admin", "active", &webLoginDisabled); err != nil {
			return fmt.Errorf("恢复管理员角色 / 状态：%w", err)
		}
		fmt.Printf("已重置管理员 %q 的口令。\n", *username)
	case errors.Is(err, repository.ErrNotFound):
		if _, err := svc.userSvc.Create(*username, pw, "admin"); err != nil {
			return fmt.Errorf("创建管理员：%w", err)
		}
		fmt.Printf("已创建管理员 %q。\n", *username)
	default:
		return fmt.Errorf("查询用户：%w", err)
	}
	return nil
}

// readPasswordTwice 从终端安全读取口令两次并校验一致（不回显）。
func readPasswordTwice() (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", errors.New("非交互式终端，请通过 --password 提供口令")
	}
	fmt.Fprint(os.Stderr, "请输入新口令：")
	first, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", fmt.Errorf("读取口令：%w", err)
	}
	fmt.Fprint(os.Stderr, "请再次输入：")
	second, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", fmt.Errorf("读取口令：%w", err)
	}
	if string(first) != string(second) {
		return "", errors.New("两次输入的口令不一致")
	}
	return string(first), nil
}

// statusCmd 打印运行时 / 静态状态：服务在跑则在线探测 /api/v1/status，
// 否则回退输出版本与解析后的配置（data 目录、DB 路径、监听地址、迁移版本）。
func statusCmd() error {
	if probeOnlineStatus() {
		return nil
	}
	return printOfflineStatus()
}

// probeOnlineStatus 尝试在线探测本地 /api/v1/status；成功打印并返回 true。
func probeOnlineStatus() bool {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(statusURL())
	if err != nil {
		return false
	}
	defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	var info api.StatusInfo
	if err := decodeJSON(resp.Body, &info); err != nil {
		return false
	}
	fmt.Println("状态：运行中")
	fmt.Printf("  版本：%s\n", info.Version)
	fmt.Printf("  就绪：%t\n", info.Ready)
	fmt.Printf("  已初始化：%t\n", info.Initialized)
	fmt.Printf("  迁移版本：%s\n", info.MigrationVersion)
	fmt.Printf("  用户数：%d\n", info.UserCount)
	return true
}

// printOfflineStatus 输出版本与解析后的配置（服务未运行时）。
func printOfflineStatus() error {
	fmt.Println("状态：未运行（离线）")
	fmt.Printf("  版本：%s\n", version)
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("加载配置：%w", err)
	}
	fmt.Printf("  data 目录：%s\n", cfg.DataDir)
	fmt.Printf("  DB 路径：%s\n", cfg.DBPath)
	fmt.Printf("  监听地址：%s\n", cfg.HTTPAddr)

	if db, err := openServices(cfg); err == nil {
		defer func() { _ = db.db.Close() }()
		if v, err := db.db.CurrentVersion(); err == nil {
			fmt.Printf("  迁移版本：%s\n", v)
		}
		if n, err := db.userSvc.Count(); err == nil {
			fmt.Printf("  用户数：%d\n", n)
		}
	}
	return nil
}

// statusURL 组装本地状态探测地址。
func statusURL() string {
	addr := listenAddr()
	host, port := "127.0.0.1", "8080"
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		if addr[:i] != "" {
			host = addr[:i]
		}
		if addr[i+1:] != "" {
			port = addr[i+1:]
		}
	}
	if host == "0.0.0.0" || host == "" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s:%s/api/v1/status", host, port)
}

// decodeJSON 解析 JSON 响应体到 dst。
func decodeJSON(r io.Reader, dst any) error {
	return json.NewDecoder(bufio.NewReader(r)).Decode(dst)
}

// adminRebuild 只从终端或显式标准输入读取新口令，避免把秘密放到命令行。
func adminRebuild(args []string) error {
	fs := flag.NewFlagSet("admin recovery rebuild", flag.ContinueOnError)
	src := fs.String("archive", "", "隔离保存的完整备份")
	name := fs.String("username", "", "重新认领的管理员账号")
	reason := fs.String("reason", "", "重建原因")
	stdin := fs.Bool("password-stdin", false, "从标准输入读取一行新口令")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *src == "" || *name == "" || *reason == "" {
		return errors.New("请明确提供 --archive、--username 和 --reason")
	}
	var pw string
	var err error
	if *stdin {
		raw, e := io.ReadAll(io.LimitReader(os.Stdin, 259))
		if e != nil {
			return e
		}
		pw = strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r")
		if len(raw) > 258 || strings.ContainsAny(pw, "\r\n") {
			return errors.New("口令须为单行")
		}
	} else {
		pw, err = readPasswordTwice()
		if err != nil {
			return err
		}
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err = domain.RebuildOffline(cfg.DataDir, cfg.DBPath, *src, *name, pw, *reason); err != nil {
		return err
	}
	fmt.Println("原包已隔离，旧账号、权限和制品未导入。请从本机审核入口完成 MFA 后确认新库。")
	return nil
}
