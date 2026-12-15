package domain_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/blobstore"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
	"github.com/wcpe/jianartifact/apps/server/internal/upstream"
)

// 本文件是核心路径基准：制品解析（缓存命中 / 冷回源 / 同键并发首拉）与鉴权判定。
//
// 测量纪律：建库、建仓、注入 ACL、播种、冷回源预热等准备段一律在 b.ResetTimer() 之前完成；
// 需要重复的准备放在 b.StopTimer() / b.StartTimer() 之间；读路径必须完整消费内容再结束计时，
// 否则计时区间会漏掉流式读取的真实开销。
//
// 配套 runbook 见 docs/CONTRIBUTING.md「性能基准（bench）」。

// benchDB 为基准复制一份「刚迁移完的空库」。
// 直接复用本包（domain_test）侧的夹具助手 migratedTestDBPath：它只依赖 testing.TB，
// 故 *testing.B 也能用，「模板优先、无模板则现场迁移」的口径与用例侧是同一份实现，
// 基准不再自己重复一遍 SnapshotFile / migrateFreshDB 的分支（见 testdb_template_ext_test.go）。
func benchDB(b *testing.B) *persistence.DB {
	b.Helper()
	db, err := persistence.Open(migratedTestDBPath(b, b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatalf("打开基准库：%v", err)
	}
	b.Cleanup(func() { _ = db.Close() })
	return db
}

// benchAssetService 装配一个基于临时目录的 AssetService 及其仓库 Repo（基准版 newAssetService）。
func benchAssetService(b *testing.B) (*domain.AssetService, *repository.RepoRepo) {
	b.Helper()
	db := benchDB(b)
	repos := repository.NewRepoRepo(db)
	assets := repository.NewAssetRepo(db)
	blobs := blobstore.NewStore(b.TempDir())
	return domain.NewAssetService(repos, assets, blobs, upstream.NewTestClient(5*time.Second)), repos
}

// benchProxyConfig 构造仅含 remoteUrl 的代理仓库配置 JSON（基准版 proxyConfigJSON）。
func benchProxyConfig(b *testing.B, remoteURL string) string {
	b.Helper()
	cfg, err := repository.EncodeRepositoryConfig(repository.RepositoryConfig{RemoteURL: remoteURL})
	if err != nil {
		b.Fatalf("编码 proxy 配置：%v", err)
	}
	return cfg
}

// benchPayload 生成 size 字节的确定性内容：内容固定使基准可复现，也避免每轮产生不同的磁盘占用。
func benchPayload(size int) []byte {
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}
	return payload
}

// drainAndClose 完整消费并关闭一个可读流；出错即终止基准。
func drainAndClose(b *testing.B, rc io.ReadCloser) {
	b.Helper()
	if _, err := io.Copy(io.Discard, rc); err != nil {
		b.Fatalf("读取内容：%v", err)
	}
	if err := rc.Close(); err != nil {
		b.Fatalf("关闭内容流：%v", err)
	}
}

// BenchmarkResolveProxyCacheHit 测代理缓存命中：按名查库定位仓库、按路径查资产元数据、
// 打开本地 blob 并读完全部内容。预热已在计时外完成，故计时区间内不再有回源与写库。
func BenchmarkResolveProxyCacheHit(b *testing.B) {
	payload := benchPayload(32 << 10)
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(payload)
	}))
	b.Cleanup(srv.Close)

	svc, repos := benchAssetService(b)
	if _, err := repos.Create("raw-proxy", "raw", "proxy", "private", benchProxyConfig(b, srv.URL)); err != nil {
		b.Fatalf("建 proxy 仓库：%v", err)
	}
	// 预热：首次 Resolve 走回源 + 落盘 + 写库，之后才是纯缓存命中（准备段，不计入计时）。
	warm, rc, err := svc.Resolve(context.Background(), "raw-proxy", "lib/foo.jar")
	if err != nil {
		b.Fatalf("预热 Resolve：%v", err)
	}
	drainAndClose(b, rc)
	if warm.Size != int64(len(payload)) {
		b.Fatalf("预热内容大小不符：got %d want %d", warm.Size, len(payload))
	}

	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, rc, err := svc.Resolve(context.Background(), "raw-proxy", "lib/foo.jar"); err != nil {
			b.Fatalf("缓存命中 Resolve：%v", err)
		} else {
			drainAndClose(b, rc)
		}
	}
	b.StopTimer()
	if got := hits.Load(); got != 1 {
		b.Fatalf("只有预热应回源：got %d want 1", got)
	}
}

