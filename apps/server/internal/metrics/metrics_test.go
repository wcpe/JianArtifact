package metrics

import (
	"bytes"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// newTestExposition 构造固定运行时数据的渲染器，便于断言确定性输出。
func newTestExposition(jobs func() []JobStatus) (*Registry, *Exposition) {
	reg := New()
	exp := NewExposition(reg, jobs)
	exp.runtime = func() RuntimeStats {
		return RuntimeStats{Goroutines: 7, HeapBytes: 1024, GCCount: 3}
	}
	return reg, exp
}

func render(t *testing.T, exp *Exposition) string {
	t.Helper()
	var buf bytes.Buffer
	exp.WritePrometheus(&buf)
	return buf.String()
}

func TestExpositionSecurityAuditStateIsBounded(t *testing.T) {
	_, exp := newTestExposition(nil)
	const metric = "jianartifact_security_audit_collection_state"
	if strings.Contains(render(t, exp), metric) {
		t.Fatal("无状态源不应输出采集指标")
	}
	exp.SetSecurityAuditState(func() SecurityAuditCollectionState { return "test-non-enum" })
	out := render(t, exp)
	if strings.Contains(out, "test-non-enum") || strings.Count(out, metric+"{") != 4 || !strings.Contains(out, metric+`{state="unknown"} 1`) {
		t.Fatalf("采集指标没有约束到四个固定状态：%s", out)
	}
}

func TestExpositionAlwaysIncludesRuntimeMetrics(t *testing.T) {
	_, exp := newTestExposition(nil)
	out := render(t, exp)
	for _, want := range []string{
		"# TYPE jianartifact_runtime_goroutines gauge",
		"jianartifact_runtime_goroutines 7",
		"jianartifact_runtime_heap_bytes 1024",
		"# TYPE jianartifact_runtime_gc_total counter",
		"jianartifact_runtime_gc_total 3",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺少 %q：\n%s", want, out)
		}
	}
}

func TestProtocolRequestNormalizesLabels(t *testing.T) {
	reg, exp := newTestExposition(nil)
	reg.ProtocolRequest("get", 200, "hit")
	reg.ProtocolRequest("BREW", 200, "")
	reg.ProtocolRequest("GET", 999, "hit")
	out := render(t, exp)

	for _, want := range []string{
		`jianartifact_protocol_requests_total{cache_result="hit",method="GET",status="200"} 1`,
		`jianartifact_protocol_requests_total{cache_result="unknown",method="other",status="200"} 1`,
		`jianartifact_protocol_requests_total{cache_result="hit",method="GET",status="other"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺少 %q：\n%s", want, out)
		}
	}
}

func TestProtocolRequestAccumulates(t *testing.T) {
	reg, exp := newTestExposition(nil)
	reg.ProtocolRequest("GET", 200, "miss")
	reg.ProtocolRequest("GET", 200, "miss")
	reg.ProtocolRequest("GET", 404, "miss")
	out := render(t, exp)
	if !strings.Contains(out, `jianartifact_protocol_requests_total{cache_result="miss",method="GET",status="200"} 2`) {
		t.Fatalf("计数未累加：\n%s", out)
	}
	if !strings.Contains(out, `jianartifact_protocol_requests_total{cache_result="miss",method="GET",status="404"} 1`) {
		t.Fatalf("不同状态码未分开计数：\n%s", out)
	}
}

func TestSchedulerJobMetrics(t *testing.T) {
	lastRun := time.Unix(1_700_000_000, 0)
	_, exp := newTestExposition(func() []JobStatus {
		return []JobStatus{
			{Name: "blob-gc", Runs: 5, Failures: 1, Running: true, LastRun: lastRun, Failed: true},
			{Name: "pending", Runs: 0, Failures: 0},
		}
	})
	out := render(t, exp)

	for _, want := range []string{
		`jianartifact_scheduler_job_runs_total{job="blob-gc"} 5`,
		`jianartifact_scheduler_job_failures_total{job="blob-gc"} 1`,
		`jianartifact_scheduler_job_running{job="blob-gc"} 1`,
		`jianartifact_scheduler_job_last_run_timestamp_seconds{job="blob-gc"} 1700000000`,
		`jianartifact_scheduler_job_last_run_failed{job="blob-gc"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺少 %q：\n%s", want, out)
		}
	}
	// 尚未执行的作业只输出计数与运行中仪表，不虚构时间与失败结论。
	if strings.Contains(out, `last_run_timestamp_seconds{job="pending"}`) || strings.Contains(out, `last_run_failed{job="pending"}`) {
		t.Fatalf("未执行的作业不应输出最近执行时间与失败结论：\n%s", out)
	}
	if !strings.Contains(out, `jianartifact_scheduler_job_runs_total{job="pending"} 0`) {
		t.Fatalf("未执行的作业应输出零计数：\n%s", out)
	}
}

