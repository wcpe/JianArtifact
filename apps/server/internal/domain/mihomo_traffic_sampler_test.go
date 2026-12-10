package domain

import (
	"context"
	"testing"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// 本文件钉住 mihomo 流量采样器最易错的分支。此前它完全没有单测：
// 首采建基线、重启负差值、跨分钟切桶、空桶过滤、停机刷盘都只靠人肉推理。
// 这些分支错一个就会让趋势图出现「凭空多一根巨柱」或「明明有流量却是空洞」，
// 而两者都很难从界面上看出根因。

// fakeStatsReader 是按脚本返回累计值的假数据源（实现抽样器的依赖面）。
type fakeStatsReader struct {
	values map[int64]MihomoStatsView
}

func (f *fakeStatsReader) Stats(_ context.Context, proxyID int64) (MihomoStatsView, bool) {
	st, ok := f.values[proxyID]
	return st, ok
}

// newTestSampler 造一个指向测试库的采样器，并把时钟换成可控值。
func newTestSampler(t *testing.T, reader MihomoStatsReader, ids ...int64) (*MihomoTrafficSampler, *repository.MihomoTrafficRepo, *time.Time) {
	t.Helper()
	db := mutationTestDB(t)
	trafficRepo := repository.NewMihomoTrafficRepo(db)
	sampler := NewMihomoTrafficSampler(reader, trafficRepo, func(context.Context) []int64 { return ids }, time.Minute)
	// 固定时钟：跨分钟/边界用例必须可重现，不能依赖真实时间。
	clock := time.Date(2026, 12, 7, 10, 0, 15, 0, time.UTC)
	sampler.now = func() time.Time { return clock }
	return sampler, trafficRepo, &clock
}

// rows 读回某代理在 [from, to) 的桶。
func trafficRows(t *testing.T, repo *repository.MihomoTrafficRepo, proxyID, from, to int64) []repository.MihomoTrafficBucket {
	t.Helper()
	rows, err := repo.ListTraffic(proxyID, from, to)
	if err != nil {
		t.Fatalf("读取流量桶：%v", err)
	}
	return rows
}

// TestSamplerFirstSampleOnlyBuildsBaseline 钉住「首采不落库」。
//
// 若不建基线而是直接入账，第一个桶会把「自进程启动以来的全部流量」一次性记进当前分钟，
// 趋势图上会出现一根与其他桶完全不成比例的巨柱，读图的人会以为那一分钟真的爆了流量。
func TestSamplerFirstSampleOnlyBuildsBaseline(t *testing.T) {
	reader := &fakeStatsReader{values: map[int64]MihomoStatsView{
		1: {Available: true, UploadBytes: 5000, DownloadBytes: 9000},
	}}
	sampler, repo, _ := newTestSampler(t, reader, 1)

	sampler.sampleOnce(context.Background())
	sampler.flushOnce()

	if rows := trafficRows(t, repo, 1, 0, 1<<40); len(rows) != 0 {
		t.Fatalf("首次采样只应建基线，不应落库，实际写了 %d 个桶", len(rows))
	}
}

// TestSamplerWritesDeltaBetweenSamples 钉住「落库的是增量而非累计值」。
func TestSamplerWritesDeltaBetweenSamples(t *testing.T) {
	reader := &fakeStatsReader{values: map[int64]MihomoStatsView{
		1: {Available: true, UploadBytes: 1000, DownloadBytes: 2000},
	}}
	sampler, repo, _ := newTestSampler(t, reader, 1)

	sampler.sampleOnce(context.Background()) // 建基线
	reader.values[1] = MihomoStatsView{Available: true, UploadBytes: 1100, DownloadBytes: 2300}
	sampler.sampleOnce(context.Background())
	sampler.flushOnce()

	rows := trafficRows(t, repo, 1, 0, 1<<40)
	if len(rows) != 1 {
		t.Fatalf("期望 1 个桶，实际 %d", len(rows))
	}
	if rows[0].UploadBytes != 100 || rows[0].DownloadBytes != 300 {
		t.Fatalf("桶内应为增量 100/300，实际 %d/%d", rows[0].UploadBytes, rows[0].DownloadBytes)
	}
}

// TestSamplerRestartRecordsZeroAndRebuildsBaseline 钉住进程重启的处理。
//
// 累计值变小说明进程重启过。此时该间隔的真实增量无从得知：
// 记 0（不能把负数入账），并以新值为基线；下一轮只累计重启之后的新增量
// （不能把新累计值当增量，那会把历史流量重复计一次）。
func TestSamplerRestartRecordsZeroAndRebuildsBaseline(t *testing.T) {
	reader := &fakeStatsReader{values: map[int64]MihomoStatsView{
		1: {Available: true, UploadBytes: 1000, DownloadBytes: 1000},
	}}
	sampler, repo, clock := newTestSampler(t, reader, 1)

	sampler.sampleOnce(context.Background()) // 基线 1000
	// 重启：累计归零后重新累加到 100。
	*clock = clock.Add(time.Minute)
	reader.values[1] = MihomoStatsView{Available: true, UploadBytes: 100, DownloadBytes: 100}
	sampler.sampleOnce(context.Background())
	sampler.flushOnce()

	if rows := trafficRows(t, repo, 1, 0, 1<<40); len(rows) != 0 {
		t.Fatalf("重启间隔增量未知应按 0 处理且不落库（零增量过滤），实际写了 %d 个桶", len(rows))
	}

	// 重启后的正常增量必须从新基线 100 起算。
	*clock = clock.Add(time.Minute)
	reader.values[1] = MihomoStatsView{Available: true, UploadBytes: 160, DownloadBytes: 190}
	sampler.sampleOnce(context.Background())
	sampler.flushOnce()

	rows := trafficRows(t, repo, 1, 0, 1<<40)
	if len(rows) != 1 {
		t.Fatalf("期望 1 个桶，实际 %d", len(rows))
	}
	if rows[0].UploadBytes != 60 || rows[0].DownloadBytes != 90 {
		t.Fatalf("应按新基线计增量 60/90，实际 %d/%d", rows[0].UploadBytes, rows[0].DownloadBytes)
	}
}

// TestSamplerInstanceReplacementNeverMixesCounters 钉住「换实例不混记」。
//
// 负差值钳零只能挡住「新实例累计值比旧实例小」的情形；若新实例在下一个采样点前
// 累计值已超过旧实例的终止值（小实例换成大流量节点时很容易），正差值会被当成
// 真实增量永久入账。代际号是实例身份，代际一变就必须重建基线（审查回归）。
func TestSamplerInstanceReplacementNeverMixesCounters(t *testing.T) {
	reader := &fakeStatsReader{values: map[int64]MihomoStatsView{
		1: {Available: true, Generation: 1, UploadBytes: 100, DownloadBytes: 100},
	}}
	sampler, repo, clock := newTestSampler(t, reader, 1)

	sampler.sampleOnce(context.Background()) // 基线 gen1=100
	// 换实例：gen2 的累计值 5000 已超过 gen1 终止值 100——差额 4900 绝不能入账。
	*clock = clock.Add(time.Minute)
	reader.values[1] = MihomoStatsView{Available: true, Generation: 2, UploadBytes: 5000, DownloadBytes: 5000}
	sampler.sampleOnce(context.Background())
	sampler.flushOnce()

	if rows := trafficRows(t, repo, 1, 0, 1<<40); len(rows) != 0 {
		t.Fatalf("换实例后的首采只应重建基线，实际写了 %d 个桶", len(rows))
	}

	// 同代际内的正常增量不受影响。
	*clock = clock.Add(time.Minute)
	reader.values[1] = MihomoStatsView{Available: true, Generation: 2, UploadBytes: 5100, DownloadBytes: 5300}
	sampler.sampleOnce(context.Background())
	sampler.flushOnce()

	rows := trafficRows(t, repo, 1, 0, 1<<40)
	if len(rows) != 1 {
		t.Fatalf("期望 1 个桶，实际 %d", len(rows))
	}
	if rows[0].UploadBytes != 100 || rows[0].DownloadBytes != 300 {
		t.Fatalf("应按 gen2 基线计增量 100/300，实际 %d/%d", rows[0].UploadBytes, rows[0].DownloadBytes)
	}
}

// TestSamplerSplitsBucketsAcrossMinutes 钉住跨分钟切桶不重不漏。
//
// 同一代理在相邻两分钟各有增量时，必须落成两个不同的分钟桶：
// 都塞进当前分钟会让前一分钟凭空消失，而新桶被前一分摊薄。
func TestSamplerSplitsBucketsAcrossMinutes(t *testing.T) {
	reader := &fakeStatsReader{values: map[int64]MihomoStatsView{
		1: {Available: true, UploadBytes: 0, DownloadBytes: 0},
	}}
	sampler, repo, clock := newTestSampler(t, reader, 1)

	sampler.sampleOnce(context.Background()) // 基线 0
	reader.values[1] = MihomoStatsView{Available: true, UploadBytes: 10, DownloadBytes: 20}
	sampler.sampleOnce(context.Background()) // 第 1 分钟：+10/+20

	*clock = clock.Add(time.Minute) // 跨到第 2 分钟
	reader.values[1] = MihomoStatsView{Available: true, UploadBytes: 30, DownloadBytes: 50}
	sampler.sampleOnce(context.Background()) // 第 2 分钟：+20/+30
	sampler.flushOnce()

	rows := trafficRows(t, repo, 1, 0, 1<<40)
	if len(rows) != 2 {
		t.Fatalf("跨分钟应落 2 个桶，实际 %d（%+v）", len(rows), rows)
	}
	// 按桶起点升序返回：第一分钟 10/20，第二分钟 20/30。
	if rows[0].UploadBytes != 10 || rows[0].DownloadBytes != 20 {
		t.Fatalf("第一个桶应为 10/20，实际 %d/%d", rows[0].UploadBytes, rows[0].DownloadBytes)
	}
	if rows[1].UploadBytes != 20 || rows[1].DownloadBytes != 30 {
		t.Fatalf("第二个桶应为 20/30，实际 %d/%d", rows[1].UploadBytes, rows[1].DownloadBytes)
	}
}

// TestSamplerSkipsIdleProxy 钉住「没在跑的代理不产生任何桶」。
//
// 给没在跑的代理写零值桶，会让趋势图出现「一直在跑但没流量」的假象，
// 与「压根没运行」无法区分——这是本功能明确要避免的误导。
func TestSamplerSkipsIdleProxy(t *testing.T) {
	reader := &fakeStatsReader{values: map[int64]MihomoStatsView{
		1: {Available: false},
	}}
	sampler, repo, _ := newTestSampler(t, reader, 1)

	sampler.sampleOnce(context.Background())
	sampler.sampleOnce(context.Background())
	sampler.flushOnce()

	if rows := trafficRows(t, repo, 1, 0, 1<<40); len(rows) != 0 {
		t.Fatalf("不可用实例不应落任何桶，实际 %d 个", len(rows))
	}
}

// TestSamplerStopBeforeStartDoesNotBlock 钉住「未启动时 Stop 立即返回」。
//
// 此前的 Stop 会无条件 <-doneCh：没有 goroutine 去 close 它，调用方永久挂死。
// 关停路径上出现这种挂死，表现为进程无法退出、只能被 kill -9。
func TestSamplerStopBeforeStartDoesNotBlock(t *testing.T) {
	reader := &fakeStatsReader{values: map[int64]MihomoStatsView{}}
	sampler, _, _ := newTestSampler(t, reader)

	done := make(chan struct{})
	go func() {
		sampler.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("未启动时 Stop 阻塞了：关停路径会挂死")
	}
}

// TestSamplerStartIsIdempotent 钉住「重复 Start 只起一个循环」。
//
// 两个循环会各自 close(doneCh)，第二次 close 直接 panic；
// 而注释里一直写着「启动也要防重」，此前没有任何实现。
func TestSamplerStartIsIdempotent(t *testing.T) {
	reader := &fakeStatsReader{values: map[int64]MihomoStatsView{}}
	sampler, _, _ := newTestSampler(t, reader)

	sampler.Start(context.Background())
	defer sampler.Stop()
	// 第二次 Start 必须是空操作：若它再起一个循环，Stop 时 close(doneCh) 会 panic。
	sampler.Start(context.Background())
}