// BenchmarkResolveProxyColdFetch 测冷回源全链路：上游取字节 -> 流式写 blob（暂存保护）-> 落 asset 元数据
// -> 从本地读回并完整消费。
//
// 口径说明：每轮用一个**新路径**，保证每轮都是真冷（否则第二轮起会命中缓存、退化成缓存命中基准）。
// 基准主体会被框架按不同 b.N 试跑多次，而每次试跑都拿到全新的库与 blob 根目录
// （b.TempDir() 每次调用返回一个新的子目录），故序号每轮递增即可保证「同一轮内不重访路径」。
// 每轮新增一条 asset 行；固定内容仍走临时写入与哈希计算，但最终按摘要复用同一份 blob。
func BenchmarkResolveProxyColdFetch(b *testing.B) {
	payload := benchPayload(16 << 10)
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	}))
	b.Cleanup(srv.Close)

	svc, repos := benchAssetService(b)
	if _, err := repos.Create("raw-proxy", "raw", "proxy", "private", benchProxyConfig(b, srv.URL)); err != nil {
		b.Fatalf("建 proxy 仓库：%v", err)
	}

	seq := 0
	before := atomic.LoadInt64(&hits)
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		seq++
		path := fmt.Sprintf("cold/%08d.bin", seq)
		asset, rc, err := svc.Resolve(context.Background(), "raw-proxy", path)
		if err != nil {
			b.Fatalf("冷回源 Resolve：%v", err)
		}
		drainAndClose(b, rc)
		if asset.Size != int64(len(payload)) {
			b.Fatalf("回源内容大小不符：got %d want %d", asset.Size, len(payload))
		}
	}
	b.StopTimer()

	// 有效性守卫（计时外、用桩上游的原子计数）：每轮都必须是真冷、必须回源一次。
	// 若将来某次改动让「每轮换新路径」失效（例如路径复用或缓存命中），本基准会静默退化成一个
	// 快得多的缓存命中基准，数字看着变好而口径已错——这条断言就是为此设的红线。
	if got, want := atomic.LoadInt64(&hits)-before, int64(b.N); got != want {
		b.Fatalf("每轮都应回源一次（真冷）：got %d want %d", got, want)
	}
}

// roundGate 是可复用的「上游放行闸门」：每轮先关闭，待本轮并发请求都就位后统一放行。
// 用它替代既有用例里的 time.Sleep——固定休眠若落在计时区间内会直接污染测量，闸门则是事件驱动、无固定等待。
type roundGate struct {
	mu sync.Mutex
	ch chan struct{}
}

// reset 重新关闭闸门（新一轮开始前调用）。
func (g *roundGate) reset() {
	g.mu.Lock()
	g.ch = make(chan struct{})
	g.mu.Unlock()
}

// wait 阻塞直到闸门被放行（由上游 handler 调用）。
func (g *roundGate) wait() {
	g.mu.Lock()
	ch := g.ch
	g.mu.Unlock()
	<-ch
}

// release 放行被闸门挡住的回源请求。
func (g *roundGate) release() {
	g.mu.Lock()
	close(g.ch)
	g.mu.Unlock()
}

// waitForColdRequests 等待上游就位且每路都已实际查过本地缓存。只在调用 Resolve 前报到
// 不足以证明首拉：落后的请求可能直接命中已落盘的内容，回源次数却仍是 1。
// 返回错误而非直接终止基准，以便调用方先放行上游并回收所有请求。
func waitForColdRequests(requests []context.Context, hits *int64, base int64) error {
	deadline := time.Now().Add(5 * time.Second)
	for atomic.LoadInt64(hits) == base {
		if time.Now().After(deadline) {
			return fmt.Errorf("等待上游回源超时")
		}
		runtime.Gosched()
	}
	for i, ctx := range requests {
		for domain.CacheOutcomeFromContext(ctx) == domain.CacheOutcomeUnknown {
			if time.Now().After(deadline) {
				return fmt.Errorf("等待第 %d 路查询缓存超时", i)
			}
			runtime.Gosched()
		}
		if domain.CacheOutcomeFromContext(ctx) != domain.CacheOutcomeMiss {
			return fmt.Errorf("第 %d 路未走冷回源路径", i)
		}
	}
	return nil
}

// BenchmarkResolveProxySingleFlight 测同键并发首拉：N 个并发请求指向同一未缓存路径时，
// single-flight 只向上游回源一次，其余等待者复用同一次回源结果。
//
// 口径说明：每轮用一个新路径（首拉语义），计时单位是「N 个并发首拉全部完成」的墙钟时间，
// 含 goroutine 启动与合并等待；闸门保证上游在本轮并发请求都就位后才返回。
func BenchmarkResolveProxySingleFlight(b *testing.B) {
	for _, concurrency := range []int{8, 16} {
		b.Run(fmt.Sprintf("并发%d", concurrency), func(b *testing.B) {
			benchmarkResolveProxySingleFlight(b, concurrency)
		})
	}
}