func TestExpositionEscapesLabelValuesAndSorts(t *testing.T) {
	_, exp := newTestExposition(func() []JobStatus {
		return []JobStatus{
			{Name: "zz\"x"},
			{Name: `aa\y`},
			{Name: "aa\nb"},
			{Name: "alpha"},
		}
	})
	out := render(t, exp)
	if !strings.Contains(out, `job="zz\"x"`) {
		t.Fatalf("双引号未转义：\n%s", out)
	}
	if !strings.Contains(out, `job="aa\\y"`) {
		t.Fatalf("反斜杠未转义：\n%s", out)
	}
	if !strings.Contains(out, `job="aa\nb"`) {
		t.Fatalf("换行未转义为 \\n：\n%s", out)
	}
	// 标签按原始值升序输出：aa\nb < aa\y < alpha < zz"x
	iNewline := strings.Index(out, `job="aa\nb"`)
	iBackslash := strings.Index(out, `job="aa\\y"`)
	iAlpha := strings.Index(out, `job="alpha"`)
	iQuote := strings.Index(out, `job="zz\"x"`)
	if !(iNewline < iBackslash && iBackslash < iAlpha && iAlpha < iQuote) {
		t.Fatalf("标签未按序输出：newline=%d backslash=%d alpha=%d quote=%d\n%s", iNewline, iBackslash, iAlpha, iQuote, out)
	}
}

func TestExpositionStructurePairsHelpAndType(t *testing.T) {
	reg, exp := newTestExposition(func() []JobStatus { return []JobStatus{{Name: "j", Runs: 1}} })
	reg.ProtocolRequest("GET", 200, "hit")
	out := render(t, exp)

	for _, name := range []string{
		"jianartifact_protocol_requests_total",
		"jianartifact_protocol_request_duration_seconds",
		"jianartifact_protocol_requests_in_flight",
		"jianartifact_scheduler_job_failures_total",
		"jianartifact_scheduler_job_runs_total",
		"jianartifact_scheduler_job_running",
		"jianartifact_runtime_gc_total",
		"jianartifact_runtime_goroutines",
		"jianartifact_runtime_heap_bytes",
	} {
		if !strings.Contains(out, "# HELP "+name+" ") || !strings.Contains(out, "# TYPE "+name+" ") {
			t.Fatalf("指标 %s 缺少 HELP 或 TYPE：\n%s", name, out)
		}
	}
}

func TestExpositionEmitsFixedFamiliesWithoutSamples(t *testing.T) {
	// 未接入调度器且尚无任何协议请求：固定指标族仍输出 HELP / TYPE，
	// 样本行只反映真实数据，不虚构零值序列。
	_, exp := newTestExposition(nil)
	out := render(t, exp)
	if !strings.Contains(out, "# TYPE "+protocolMetric+" counter") || !strings.Contains(out, "# HELP "+protocolMetric+" ") {
		t.Fatalf("固定指标族应无样本也输出 HELP / TYPE：\n%s", out)
	}
	if strings.Contains(out, protocolMetric+"{") {
		t.Fatalf("尚无请求时不应输出协议样本行：\n%s", out)
	}
	if strings.Contains(out, "jianartifact_scheduler_job_") {
		t.Fatalf("未接入调度器时不应输出作业指标：\n%s", out)
	}
}

func TestRegistryIsConcurrencySafe(t *testing.T) {
	reg, exp := newTestExposition(func() []JobStatus { return []JobStatus{{Name: "j"}} })
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				reg.ProtocolRequest("GET", 200, "hit")
				_ = render(t, exp)
			}
		}()
	}
	wg.Wait()
	if !strings.Contains(render(t, exp), `status="200"} 800`) {
		t.Fatalf("并发累加计数不正确：\n%s", render(t, exp))
	}
}

// TestPublishRejectionsRenderClosedSet 发布拒绝指标：reason 是闭集枚举，
// 闭集外的取值不产生样本；固定指标族即使暂无样本也输出 HELP / TYPE。
func TestPublishRejectionsRenderClosedSet(t *testing.T) {
	reg, exp := newTestExposition(nil)

	// 首抓（尚无样本）仍输出 HELP / TYPE，样本行只反映真实数据。
	out := render(t, exp)
	for _, want := range []string{
		"# HELP jianartifact_publish_rejections_total",
		"# TYPE jianartifact_publish_rejections_total counter",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺少 %q：\n%s", want, out)
		}
	}
	if strings.Contains(out, "jianartifact_publish_rejections_total{") {
		t.Fatalf("尚未发生拒绝时不应输出样本：\n%s", out)
	}

	reg.PublishRejection("quota")
	reg.PublishRejection("quota")
	// 闭集外的取值必须被忽略：标签基数受控，暴露面与规格完全一致。
	reg.PublishRejection("bogus")
	reg.PublishRejection("")
	out = render(t, exp)
	if !strings.Contains(out, `jianartifact_publish_rejections_total{reason="quota"} 2`) {
		t.Fatalf("缺少 reason=quota 的计数：\n%s", out)
	}
	for _, unwanted := range []string{"bogus", `reason=""`, `reason="other"`} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("闭集外取值不得进入样本（%q）：\n%s", unwanted, out)
		}
	}
	if strings.Count(out, "jianartifact_publish_rejections_total{") != 1 {
		t.Fatalf("v1 只允许一个 reason 取值：\n%s", out)
	}
}

