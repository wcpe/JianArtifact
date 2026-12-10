package domain

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// TestRestorePreserveNodeLocalKeepsTargetSettings 是「跨机搬迁覆盖目标机节点本地配置」的回归守卫。
//
// # 曾经的 bug（BUG-0002）
//
// 恢复是整库文件替换：备份快照里的节点本地键（mihomo 路径、磁盘策略、回源 Token 等）
// 会原样盖到目标机上。跨机搬迁时，目标机因此指向**不存在的路径**、沿用来源机的
// 磁盘与回源口径——而这些键本来按 isNodeLocalSetting 就被定义为"跟着机器走、不该随备份迁移"。
//
// # 本用例守住
//
// PreserveNodeLocal 开启时：目标机自己配置过的节点本地键在恢复后保留目标机的取值；
// 未配置过的键按快照内容恢复（没什么可保留的）；非节点本地键照常随快照回滚。
func TestRestorePreserveNodeLocalKeepsTargetSettings(t *testing.T) {
	t.Parallel()

	source := newRestoreTargetFixture(t)
	source.seedAssetsForRestore(t, "nodelocal-payload")
	// 来源机配置了自己的节点本地值与非节点本地值——恢复后它们本该出现在新库里。
	writeFixtureSettings(t, source.dbPath, map[string]string{
		SettingKeyMihomoBin:           "/source-machine/bin/mihomo",
		SettingKeyTrashRetentionDays:  "99",
		SettingKeyPublicURL:           "https://source.example.com",
		"retention_default_keep_days": "30",
	})
	pkgPath := source.generateRestorePackage(t)

	target := newRestoreTargetFixture(t)
	// 目标机自己配置了同键不同值——这些是"跟着这台机器走"的配置，搬迁不该覆盖。
	writeFixtureSettings(t, target.dbPath, map[string]string{
		SettingKeyMihomoBin:          "/target-machine/bin/mihomo.exe",
		SettingKeyTrashRetentionDays: "7",
	})

	if _, err := target.svc.Stage(t.Context(), RestoreRequest{
		SourcePath: pkgPath, Origin: "url", Operator: "tester", Overwrite: true,
		PreserveNodeLocal: true,
	}); err != nil {
		t.Fatalf("Stage：%v", err)
	}
	_ = target.db.Close()
	applied, outcome, err := ApplyPendingRestore(target.dir, target.dbPath, filepath.Join(target.dir, "blobs"))
	if err != nil || !applied {
		t.Fatalf("ApplyPendingRestore：applied=%v err=%v", applied, err)
	}
	if outcome.NodeLocalPreserved == 0 {
		t.Fatal("搬迁模式应写回节点本地设置，实际 0 项")
	}

	reopened, err := persistence.Open(target.dbPath)
	if err != nil {
		t.Fatalf("重开数据库：%v", err)
	}
	defer func() { _ = reopened.Close() }()
	repo := repository.NewSettingRepo(reopened)

	// 核心断言一：目标机自己配置过的节点本地键，恢复后仍是目标机的取值。
	if v, err := repo.Get(SettingKeyMihomoBin); err != nil || v != "/target-machine/bin/mihomo.exe" {
		t.Fatalf("mihomo 路径应保留目标机取值，实得 %q err=%v", v, err)
	}
	if v, err := repo.Get(SettingKeyTrashRetentionDays); err != nil || v != "7" {
		t.Fatalf("回收站保留天数应保留目标机取值，实得 %q err=%v", v, err)
	}
	// 核心断言二：目标机没配置过的节点本地键（public_url）按快照内容落地——
	// 没什么可保留的，快照填充是合理兜底。
	if v, err := repo.Get(SettingKeyPublicURL); err != nil || v != "https://source.example.com" {
		t.Fatalf("未配置的节点本地键应随快照落地，实得 %q err=%v", v, err)
	}
	// 核心断言三：非节点本地键不受保护，照常随快照回滚。
	if v, err := repo.Get("retention_default_keep_days"); err != nil || v != "30" {
		t.Fatalf("非节点本地键应随快照回滚，实得 %q err=%v", v, err)
	}

	if !strings.Contains(outcome.Summary(), "保留节点本地设置") {
		t.Fatalf("恢复摘要应体现保留数量：%s", outcome.Summary())
	}
}

// TestRestoreWithoutPreserveNodeLocalRollsBack 守住默认口径：
// 不开搬迁模式时（同机灾难恢复），节点本地键照常随快照回滚——保真恢复本来就是目的。
func TestRestoreWithoutPreserveNodeLocalRollsBack(t *testing.T) {
	t.Parallel()

	source := newRestoreTargetFixture(t)
	source.seedAssetsForRestore(t, "fidelity-payload")
	writeFixtureSettings(t, source.dbPath, map[string]string{
		SettingKeyMihomoBin: "/source-machine/bin/mihomo",
	})
	pkgPath := source.generateRestorePackage(t)

	target := newRestoreTargetFixture(t)
	writeFixtureSettings(t, target.dbPath, map[string]string{
		SettingKeyMihomoBin: "/target-machine/bin/mihomo",
	})

	if _, err := target.svc.Stage(t.Context(), RestoreRequest{
		SourcePath: pkgPath, Origin: "local", Operator: "tester", Overwrite: true,
	}); err != nil {
		t.Fatalf("Stage：%v", err)
	}
	_ = target.db.Close()
	applied, outcome, err := ApplyPendingRestore(target.dir, target.dbPath, filepath.Join(target.dir, "blobs"))
	if err != nil || !applied {
		t.Fatalf("ApplyPendingRestore：applied=%v err=%v", applied, err)
	}
	if outcome.NodeLocalPreserved != 0 {
		t.Fatalf("未开搬迁模式不应写回节点本地设置，实得 %d 项", outcome.NodeLocalPreserved)
	}

	reopened, err := persistence.Open(target.dbPath)
	if err != nil {
		t.Fatalf("重开数据库：%v", err)
	}
	defer func() { _ = reopened.Close() }()
	repo := repository.NewSettingRepo(reopened)
	if v, err := repo.Get(SettingKeyMihomoBin); err != nil || v != "/source-machine/bin/mihomo" {
		t.Fatalf("同机恢复应随快照回滚，实得 %q err=%v", v, err)
	}
}

// writeFixtureSettings 直接经 persistence 层写设置行——夹具要的是"库里存着这些键"，
// 不是走业务层校验（业务层会拒绝未知键、触发 mihomo 变更钩子，都不是本测试关心的）。
func writeFixtureSettings(t *testing.T, dbPath string, values map[string]string) {
	t.Helper()
	db, err := persistence.Open(dbPath)
	if err != nil {
		t.Fatalf("打开夹具库：%v", err)
	}
	defer func() { _ = db.Close() }()
	for k, v := range values {
		if _, err := db.Exec(
			`INSERT OR REPLACE INTO setting (key, value, updated_at) VALUES (?, ?, datetime('now'))`,
			k, v); err != nil {
			t.Fatalf("写设置 %s：%v", k, err)
		}
	}
}