func benchmarkResolveProxySingleFlight(b *testing.B, concurrency int) {
	payload := benchPayload(16 << 10)
	var gate roundGate
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt64(&hits, 1)
		gate.wait() // 挡住上游，制造并发窗口（本轮基准主体统一放行）。
		_, _ = w.Write(payload)
	}))
	b.Cleanup(srv.Close)

	svc, repos := benchAssetService(b)
	if _, err := repos.Create("raw-proxy", "raw", "proxy", "private", benchProxyConfig(b, srv.URL)); err != nil {
		b.Fatalf("建 proxy 仓库：%v", err)
	}

	// 每路独立记录命中状态，各轮之间不可复用旧的判定结果。
	requests := make([]context.Context, concurrency)
	errs := make([]error, concurrency)
	var failures int64
	// fetch 是一路并发首拉的完整动作：解析、完整消费内容、关闭；失败记入本路错误槽位。
	fetch := func(idx int, path string) {
		asset, rc, err := svc.Resolve(requests[idx], "raw-proxy", path)
		if err != nil {
			errs[idx] = err
			atomic.AddInt64(&failures, 1)
			return
		}
		n, copyErr := io.Copy(io.Discard, rc)
		closeErr := rc.Close()
		if copyErr != nil || closeErr != nil || n != asset.Size || asset.Size != int64(len(payload)) {
			errs[idx] = fmt.Errorf("读取并发首拉内容失败：copy=%v close=%v read=%d size=%d", copyErr, closeErr, n, asset.Size)
			atomic.AddInt64(&failures, 1)
		}
	}
	round := func(path string) {
		gate.reset()
		for i := range requests {
			requests[i] = domain.WithCacheOutcome(context.Background())
		}
		var wg sync.WaitGroup
		base := atomic.LoadInt64(&hits)
		b.StartTimer()
		for i := range requests {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				fetch(idx, path)
			}(i)
		}
		waitErr := waitForColdRequests(requests, &hits, base)
		gate.release()
		wg.Wait()
		b.StopTimer()
		if waitErr != nil {
			b.Fatal(waitErr)
		}
	}

	seq := 0
	before := atomic.LoadInt64(&hits)
	b.StopTimer()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		seq++
		round(fmt.Sprintf("sf/%08d.bin", seq))
	}

	// 每轮放行前已确认至少一次回源、每路均未命中；再用总回源次数排除重复回源。
	if n := atomic.LoadInt64(&failures); n > 0 {
		for i, err := range errs {
			if err != nil {
				b.Fatalf("第 %d 路并发首拉失败：%v", i, err)
			}
		}
		b.Fatalf("%d 次并发首拉失败", n)
	}
	if got, want := atomic.LoadInt64(&hits)-before, int64(b.N); got != want {
		b.Fatalf("single-flight 应每轮仅回源 1 次：got %d want %d", got, want)
	}
}

// BenchmarkCanAccessRead 测仓库读判定（鉴权 / ACL）：CanAccess 的两种代表路径——
// public 仓库直通，与 private 仓库按主体逐条查 ACL。建仓、建用户、写 ACL 均在计时外完成。
func BenchmarkCanAccessRead(b *testing.B) {
	db := benchDB(b)
	userRepo := repository.NewUserRepo(db)
	aclRepo := repository.NewAclRepo(db)
	svc := domain.NewRepositoryService(
		repository.NewRepoRepo(db), aclRepo, repository.NewAssetRepo(db),
		domain.NewSettingService(repository.NewSettingRepo(db)), userRepo,
	)

	if _, err := svc.Create("bench-public", "raw", "hosted", "public", "", repository.RepositoryConfig{}); err != nil {
		b.Fatalf("建 public 仓库：%v", err)
	}
	privateRepo, err := svc.Create("bench-private", "raw", "hosted", "private", "", repository.RepositoryConfig{})
	if err != nil {
		b.Fatalf("建 private 仓库：%v", err)
	}
	reader, err := userRepo.Create("bench-reader", "hash-placeholder", "user")
	if err != nil {
		b.Fatalf("建用户：%v", err)
	}
	if err := aclRepo.Replace(privateRepo.ID, []repository.Acl{{SubjectID: reader, Action: repository.ActionRead}}); err != nil {
		b.Fatalf("写 ACL：%v", err)
	}

	b.Run("private_acl_granted", func(b *testing.B) {
		subject := repository.UserSubject(reader)
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ok, err := svc.CanAccess("bench-private", subject, repository.ActionRead)
			if err != nil || !ok {
				b.Fatalf("private 已授权主体读判定应放行：ok=%t err=%v", ok, err)
			}
		}
	})

	b.Run("public_anonymous", func(b *testing.B) {
		subject := repository.AnonymousSubject()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			ok, err := svc.CanAccess("bench-public", subject, repository.ActionRead)
			if err != nil || !ok {
				b.Fatalf("public 仓库匿名读判定应放行：ok=%t err=%v", ok, err)
			}
		}
	})
}