// TestPublishRejectionConcurrentWithRender 拒绝计数与渲染并发无数据竞争（-race 下验证）。
func TestPublishRejectionConcurrentWithRender(t *testing.T) {
	reg, exp := newTestExposition(nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reg.PublishRejection("quota")
			_ = render(t, exp)
		}()
	}
	wg.Wait()
	if !strings.Contains(render(t, exp), `jianartifact_publish_rejections_total{reason="quota"} 8`) {
		t.Fatalf("并发累加计数不正确：\n%s", render(t, exp))
	}
}

// TestUpstreamBlockEventsRenderClosedSet 上游断路器阻止事件：reason 是闭集枚举，
// 闭集外的取值不产生样本；该族即使暂无样本也输出 HELP / TYPE。
func TestUpstreamBlockEventsRenderClosedSet(t *testing.T) {
	reg, exp := newTestExposition(nil)

	// 首抓（尚无样本）仍输出 HELP / TYPE，样本行只反映真实数据。
	out := render(t, exp)
	for _, want := range []string{
		"# HELP jianartifact_upstream_block_events_total",
		"# TYPE jianartifact_upstream_block_events_total counter",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺少 %q：\n%s", want, out)
		}
	}
	if strings.Contains(out, "jianartifact_upstream_block_events_total{") {
		t.Fatalf("尚未发生阻止事件时不应输出样本：\n%s", out)
	}

	reg.UpstreamBlockEvent("probe_failed")
	reg.UpstreamBlockEvent("probe_failed")
	reg.UpstreamBlockEvent("upstream_error")
	// upstream_timeout 属「被判为不阻断」的类别，仍按闭集枚举累加在同一个事件族里。
	reg.UpstreamBlockEvent("upstream_timeout")
	// 闭集外的取值必须被忽略：标签基数受控，不得把仓库名等无界值带进标签。
	reg.UpstreamBlockEvent("bogus")
	reg.UpstreamBlockEvent("")
	reg.UpstreamBlockEvent("some-repo-name")
	out = render(t, exp)
	for _, want := range []string{
		`jianartifact_upstream_block_events_total{reason="probe_failed"} 2`,
		`jianartifact_upstream_block_events_total{reason="upstream_error"} 1`,
		`jianartifact_upstream_block_events_total{reason="upstream_timeout"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺少 %q：\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"bogus", `reason=""`, "some-repo-name", `reason="other"`} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("闭集外取值不得进入样本（%q）：\n%s", unwanted, out)
		}
	}
	if n := strings.Count(out, "jianartifact_upstream_block_events_total{"); n != 3 {
		// 本用例只制造了三个 reason 的事件，因此样本行必须恰好三行（无多余样本）。
		// 闭集当前包含五个取值，
		// 那部分由 TestUpstreamBlockEventsTransferFailureReasons 覆盖。
		t.Fatalf("本用例记录的 3 个 reason 应恰好产生 3 行样本，实际 %d 行：\n%s", n, out)
	}
}

// TestUpstreamBlockEventsTransferFailureReasons 覆盖 （spec §2.3）新增的两个 reason：
// slow_transfer / transfer_aborted 必须作为同一事件族的新取值被累加并渲染，
// 且既有三个 reason 的样本文本与计数口径一字不变；闭集外取值仍被忽略。
func TestUpstreamBlockEventsTransferFailureReasons(t *testing.T) {
	reg, exp := newTestExposition(nil)

	// 既有三个 reason 与新增两个 reason 混合累加，验证「同一族、同一闭集」。
	reg.UpstreamBlockEvent("probe_failed")
	reg.UpstreamBlockEvent("upstream_error")
	reg.UpstreamBlockEvent("upstream_timeout")
	reg.UpstreamBlockEvent("slow_transfer")
	reg.UpstreamBlockEvent("slow_transfer")
	reg.UpstreamBlockEvent("slow_transfer")
	reg.UpstreamBlockEvent("transfer_aborted")
	// 闭集外取值（含看似合理的新词与仓库名）一律不产生样本。
	reg.UpstreamBlockEvent("slow_rate")
	reg.UpstreamBlockEvent("local_write_failure")
	reg.UpstreamBlockEvent("some-repo-name")
	reg.UpstreamBlockEvent("")

	out := render(t, exp)
	for _, want := range []string{
		// 既有三个 reason 的样本文本必须保持不变。
		`jianartifact_upstream_block_events_total{reason="probe_failed"} 1`,
		`jianartifact_upstream_block_events_total{reason="upstream_error"} 1`,
		`jianartifact_upstream_block_events_total{reason="upstream_timeout"} 1`,
		// 新增两个 reason。
		`jianartifact_upstream_block_events_total{reason="slow_transfer"} 3`,
		`jianartifact_upstream_block_events_total{reason="transfer_aborted"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺少 %q：\n%s", want, out)
		}
	}
	for _, unwanted := range []string{`reason="slow_rate"`, `reason="local_write_failure"`, "some-repo-name", `reason=""`} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("闭集外取值不得进入样本（%q）：\n%s", unwanted, out)
		}
	}
	// 闭集恰好五个取值：不新增指标族，也不额外产生样本行。
	if n := strings.Count(out, "jianartifact_upstream_block_events_total{"); n != 5 {
		t.Fatalf("闭集只允许 5 个 reason 取值，实际 %d 行：\n%s", n, out)
	}
	// 不新增指标族：事件族仍然只有一个名字。
	if n := strings.Count(out, "# TYPE jianartifact_upstream_block_events_total"); n != 1 {
		t.Fatalf("该族应只有一个 TYPE 行，实际 %d 行：\n%s", n, out)
	}
}

