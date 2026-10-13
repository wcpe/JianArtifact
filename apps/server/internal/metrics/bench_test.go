package metrics

import (
	"bytes"
	"testing"
	"time"
)

// 本文件是核心路径基准（FR-149）的可选部分：`internal/metrics` 的累加（请求计数 / 延迟直方图）
// 与 `/metrics` 渲染开销。抓取路径被要求「只读内存、不查库、不访问网络」，
// 故渲染基准只灌入有代表性的样本集合，不接任何外部依赖。
//
// 测量纪律：登记表灌样本、作业快照与运行时快照的替换一律在 b.ResetTimer() 之前完成。
//
// 配套 runbook 见 docs/CONTRIBUTING.md「性能基准（bench）」。

// BenchmarkRegistryProtocolRequest 测协议请求计数累加（每次请求都会走一次，含标签归一化与互斥锁）。
func BenchmarkRegistryProtocolRequest(b *testing.B) {
	reg := New()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reg.ProtocolRequest("GET", 200, "hit")
	}
}

// BenchmarkRegistryObserveProtocolDuration 测延迟直方图观测（桶累加 + sum 累加）。
func BenchmarkRegistryObserveProtocolDuration(b *testing.B) {
	reg := New()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reg.ObserveProtocolDuration("GET", 200, 12*time.Millisecond)
	}
}

// BenchmarkExpositionWritePrometheus 测 `/metrics` 渲染：把指标登记表 + 作业状态 + 运行时快照
// 渲染为 Prometheus 文本暴露格式。样本集合取有代表性的规模（多方法 / 多状态码 / 命中与未命中）。
func BenchmarkExpositionWritePrometheus(b *testing.B) {
	reg := New()
	// 准备：灌入有代表性的样本集合（计时外），覆盖计数、直方图、拒绝、阻止事件与仓库阻止数各族。
	for _, method := range []string{"GET", "PUT", "DELETE"} {
		for _, status := range []int{200, 304, 404, 500} {
			for _, cacheResult := range []string{"hit", "miss"} {
				reg.ProtocolRequest(method, status, cacheResult)
				reg.ObserveProtocolDuration(method, status, time.Duration(status)*time.Millisecond)
			}
		}
	}
	reg.PublishRejection(rejectionQuota)
	reg.UpstreamBlockEvent(blockReasonProbeFailed)
	reg.UpstreamBlockEvent(blockReasonUpstreamError)
	exp := NewExposition(reg, func() []JobStatus {
		lastRun := time.Unix(1_700_000_000, 0)
		return []JobStatus{
			{Name: "blob-gc", Runs: 5, Failures: 1, Running: true, LastRun: lastRun, Failed: true},
			{Name: "storage-cleanup", Runs: 12, Failures: 0, LastRun: lastRun},
			{Name: "pending"},
		}
	})
	exp.SetBlockedRepositories(func() int { return 2 })
	// 运行时快照固定，避免把 runtime.ReadMemStats 的停顿算进渲染开销。
	exp.runtime = func() RuntimeStats {
		return RuntimeStats{Goroutines: 32, HeapBytes: 1 << 20, GCCount: 128}
	}

	var buf bytes.Buffer
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf.Reset()
		exp.WritePrometheus(&buf)
	}
	b.StopTimer()
	// 有效性守卫（计时外）：渲染必须真的写出文本。若登记表/作业源被接错或渲染被短路，
	// 本基准会静默变成「测量什么都不做」，数字看起来极快却毫无意义——这里把该情形顶出来。
	if buf.Len() == 0 {
		b.Fatalf("渲染输出为空：期望写出 Prometheus 文本，实际 0 字节")
	}
	// 暴露产物体积：渲染开销必须与返回文本大小一起看（抓取端按文本行数付费）。
	b.ReportMetric(float64(buf.Len()), "exposition_bytes/op")
}
