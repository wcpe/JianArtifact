package repository_test

import (
	"bytes"
	"fmt"
	"log"
	"path/filepath"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// 本文件是核心路径基准的 SQLite 元数据部分：`repository` 表与 `asset` 表的写入与按路径读取。
//
// 测量纪律：建库（Open + Migrate）与播种一律在 b.ResetTimer() 之前完成，计时区间内只有被测量的那一次读写。
// 写入类基准每轮用**新主键/新路径**，否则会退化成「更新同一行」而非插入。
//
// 配套 runbook 见 docs/CONTRIBUTING.md「性能基准（bench）」。

// benchDB 为基准打开一个临时 SQLite 并执行迁移（与既有 newRepoRepo 夹具同口径，只把 *testing.T 换成 *testing.B）。
//
// 为何保留这份等价副本（而不是复用 newRepoRepo）：两者同在 package repository_test，但
// newRepoRepo 绑定 *testing.T 且只返回 *repository.RepoRepo，而基准里既需要 *testing.B 的错误出口，
// 也需要裸的 *persistence.DB 句柄（部分基准直接驱动 DB）。改动其中一份的建库口径时请同步另一份。
func benchDB(b *testing.B) *persistence.DB {
	b.Helper()
	db, err := persistence.Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatalf("打开数据库：%v", err)
	}
	b.Cleanup(func() { _ = db.Close() })
	// 自适应试跑时，基准名可能已输出、轮次尚未输出。迁移日志若插在两者间，
	// benchstat 会丢弃整行。仅在建库期间暂存日志，失败时随错误一并输出。
	var migrationLog bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&migrationLog)
	if err := db.Migrate(); err != nil {
		b.Fatalf("迁移：%v\n%s", err, migrationLog.String())
	}
	return db
}

// benchBlobHash 是合法的 sha256 十六进制摘要，仅作 asset 行的占位寻址键。
const benchBlobHash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// BenchmarkRepoRepoCreate 测仓库行写入：每轮插入一个新仓库（名字唯一，每轮换名才是真实插入）。
// 序号每轮递增：基准主体会被框架按不同 b.N 试跑多次，而每次试跑都拿到全新的临时库
// （b.TempDir() 每次调用返回一个新的子目录），故序号从 1 重新开始也不会撞上上一轮的行。
func BenchmarkRepoRepoCreate(b *testing.B) {
	repos := repository.NewRepoRepo(benchDB(b))

	seq := 0
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		seq++
		if _, err := repos.Create(fmt.Sprintf("bench-repo-%06d", seq), "raw", "hosted", "private", ""); err != nil {
			b.Fatalf("创建仓库：%v", err)
		}
	}
}

// BenchmarkRepoRepoGetByName 测按名读取仓库（协议读写路径上最热的一次元数据查询）。
func BenchmarkRepoRepoGetByName(b *testing.B) {
	repos := repository.NewRepoRepo(benchDB(b))
	if _, err := repos.Create("bench-repo", "raw", "proxy", "private", `{"remoteUrl":"https://upstream.invalid"}`); err != nil {
		b.Fatalf("建仓库：%v", err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := repos.GetByName("bench-repo"); err != nil {
			b.Fatalf("按名读取仓库：%v", err)
		}
	}
}

// BenchmarkAssetRepoUpsert 测资产元数据写入：每轮写入一个新路径（真实插入路径，含 (repository_id, path) 唯一索引维护）。
func BenchmarkAssetRepoUpsert(b *testing.B) {
	db := benchDB(b)
	repos := repository.NewRepoRepo(db)
	assets := repository.NewAssetRepo(db)
	repoID, err := repos.Create("bench-repo", "raw", "hosted", "private", "")
	if err != nil {
		b.Fatalf("建仓库：%v", err)
	}

	seq := 0
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		seq++
		path := fmt.Sprintf("dir/asset-%06d.bin", seq)
		if err := assets.Upsert(repoID, path, benchBlobHash, 1024, "application/octet-stream", "", ""); err != nil {
			b.Fatalf("写入资产：%v", err)
		}
	}
}

// BenchmarkAssetRepoGetByPath 测按路径读取资产元数据：单行播种后重复读取，代表协议读路径上的缓存命中查询。
func BenchmarkAssetRepoGetByPath(b *testing.B) {
	db := benchDB(b)
	repos := repository.NewRepoRepo(db)
	assets := repository.NewAssetRepo(db)
	repoID, err := repos.Create("bench-repo", "raw", "hosted", "private", "")
	if err != nil {
		b.Fatalf("建仓库：%v", err)
	}
	const path = "dir/asset-000001.bin"
	if err := assets.Upsert(repoID, path, benchBlobHash, 1024, "application/octet-stream", "", ""); err != nil {
		b.Fatalf("播种资产：%v", err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := assets.GetByPath(repoID, path); err != nil {
			b.Fatalf("按路径读取资产：%v", err)
		}
	}
}