// TestUpstreamBlockedRepositoriesGaugeRequiresWiring 未注入取数回调时该族整族不输出：
// 无值可报，不虚构 0（与 scheduler 目标族同构）。
func TestUpstreamBlockedRepositoriesGaugeRequiresWiring(t *testing.T) {
	_, exp := newTestExposition(nil)
	if out := render(t, exp); strings.Contains(out, "jianartifact_upstream_blocked_repositories") {
		t.Fatalf("未注入取数回调时不应输出该族：\n%s", out)
	}
}

// TestUpstreamBlockedRepositoriesGaugeReflectsCallback 注入后每次抓取实时取数（不缓存），
// 无标签且值为当前阻止态仓库数。
func TestUpstreamBlockedRepositoriesGaugeReflectsCallback(t *testing.T) {
	_, exp := newTestExposition(nil)
	blocked := 2
	exp.SetBlockedRepositories(func() int { return blocked })
	out := render(t, exp)
	for _, want := range []string{
		"# HELP jianartifact_upstream_blocked_repositories",
		"# TYPE jianartifact_upstream_blocked_repositories gauge",
		"jianartifact_upstream_blocked_repositories 2",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺少 %q：\n%s", want, out)
		}
	}
	// 无标签：仓库名/路径不得作为标签。
	if strings.Contains(out, "jianartifact_upstream_blocked_repositories{") {
		t.Fatalf("该仪表不得携带标签：\n%s", out)
	}
	// 每次抓取实时取数：状态变化后下一次抓取立即反映。
	blocked = 0
	if out = render(t, exp); !strings.Contains(out, "jianartifact_upstream_blocked_repositories 0") {
		t.Fatalf("抓取应实时取数（期望 0）：\n%s", out)
	}
}

// TestUpstreamBlockMetricsConcurrentWithRender 阻止事件计数与渲染并发无数据竞争（-race 下验证）。
func TestUpstreamBlockMetricsConcurrentWithRender(t *testing.T) {
	reg, exp := newTestExposition(nil)
	exp.SetBlockedRepositories(func() int { return 3 })
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reg.UpstreamBlockEvent("probe_failed")
			_ = render(t, exp)
		}()
	}
	wg.Wait()
	if !strings.Contains(render(t, exp), `jianartifact_upstream_block_events_total{reason="probe_failed"} 8`) {
		t.Fatalf("并发累加计数不正确：\n%s", render(t, exp))
	}
}

// sampleValue 取指定样本行的数值：prefix 是「指标名 + 标签」的完整前缀，缺失或不可解析即失败。
func sampleValue(t *testing.T, out, prefix string) float64 {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(line, prefix+" ")
		if !ok {
			continue
		}
		v, err := strconv.ParseFloat(rest, 64)
		if err != nil {
			t.Fatalf("解析样本值失败（%q）：%v", line, err)
		}
		return v
	}
	t.Fatalf("输出缺少样本 %q：\n%s", prefix, out)
	return 0
}

// durationBucketPrefix 拼出直方图某个桶样本的前缀（标签顺序固定为 le / method / status）。
func durationBucketPrefix(le, method, status string) string {
	return `jianartifact_protocol_request_duration_seconds_bucket{le="` + le + `",method="` + method + `",status="` + status + `"}`
}

// durationSuffixPrefix 拼出直方图 _sum / _count 样本的前缀（标签只有 method / status）。
func durationSuffixPrefix(suffix, method, status string) string {
	return `jianartifact_protocol_request_duration_seconds` + suffix + `{method="` + method + `",status="` + status + `"}`
}

// TestProtocolDurationBucketsInvariants 是桶表的兜底守卫：桶表是**唯一数据源**，
// 计数切片长度、逐桶判定与 +Inf 桶下标都由它推导，任何一项改错都必须在本用例暴露，
// 而不是留到线上热路径变成越界 panic 或静默错口径。
// **调整桶边界即改口径，必须先改规格，再同步本表与本用例的期望值。**
func TestProtocolDurationBucketsInvariants(t *testing.T) {
	// 与规格 §2 的固定边界逐项一致（规格是口径真源）。
	specBounds := []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	if len(protocolDurationBuckets) != len(specBounds) {
		t.Fatalf("桶数量应为 %d，实际 %d", len(specBounds), len(protocolDurationBuckets))
	}
	for i, want := range specBounds {
		if got := protocolDurationBuckets[i].upper; got != want {
			t.Fatalf("第 %d 桶上界应为 %v，实际 %v", i, want, got)
		}
	}
	// 上界必须严格递增：否则累计桶的顺序与 le 语义会自相矛盾。
	for i, bucket := range protocolDurationBuckets {
		if bucket.upper <= 0 {
			t.Fatalf("第 %d 桶上界必须为正，实际 %v", i, bucket.upper)
		}
		if i > 0 && bucket.upper <= protocolDurationBuckets[i-1].upper {
			t.Fatalf("第 %d 桶上界必须严格递增：%v 不大于 %v", i, bucket.upper, protocolDurationBuckets[i-1].upper)
		}
	}
	// le 文本必须与同一个结构体里的上界逐项对应——这是「同源」之外唯一还需要对齐的一维。
	for i, bucket := range protocolDurationBuckets {
		if want := strconv.FormatFloat(bucket.upper, 'g', -1, 64); bucket.le != want {
			t.Fatalf("第 %d 桶 le=%q 与上界 %v 不一致（应为 %q）", i, bucket.le, bucket.upper, want)
		}
	}
	// +Inf 桶的 le 是常量且 +Inf 无有限上界，故不在表内。
	if protocolDurationInfLE != "+Inf" {
		t.Fatalf("+Inf 桶 le 应为 %q，实际 %q", "+Inf", protocolDurationInfLE)
	}
	// 分配长度与 total() 的取值下标必须落在切片的合法范围内：
	// 直接观察一次，确认切片长度与「末位即 +Inf 桶」这一约定一致（旧的双数组写法就错在这里）。
	reg := New()
	reg.ObserveProtocolDuration("GET", 200, time.Millisecond)
	hist, ok := reg.durations[durationKey{method: "GET", status: "200"}]
	if !ok {
		t.Fatal("观察后应存在 GET/200 的直方图")
	}
	if len(hist.buckets) != protocolDurationBucketCount() {
		t.Fatalf("计数切片长度应为 %d，实际 %d", protocolDurationBucketCount(), len(hist.buckets))
	}
	if got := hist.total(); got != 1 {
		t.Fatalf("+Inf 桶（末位）应等于观察总次数 1，实际 %d", got)
	}
}

// TestProtocolDurationHistogramBuckets 桶是累计计数：命中某上界即同时计入其后的所有桶与 +Inf 桶；
// 上界含等号（观察值正好等于 0.005 秒时计入 le="0.005" 桶）；_count 等于观察次数、_sum 等于总秒数。
func TestProtocolDurationHistogramBuckets(t *testing.T) {
	reg, exp := newTestExposition(nil)
	reg.ObserveProtocolDuration("GET", 200, 4*time.Millisecond)  // 落 0.005 桶
	reg.ObserveProtocolDuration("GET", 200, 5*time.Millisecond)  // 正好等于 0.005 上界，仍落 0.005 桶
	reg.ObserveProtocolDuration("GET", 200, 30*time.Millisecond) // 落 0.05 桶
	reg.ObserveProtocolDuration("GET", 200, 12*time.Second)      // 超出最大上界，只落 +Inf 桶
	reg.ObserveProtocolDuration("GET", 404, 2*time.Millisecond)  // 另一标签组合独立累计
	out := render(t, exp)

	for le, want := range map[string]float64{
		"0.005": 2, "0.01": 2, "0.025": 2,
		"0.05": 3, "0.1": 3, "0.25": 3, "0.5": 3, "1": 3, "2.5": 3, "5": 3, "10": 3,
		"+Inf": 4,
	} {
		if got := sampleValue(t, out, durationBucketPrefix(le, "GET", "200")); got != want {
			t.Fatalf("桶 le=%s 期望 %v，实际 %v：\n%s", le, want, got, out)
		}
	}
	if got := sampleValue(t, out, durationSuffixPrefix("_count", "GET", "200")); got != 4 {
		t.Fatalf("_count 期望 4，实际 %v：\n%s", got, out)
	}
	// _sum 是总秒数；浮点累加用容差比较。
	if got := sampleValue(t, out, durationSuffixPrefix("_sum", "GET", "200")); math.Abs(got-12.039) > 1e-9 {
		t.Fatalf("_sum 期望 12.039，实际 %v：\n%s", got, out)
	}
	// 另一标签组合单独累计：只有这一次观察。
	if got := sampleValue(t, out, durationSuffixPrefix("_count", "GET", "404")); got != 1 {
		t.Fatalf("status=404 的 _count 期望 1，实际 %v：\n%s", got, out)
	}
	if got := sampleValue(t, out, durationBucketPrefix("+Inf", "GET", "404")); got != 1 {
		t.Fatalf("status=404 的 +Inf 桶期望 1，实际 %v：\n%s", got, out)
	}
	if got := sampleValue(t, out, durationBucketPrefix("0.005", "GET", "404")); got != 1 {
		t.Fatalf("status=404 的 0.005 桶期望 1，实际 %v：\n%s", got, out)
	}
}

// TestProtocolDurationHistogramClampsNegativeObservation 时钟回拨等异常输入的负值观察值按 0 计：
// _sum 不得被扣减，观察仍照常计入各级桶（累计语义：0 不大于所有有限上界，故每个有限桶与 +Inf 桶各 +1）。
func TestProtocolDurationHistogramClampsNegativeObservation(t *testing.T) {
	reg, exp := newTestExposition(nil)
	reg.ObserveProtocolDuration("GET", 200, -time.Millisecond)
	out := render(t, exp)

	if got := sampleValue(t, out, durationSuffixPrefix("_sum", "GET", "200")); got != 0 {
		t.Fatalf("负值观察不得扣减 _sum，期望 0，实际 %v：\n%s", got, out)
	}
	if got := sampleValue(t, out, durationSuffixPrefix("_count", "GET", "200")); got != 1 {
		t.Fatalf("负值观察仍应计入 _count，期望 1，实际 %v：\n%s", got, out)
	}
	// 钳零后 0 秒落在最小桶，且按累计语义同时计入 +Inf 桶。
	for _, le := range []string{"0.005", protocolDurationInfLE} {
		if got := sampleValue(t, out, durationBucketPrefix(le, "GET", "200")); got != 1 {
			t.Fatalf("桶 le=%s 期望 1，实际 %v：\n%s", le, got, out)
		}
	}
	// 其余有限桶同样 +1：0 不大于任何有限上界，累计语义下每个桶都要命中（跑遍桶表，不只看首尾）。
	for _, bucket := range protocolDurationBuckets[1:] {
		if got := sampleValue(t, out, durationBucketPrefix(bucket.le, "GET", "200")); got != 1 {
			t.Fatalf("桶 le=%s 期望 1，实际 %v：\n%s", bucket.le, got, out)
		}
	}
}

// TestProtocolDurationHistogramNormalizesLabels 标签只有 method / status（无 cache_result 维度），
// 且复用既有归一化：未知方法归 other、异常状态码归 other。
func TestProtocolDurationHistogramNormalizesLabels(t *testing.T) {
	reg, exp := newTestExposition(nil)
	reg.ObserveProtocolDuration("brew", 999, 3*time.Millisecond)
	reg.ObserveProtocolDuration("get", 200, 3*time.Millisecond)
	out := render(t, exp)

	for _, want := range []string{
		durationSuffixPrefix("_count", "other", "other") + " 1",
		durationSuffixPrefix("_count", "GET", "200") + " 1",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺少 %q：\n%s", want, out)
		}
	}
	// 未经归一化的原始取值不得出现在暴露文本里（标签基数受控）。
	for _, unwanted := range []string{"brew", "999"} {
		if strings.Contains(out, unwanted) {
			t.Fatalf("原始取值不得进入标签（%q）：\n%s", unwanted, out)
		}
	}
	// 该族没有 cache_result 维度（规格 §2 列为范围外）。
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "jianartifact_protocol_request_duration_seconds") && strings.Contains(line, "cache_result") {
			t.Fatalf("延迟直方图不得携带 cache_result 标签：\n%s", out)
		}
	}
}

// TestProtocolDurationHistogramRendersFixedFamilyWithoutSamples 固定族即使尚无观察值也输出
// HELP / TYPE（抓取端据此发现指标），样本行只反映真实数据。
func TestProtocolDurationHistogramRendersFixedFamilyWithoutSamples(t *testing.T) {
	_, exp := newTestExposition(nil)
	out := render(t, exp)
	for _, want := range []string{
		"# HELP jianartifact_protocol_request_duration_seconds ",
		"# TYPE jianartifact_protocol_request_duration_seconds histogram",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺少 %q：\n%s", want, out)
		}
	}
	if strings.Contains(out, "jianartifact_protocol_request_duration_seconds_") {
		t.Fatalf("尚无观察值时不应输出直方图样本行：\n%s", out)
	}
}

// TestProtocolDurationHistogramOrderIsStable 桶按上界升序输出、+Inf 居末，_sum / _count 紧随其后；
// 同一份数据重复渲染逐字一致（稳定的输出便于抓取端比对）。
func TestProtocolDurationHistogramOrderIsStable(t *testing.T) {
	reg, exp := newTestExposition(nil)
	reg.ObserveProtocolDuration("PUT", 201, 300*time.Millisecond)
	reg.ObserveProtocolDuration("GET", 200, 2*time.Millisecond)
	first := render(t, exp)
	if second := render(t, exp); first != second {
		t.Fatalf("重复渲染不一致：\n第一次：\n%s\n第二次：\n%s", first, second)
	}

	order := []string{}
	// 标签组合按标签值升序（GET/200 在 PUT/201 之前），组内先桶（上界升序、+Inf 居末）后 _sum / _count。
	for _, le := range []string{"0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2.5", "5", "10", "+Inf"} {
		order = append(order, durationBucketPrefix(le, "GET", "200"))
	}
	order = append(order,
		durationSuffixPrefix("_sum", "GET", "200"),
		durationSuffixPrefix("_count", "GET", "200"),
	)
	for _, le := range []string{"0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2.5", "5", "10", "+Inf"} {
		order = append(order, durationBucketPrefix(le, "PUT", "201"))
	}
	order = append(order,
		durationSuffixPrefix("_sum", "PUT", "201"),
		durationSuffixPrefix("_count", "PUT", "201"),
	)
	last := -1
	for _, prefix := range order {
		i := strings.Index(first, prefix)
		if i < 0 {
			t.Fatalf("输出缺少样本 %q：\n%s", prefix, first)
		}
		if i < last {
			t.Fatalf("样本顺序不稳定（%q 出现在前一样本之前）：\n%s", prefix, first)
		}
		last = i
	}
}

// TestProtocolRequestsInFlightGauge 在途并发仪表无标签，在「进入处理链 +1、离开处理链 -1」之间反映实时值；
// 负载结束后归零，且不会出现负值或残留（无泄漏）。
func TestProtocolRequestsInFlightGauge(t *testing.T) {
	reg, exp := newTestExposition(nil)
	out := render(t, exp)
	for _, want := range []string{
		"# HELP jianartifact_protocol_requests_in_flight ",
		"# TYPE jianartifact_protocol_requests_in_flight gauge",
		"jianartifact_protocol_requests_in_flight 0",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("输出缺少 %q：\n%s", want, out)
		}
	}
	// 无标签：不得携带任何标签。
	if strings.Contains(out, "jianartifact_protocol_requests_in_flight{") {
		t.Fatalf("在途并发仪表不得携带标签：\n%s", out)
	}

	// 成对增减：处理期间为 1，处理结束后回到 0。
	reg.ProtocolInFlightStart()
	if out = render(t, exp); !strings.Contains(out, "jianartifact_protocol_requests_in_flight 1") {
		t.Fatalf("处理期间在途并发应为 1：\n%s", out)
	}
	reg.ProtocolInFlightEnd()
	if out = render(t, exp); !strings.Contains(out, "jianartifact_protocol_requests_in_flight 0") {
		t.Fatalf("处理结束后在途并发应回到 0：\n%s", out)
	}

	// 并发负载：峰值期间大于零、结束后归零、全程不出现负值。
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				reg.ProtocolInFlightStart()
				if v := reg.inFlight.Load(); v <= 0 {
					t.Errorf("在途并发不得小于 1，实际 %d", v)
				}
				reg.ProtocolInFlightEnd()
				if v := reg.inFlight.Load(); v < 0 {
					t.Errorf("在途并发不得为负，实际 %d", v)
				}
			}
		}()
	}
	wg.Wait()
	if v := reg.inFlight.Load(); v != 0 {
		t.Fatalf("负载结束后在途并发应归零，实际 %d", v)
	}
	if out = render(t, exp); !strings.Contains(out, "jianartifact_protocol_requests_in_flight 0") {
		t.Fatalf("负载结束后仪表应归零：\n%s", out)
	}
}

// TestProtocolMetricsConcurrentWithRender 直方图观察与在途并发增减在并发渲染下无数据竞争
// （-race 下验证），且计数与在途值收敛到正确结果。
func TestProtocolMetricsConcurrentWithRender(t *testing.T) {
	reg, exp := newTestExposition(nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				reg.ProtocolInFlightStart()
				reg.ObserveProtocolDuration("GET", 200, 7*time.Millisecond)
				reg.ProtocolInFlightEnd()
				_ = render(t, exp)
			}
		}()
	}
	wg.Wait()
	out := render(t, exp)
	if got := sampleValue(t, out, durationSuffixPrefix("_count", "GET", "200")); got != 800 {
		t.Fatalf("_count 期望 800，实际 %v：\n%s", got, out)
	}
	if got := sampleValue(t, out, durationBucketPrefix("0.01", "GET", "200")); got != 800 {
		t.Fatalf("0.01 桶期望 800，实际 %v：\n%s", got, out)
	}
	if strings.Contains(out, "jianartifact_protocol_requests_in_flight 1") {
		t.Fatalf("负载结束后在途并发应归零：\n%s", out)
	}
}

// allocsPerRender 返回一次渲染的平均分配次数。只用 testing.AllocsPerRun 数分配次数、
// 不测墙钟，故结果与机器负载无关；warm-up 那次会把 bytes.Buffer 的容量扩到位。
func allocsPerRender(exp *Exposition) float64 {
	var buf bytes.Buffer
	allocs := testing.AllocsPerRun(20, func() {
		buf.Reset()
		exp.WritePrometheus(&buf)
	})
	if buf.Len() == 0 {
		panic("渲染输出为空：分配量测试会退化成测量「什么都不做」")
	}
	return allocs
}

// allocRenderFixture 造固定夹具：协议计数 + 直方图 + 拒绝 + 阻止事件各族的混合渲染器。
// runtime 快照与作业源都由 newTestExposition 固定，保证分配次数可复现。
func allocRenderFixture(t *testing.T) *Exposition {
	t.Helper()
	reg, exp := newTestExposition(func() []JobStatus {
		return []JobStatus{
			{Name: "blob-gc", Runs: 5, LastRun: time.Unix(1_700_000_000, 0)},
			{Name: "pending"},
		}
	})
	i := 0
	for _, method := range []string{"GET", "PUT", "DELETE", "HEAD"} {
		for _, status := range []int{200, 304, 404, 500} {
			reg.ProtocolRequest(method, status, "hit")
			reg.ObserveProtocolDuration(method, status, time.Duration(i)*time.Millisecond)
			i++
		}
	}
	reg.PublishRejection(rejectionQuota)
	reg.UpstreamBlockEvent(blockReasonProbeFailed)
	exp.SetBlockedRepositories(func() int { return 2 })
	if out := render(t, exp); len(out) == 0 {
		t.Fatal("夹具渲染输出为空")
	}
	return exp
}

// counterRenderFixture 造 n 个互不相同的协议请求标签组合（每样本 3 个标签）的渲染器，
// 用于观察「每多一个标签组合」的边际分配次数。
func counterRenderFixture(t *testing.T, n int) *Exposition {
	t.Helper()
	reg, exp := newTestExposition(func() []JobStatus {
		return []JobStatus{
			{Name: "blob-gc", Runs: 5, LastRun: time.Unix(1_700_000_000, 0)},
			{Name: "pending"},
		}
	})
	i := 0
	for _, method := range []string{"GET", "PUT", "DELETE", "HEAD", "POST", "PATCH", "OPTIONS"} {
		for _, status := range []int{200, 201, 204, 206, 301, 304, 400, 401} {
			if i == n {
				break
			}
			reg.ProtocolRequest(method, status, "hit")
			i++
		}
	}
	if i != n {
		t.Fatalf("夹具只造出 %d 个标签组合，期望 %d 个", i, n)
	}
	return exp
}

// TestRenderAllocationBoundOnFixedFixture 守住 /metrics 渲染的分配量级：
// 转义表这类一次性的构造物必须在渲染路径之外建好，不得随样本、标签数量复建。
// 上界取得宽松（实测的 3 倍）：本测试防的是量级回归——每标签重建一次 strings.Replacer
// 会让本夹具从约 490 次分配跳到约 5860 次——不针对逐次抖动。
func TestRenderAllocationBoundOnFixedFixture(t *testing.T) {
	exp := allocRenderFixture(t)
	allocs := allocsPerRender(exp)
	// 实测约 490；每标签重建转义表的旧实现约 5860。
	const maxAllocs = 1500
	if allocs > maxAllocs {
		t.Fatalf("渲染分配次数 %.0f 超出上界 %d：转义表 / 排序键等一次性构造物疑似回到了热路径", allocs, maxAllocs)
	}
}

// TestRenderAllocationScalesWithLabels 守住渲染分配量随标签数量线性增长：
// 每标签重建一次转义表会把「每标签边际分配」从 1.5 次左右抬到 13.8 次，
// 比较器里现算排序键则会让 n log n 次比较各带一次分配——两条回归都会顶破下面的上界。
func TestRenderAllocationScalesWithLabels(t *testing.T) {
	const small, large = 1, 33 // 标签组合数，每组合 3 个标签（cache_result / method / status）
	smallAllocs := allocsPerRender(counterRenderFixture(t, small))
	largeAllocs := allocsPerRender(counterRenderFixture(t, large))
	marginalPerLabel := (largeAllocs - smallAllocs) / float64((large-small)*3)
	// 实测约 1.5 次 / 标签（96 次 → 236 次）；每标签重建转义表会到 13.8 次以上。
	const maxAllocsPerLabel = 4
	if marginalPerLabel > maxAllocsPerLabel {
		t.Fatalf("每标签边际分配 %.2f 次超出上界 %d（%d 组合 %.0f 次 → %d 组合 %.0f 次）：渲染路径疑似按标签重建转义表或按比较现算排序键",
			marginalPerLabel, maxAllocsPerLabel, small, smallAllocs, large, largeAllocs)
	}
}
