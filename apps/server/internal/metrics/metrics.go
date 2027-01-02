// Package metrics 提供进程内指标累计与 Prometheus 文本暴露格式渲染。
//
// 设计要点见 docs/specs/prometheus-metrics.md：
//   - 零第三方依赖，文本暴露格式手写渲染；
//   - 标签基数受控：未知方法与异常状态码归 other，缓存结果只取三个已知值；
//   - 抓取路径不查询数据库、不访问网络，全部为进程内数据。
//
// 延迟与在途并发补强见 docs/specs/protocol-latency-and-in-flight-metrics.md：
// 追加协议请求端到端延迟直方图与在途并发仪表，既有指标族名称 / 标签零变化。
package metrics

import (
	"fmt"
	"io"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 内容类型为 Prometheus 文本暴露格式；与 api/openapi.yaml 的 /metrics 声明一致。
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

// 已知的请求方法与缓存结果取值；未知值一律归入 other / unknown，避免标签基数膨胀。
var knownMethods = map[string]bool{
	"GET": true, "HEAD": true, "PUT": true, "POST": true,
	"DELETE": true, "OPTIONS": true, "PATCH": true,
}

const (
	labelOther        = "other"
	cacheUnknown      = "unknown"
	cacheHit          = "hit"
	cacheMiss         = "miss"
	metricPrefix      = "jianartifact_"
	protocolMetric    = metricPrefix + "protocol_requests_total"
	rejectionMetric   = metricPrefix + "publish_rejections_total"
	blockEventsMetric = metricPrefix + "upstream_block_events_total"
	blockedRepoMetric = metricPrefix + "upstream_blocked_repositories"
	runtimeGoroutines = metricPrefix + "runtime_goroutines"
	runtimeHeapBytes  = metricPrefix + "runtime_heap_bytes"
	runtimeGCTotal    = metricPrefix + "runtime_gc_total"

	// protocolDurationMetric 是协议请求端到端耗时直方图。
	protocolDurationMetric = metricPrefix + "protocol_request_duration_seconds"
	// protocolInFlightMetric 是当前在处理的协议请求数。
	protocolInFlightMetric = metricPrefix + "protocol_requests_in_flight"
)

// 解析结果维度的指标名，独立成块以免打乱上面既有族的对齐（也是与阻断事件维度的物理分界）。
const (
	// resolveFailuresMetric 是「请求解析结果」维度的失败计数，与阻断事件维度**互不重叠**：
	// 前者回答「这次解析的结论是什么」，后者回答「状态机发生了几次阻止」。同一次上游故障
	// 可能让两者各自加一，但两者不可相加、不可互相推导。
	resolveFailuresMetric = metricPrefix + "resolve_failures_total"
	// negativeCacheMetric 报告当前负缓存有效条目数；无标签（仓库名/路径不得作为标签）。
	negativeCacheMetric = metricPrefix + "negative_cache_entries"
)

// protocolDurationBucket 是延迟直方图的一个桶：upper 是判定上界（秒），le 是其暴露文本。
type protocolDurationBucket struct {
	upper float64
	le    string
}

// protocolDurationBuckets 是延迟直方图的固定桶，与
// docs/specs/protocol-latency-and-in-flight-metrics.md §2 一一对应。
// **桶边界即口径：调整桶必须先改规格**，并同步本表与测试。
//
// 上界与 le 文本同源同序放在一张表里：计数切片的长度、逐桶判定与 +Inf 桶下标全部由本表推导
// （见 protocolDurationBucketCount），不存在两份手工数组走偏而在热路径越界 panic
// 或静默错口径的可能。
//
// le 保留字面量而不由 upper 现场格式化：暴露文本必须逐字稳定（FormatFloat 对部分取值会给出
// 指数写法），le 与 upper 的对应关系由 TestProtocolDurationBucketsInvariants 兜底。
var protocolDurationBuckets = []protocolDurationBucket{
	{upper: 0.005, le: "0.005"},
	{upper: 0.01, le: "0.01"},
	{upper: 0.025, le: "0.025"},
	{upper: 0.05, le: "0.05"},
	{upper: 0.1, le: "0.1"},
	{upper: 0.25, le: "0.25"},
	{upper: 0.5, le: "0.5"},
	{upper: 1, le: "1"},
	{upper: 2.5, le: "2.5"},
	{upper: 5, le: "5"},
	{upper: 10, le: "10"},
}

// protocolDurationInfLE 是 +Inf 桶的 le 文本。+Inf 没有有限上界、不参与上界判定，
// 故不进上表：它每次观察固定加一，位置恒为末位（下标 len(protocolDurationBuckets)）。
const protocolDurationInfLE = "+Inf"

// protocolDurationBucketCount 是**含 +Inf 桶在内**的桶总数，也是每个标签组合累计计数切片
// （durationHistogram.buckets）的固定长度：桶表是唯一来源，长度永远对得上。
func protocolDurationBucketCount() int { return len(protocolDurationBuckets) + 1 }

// 发布拒绝原因是**闭集枚举**：v1 只有 quota 一个取值。
// 该集合与 docs/specs/prometheus-metrics.md 的 reason 标签取值一一对应：
// **新增取值必须先改规格并同步测试与 OPERATIONS.md**，不允许实现期就地塞入自由字符串
// （自由字符串会把无界值带进指标标签，违反该规格的标签基数受控约定）。
var knownRejectionReasons = []string{rejectionQuota}

// rejectionQuota 是配额（发布额度或仓库存储配额）拒绝。
const rejectionQuota = "quota"

// 上游断路器判定事件原因同样是**闭集枚举**：
//   - probeFailed：后台/手动探测失败，阻止窗口延长一档；
//   - upstreamError：回源失败触发首次（或再次）自动阻止；
//   - upstreamTimeout：回源超时，被判为**不阻断**（不构成上游不可达证据）；
//   - slowTransfer：「已拿到响应头 + 有传输进展 + 未在超时内传完」= 带宽不足，不阻断；
//   - transferAborted：「已拿到响应头 + 中途被断开」= 连接不稳定，不阻断。
//
// 该集合与 docs/specs/upstream-circuit-breaker.md §3.3 一一对应，
// upstream_timeout 由 docs/specs/upstream-slow-not-unreachable.md §3.6 引入，
// slow_transfer / transfer_aborted 由
// docs/specs/upstream-failure-classification.md §2.3 引入。
// **新增取值必须先改规格并同步测试与 OPERATIONS.md**；闭集外的取值直接忽略，
// 以此保证标签基数受控（仓库名/路径一律不得作为标签，见 ARCHITECTURE.md 指标约定）。
var knownBlockReasons = []string{
	blockReasonProbeFailed,
	blockReasonUpstreamError,
	blockReasonTimeout,
	blockReasonSlowTransfer,
	blockReasonTransferAborted,
}

const (
	// blockReasonProbeFailed 表示探测失败导致阻止窗口延长。
	blockReasonProbeFailed = "probe_failed"
	// blockReasonUpstreamError 表示回源失败触发自动阻止。
	blockReasonUpstreamError = "upstream_error"
	// blockReasonTimeout 表示回源超时被判定不阻断（只记事件类别，不改阻断状态）。
	blockReasonTimeout = "upstream_timeout"
	// blockReasonSlowTransfer 表示「已拿到响应头、有传输进展但未传完」被判定不阻断。
	// 语义与 upstream_timeout 刻意区分：它是带宽不足，处置是等带宽或调大回源超时。
	blockReasonSlowTransfer = "slow_transfer"
	// blockReasonTransferAborted 表示「已拿到响应头、传输中途被断开」被判定不阻断。
	// 处置方向与 slow_transfer 不同：查上游主动断连或中间设备。
	blockReasonTransferAborted = "transfer_aborted"
)

// 解析失败结论同样是**闭集枚举**，且刻意只有两个取值：
//   - confirmed：已确认（上游或本地）资源不存在——正常的 404 流量；
//   - uncertain：失败可能由离线、阻止窗口或上游故障导致——不可判定。
//
// 取值直接对应 domain.ResolveFailureStatus 的两个常量；`Unknown`（没有结论）**不计样本**，
// 没有结论就不是「失败结论」。标签名取 resolution 而非 status：既有
// jianartifact_protocol_requests_total{status} 的 status 是 HTTP 状态码，同名不同义
// 会让 PromQL 阅读者误判。
//
// 本集合**不随阻断事件的 reason 闭集扩展而扩展**（那属另一个维度）。
var knownResolutions = []string{resolutionConfirmed, resolutionUncertain}

const (
	// resolutionConfirmed 表示解析失败已确认资源不存在（正常 404）。
	resolutionConfirmed = "confirmed"
	// resolutionUncertain 表示解析失败不可判定（可能只是暂时不可用）。
	resolutionUncertain = "uncertain"
)

// protocolKey 是制品协议请求计数的标签组合（值均已归一化）。
type protocolKey struct {
	method      string
	status      string
	cacheResult string
}

// durationKey 是协议请求延迟直方图的标签组合（值均已归一化）。
// 与 protocolKey 的区别是**不含 cache_result 维度**：缓存结果会把标签基数再乘三，
// 待实测后再评估（见 docs/specs/protocol-latency-and-in-flight-metrics.md §2 范围外）。
type durationKey struct {
	method string
	status string
}

// durationHistogram 是单个标签组合的累计：各桶计数（末位为 +Inf 桶）+ 观察值总和（秒）。
type durationHistogram struct {
	// buckets 是**累计**计数（Prometheus 直方图语义），长度恒为 protocolDurationBucketCount()。
	buckets []uint64
	// sum 是观察值总和（秒）。
	sum float64
}

// total 返回观察总次数；由直方图定义，它恒等于 +Inf 桶的累计值（不再单独存一份，避免两份状态走偏）。
func (h durationHistogram) total() uint64 {
	// 末位下标即 +Inf 桶，与分配用的 protocolDurationBucketCount() 同源（同取 len(protocolDurationBuckets)）。
	return h.buckets[len(protocolDurationBuckets)]
}

// Registry 累计进程内计数器；并发安全。
type Registry struct {
	mu         sync.Mutex
	protocol   map[protocolKey]uint64
	durations  map[durationKey]durationHistogram
	rejections map[string]uint64
	// blockEvents 是上游断路器阻止事件计数，按闭集原因分区。
	blockEvents map[string]uint64
	// resolveFailures 是解析失败结论计数，按闭集结论分区（confirmed / uncertain）。
	resolveFailures map[string]uint64
	// inFlight 是当前正在处理的协议请求数：由中间件成对增减，
	// 用原子操作读写，不与上面的互斥锁同锁（仪表是瞬时值，无需与计数一致）。
	inFlight atomic.Int64
}

// New 创建空指标登记表。
func New() *Registry {
	return &Registry{
		protocol:        make(map[protocolKey]uint64),
		durations:       make(map[durationKey]durationHistogram),
		rejections:      make(map[string]uint64),
		blockEvents:     make(map[string]uint64),
		resolveFailures: make(map[string]uint64),
	}
}

// ProtocolRequest 记录一次已完成的制品协议请求；标签值在内部归一化。
func (r *Registry) ProtocolRequest(method string, status int, cacheResult string) {
	key := protocolKey{
		method:      normalizeMethod(method),
		status:      normalizeStatus(status),
		cacheResult: normalizeCacheResult(cacheResult),
	}
	r.mu.Lock()
	r.protocol[key]++
	r.mu.Unlock()
}

// ObserveProtocolDuration 记录一次协议请求的端到端耗时观察值；标签值在内部归一化。
// 口径由调用方保证：自请求进入全局中间件链起算，到响应写出完成，含大文件流式下载
// （见 docs/specs/protocol-latency-and-in-flight-metrics.md §2）。
func (r *Registry) ObserveProtocolDuration(method string, status int, elapsed time.Duration) {
	key := durationKey{method: normalizeMethod(method), status: normalizeStatus(status)}
	seconds := elapsed.Seconds()
	// 时钟回拨等异常输入按 0 计：观察值不得为负，否则 _sum 会被扣减、桶也不再单调。
	if seconds < 0 {
		seconds = 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	hist := r.durations[key]
	if hist.buckets == nil {
		hist.buckets = make([]uint64, protocolDurationBucketCount())
	}
	// 累计桶：le 含等号，命中某上界即同时计入其后的所有桶，+Inf 桶每轮固定加一。
	for i, bucket := range protocolDurationBuckets {
		if seconds <= bucket.upper {
			hist.buckets[i]++
		}
	}
	// +Inf 桶恒为末位，下标即有限上界的个数。
	hist.buckets[len(protocolDurationBuckets)]++
	hist.sum += seconds
	r.durations[key] = hist
}

// ProtocolInFlightStart 标记一个协议请求进入处理链（与 ProtocolInFlightEnd 成对调用）。
func (r *Registry) ProtocolInFlightStart() { r.inFlight.Add(1) }

// ProtocolInFlightEnd 标记一个协议请求离开处理链；与 ProtocolInFlightStart 严格成对。
func (r *Registry) ProtocolInFlightEnd() { r.inFlight.Add(-1) }

// PublishRejection 记录一次发布拒绝，按原因分区。
// reason 必须是闭集枚举取值（v1 只有 quota）；闭集外的取值**直接忽略**，
// 以保证标签基数受控、暴露面与规格完全一致。
func (r *Registry) PublishRejection(reason string) {
	if !isKnownRejectionReason(reason) {
		return
	}
	r.mu.Lock()
	r.rejections[reason]++
	r.mu.Unlock()
}

// isKnownRejectionReason 判定原因是否属于闭集枚举。
func isKnownRejectionReason(reason string) bool {
	for _, known := range knownRejectionReasons {
		if reason == known {
			return true
		}
	}
	return false
}

// UpstreamBlockEvent 记录一次上游断路器判定事件，按原因分区。
// reason 必须是闭集枚举取值（probe_failed / upstream_error / upstream_timeout /
// slow_transfer / transfer_aborted）；闭集外的取值**直接忽略**，与 PublishRejection 同构，
// 以保证标签基数受控、暴露面与规格完全一致。upstream_timeout / slow_transfer /
// transfer_aborted 只表示「发生过一次被正确豁免的传输侧失败」，不表示发生过阻断——
// 该族语义是「判定事件类别」，不是「阻断发生次数」。
func (r *Registry) UpstreamBlockEvent(reason string) {
	if !isKnownBlockReason(reason) {
		return
	}
	r.mu.Lock()
	r.blockEvents[reason]++
	r.mu.Unlock()
}

// isKnownBlockReason 判定原因是否属于上游阻止事件的闭集枚举。
func isKnownBlockReason(reason string) bool {
	for _, known := range knownBlockReasons {
		if reason == known {
			return true
		}
	}
	return false
}

// ResolveFailure 记录一次解析失败，按结论分区累加。
//
// resolution 必须是闭集枚举取值（confirmed / uncertain）；闭集外的取值**直接忽略**，
// 与 PublishRejection / UpstreamBlockEvent 同构，以保证标签基数受控、
// 暴露面与规格完全一致。
//
// **采样点唯一性由调用方保证**：一次请求只能调用本方法一次。解析失败判定会在递归层、
// group 成员层被多次记录（且语义是「一旦 uncertain 就不被覆盖」），因此只能在**顶层
// 解析出口**读回最终结论后累加一次——不得在每层失败处顺手加一行，否则一次 group 请求
// 会被计成多次（见 domain.AssetService 顶层出口的说明与钉住该语义的测试）。
func (r *Registry) ResolveFailure(resolution string) {
	if !isKnownResolution(resolution) {
		return
	}
	r.mu.Lock()
	r.resolveFailures[resolution]++
	r.mu.Unlock()
}

// isKnownResolution 判定结论是否属于解析失败的闭集枚举。
func isKnownResolution(resolution string) bool {
	for _, known := range knownResolutions {
		if resolution == known {
			return true
		}
	}
	return false
}

// resolveFailureSnapshot 复制一份解析失败计数快照，避免渲染期间持锁。
func (r *Registry) resolveFailureSnapshot() map[string]uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]uint64, len(r.resolveFailures))
	for k, v := range r.resolveFailures {
		out[k] = v
	}
	return out
}

// rejectionSnapshot 复制一份发布拒绝计数快照，避免渲染期间持锁。
func (r *Registry) rejectionSnapshot() map[string]uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]uint64, len(r.rejections))
	for k, v := range r.rejections {
		out[k] = v
	}
	return out
}

// blockEventSnapshot 复制一份上游阻止事件计数快照，避免渲染期间持锁。
func (r *Registry) blockEventSnapshot() map[string]uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[string]uint64, len(r.blockEvents))
	for k, v := range r.blockEvents {
		out[k] = v
	}
	return out
}

// protocolSnapshot 复制一份计数快照，避免渲染期间持锁。
func (r *Registry) protocolSnapshot() map[protocolKey]uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[protocolKey]uint64, len(r.protocol))
	for k, v := range r.protocol {
		out[k] = v
	}
	return out
}

// durationSnapshot 复制一份延迟直方图快照，避免渲染期间持锁。
// 桶计数切片是引用类型，必须逐条深拷贝：否则快照与登记表共享底层数组，
// 观察侧就地累加会与渲染侧并发读写同一内存（-race 可复现）。
func (r *Registry) durationSnapshot() map[durationKey]durationHistogram {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make(map[durationKey]durationHistogram, len(r.durations))
	for k, v := range r.durations {
		v.buckets = append([]uint64(nil), v.buckets...)
		out[k] = v
	}
	return out
}

// JobStatus 是渲染用的定时任务作业状态快照（由调度器适配而来）。
type JobStatus struct {
	// Name 是作业名称。
	Name string
	// Runs 是已执行次数（含失败）。
	Runs int64
	// Failures 是失败次数（含 panic）。
	Failures int64
	// Running 表示当前是否正在执行。
	Running bool
	// LastRun 是最近一次结束时间；零值表示尚未执行。
	LastRun time.Time
	// Failed 表示最近一次是否失败。
	Failed bool
}

// RuntimeStats 是渲染时的进程运行时快照。
type RuntimeStats struct {
	Goroutines int
	HeapBytes  uint64
	GCCount    uint32
}

// readRuntimeStats 读取真实的进程运行时数据。
func readRuntimeStats() RuntimeStats {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return RuntimeStats{Goroutines: runtime.NumGoroutine(), HeapBytes: ms.HeapAlloc, GCCount: ms.NumGC}
}

// SetRequestDenials 仅使用聚合计数，避免泄漏来源及高基数标签。
func (e *Exposition) SetRequestDenials(f func() uint64) { e.requestDenials = f }

// Exposition 把指标登记表与动态来源渲染为 Prometheus 文本暴露格式。
type Exposition struct {
	requestDenials func() uint64
	registry       *Registry
	jobs           func() []JobStatus  // 定时任务作业快照；nil 表示不输出作业指标
	runtime        func() RuntimeStats // 运行时快照；测试可替换
	// blockedRepositories 是当前处于阻止态（AUTO_BLOCKED / HALF_OPEN）的仓库数；
	// nil 表示未接入状态机，该族整族不输出（无值可报，不虚构 0）。
	blockedRepositories func() int
	// negativeCacheEntries 是当前负缓存有效条目数；nil 表示未接线，该族整族不输出。
	negativeCacheEntries func() int
	securityAuditState   func() SecurityAuditCollectionState
}

// NewExposition 构造渲染器；jobs 与 blockedRepositories 均可为 nil。
func NewExposition(registry *Registry, jobs func() []JobStatus) *Exposition {
	return &Exposition{registry: registry, jobs: jobs, runtime: readRuntimeStats}
}

// SetBlockedRepositories 注入「当前阻止态仓库数」取数回调。
// 由装配层在状态机就绪后调用；未调用（nil）时该指标族整族不输出。
// 回调在每次抓取时调用，不缓存——抓取路径必须只读内存、不查库、不访问网络。
func (e *Exposition) SetBlockedRepositories(f func() int) { e.blockedRepositories = f }

// SetNegativeCacheEntries 注入「当前负缓存有效条目数」取数回调。
// 与 SetBlockedRepositories 同构：未接线（nil）时该族整族不输出；
// 回调在每次抓取时调用，只读内存态（内部会顺带清理过期条目），
// 不查库、不访问网络。
func (e *Exposition) SetNegativeCacheEntries(f func() int) { e.negativeCacheEntries = f }

// SecurityAuditCollectionState 是唯一可公开的采集状态标签。
type SecurityAuditCollectionState string

// SetSecurityAuditState 注入只读内存的采集状态回调；未接线不输出该指标。
func (e *Exposition) SetSecurityAuditState(f func() SecurityAuditCollectionState) {
	e.securityAuditState = f
}

func (e *Exposition) securityAuditCollectionFamily() family {
	f := family{name: metricPrefix + "security_audit_collection_state", kind: "gauge", help: "安全审计采集状态，当前状态为一，其余为零"}
	if e.securityAuditState == nil {
		return f
	}
	f.available = true
	state := e.securityAuditState()
	switch state {
	case "healthy", "degraded", "unavailable":
	default:
		state = "unknown"
	}
	for _, label := range []SecurityAuditCollectionState{"healthy", "degraded", "unknown", "unavailable"} {
		f.samples = append(f.samples, sample{labels: []labelPair{{name: "state", value: string(label)}}, value: boolValue(label == state)})
	}
	return f
}

// WritePrometheus 按文本暴露格式写出当前指标快照。
func (e *Exposition) WritePrometheus(w io.Writer) {
	if e.requestDenials != nil {
		_, _ = fmt.Fprintf(w, "# TYPE jianartifact_request_budget_denials_total counter\njianartifact_request_budget_denials_total %d\n", e.requestDenials())
	}
	_, _ = io.WriteString(w, e.render())
}

// labelPair 是单个标签。
type labelPair struct {
	name  string
	value string
}

// sample 是单个样本行。
type sample struct {
	// suffix 是指标名后缀（直方图的 _bucket / _sum / _count）；空串表示直接用族名。
	suffix string
	// group 是排序分组键：同族样本先按分组键升序，再按 order 升序。
	// 计数器 / 仪表的既有行为是「按标签值排序」，这些样本留空由标签值兜底（逐字不变）；
	// 直方图显式给键，才能让 _bucket / _sum / _count 按标签组合分组、组内按 order 排列。
	group string
	// order 是组内序号：直方图用它让桶按上界升序、+Inf 居末，_sum / _count 紧随其后。
	order  int
	labels []labelPair
	value  string
}

// groupKey 返回样本的排序分组键：未显式指定时退化为标签值拼接。
func (s sample) groupKey() string {
	if s.group != "" {
		return s.group
	}
	return labelsKey(s.labels)
}

// family 是一组同名指标（HELP / TYPE / 样本）。
type family struct {
	name      string
	help      string
	kind      string // counter / gauge / histogram
	available bool   // 该指标族是否随进程存在（与当前是否有样本无关）
	samples   []sample
}

// render 生成完整文本：指标按名称排序，样本按标签值排序，保证输出稳定。
func (e *Exposition) render() string {
	families := []family{
		e.protocolFamily(),
		e.protocolDurationFamily(),
		e.protocolInFlightFamily(),
		e.rejectionFamily(),
		e.blockEventFamily(),
		e.blockedRepositoriesFamily(),
		e.resolveFailureFamily(),
		e.negativeCacheEntriesFamily(),
		e.securityAuditCollectionFamily(),
		e.schedulerFamily("runs_total", "counter", "定时任务作业累计执行次数", func(st JobStatus) *sample {
			return &sample{labels: jobLabels(st.Name), value: strconv.FormatInt(st.Runs, 10)}
		}),
		e.schedulerFamily("failures_total", "counter", "定时任务作业累计失败次数（含 panic）", func(st JobStatus) *sample {
			return &sample{labels: jobLabels(st.Name), value: strconv.FormatInt(st.Failures, 10)}
		}),
		e.schedulerFamily("running", "gauge", "定时任务作业当前是否正在执行", func(st JobStatus) *sample {
			return &sample{labels: jobLabels(st.Name), value: boolValue(st.Running)}
		}),
		e.schedulerFamily("last_run_timestamp_seconds", "gauge", "定时任务作业最近一次结束的 Unix 时间（秒），尚未执行时无样本", func(st JobStatus) *sample {
			if st.LastRun.IsZero() {
				return nil
			}
			return &sample{labels: jobLabels(st.Name), value: timestampValue(st.LastRun)}
		}),
		e.schedulerFamily("last_run_failed", "gauge", "定时任务作业最近一次是否失败，尚未执行时无样本", func(st JobStatus) *sample {
			if st.LastRun.IsZero() {
				return nil
			}
			return &sample{labels: jobLabels(st.Name), value: boolValue(st.Failed)}
		}),
	}
	rs := e.runtime()
	families = append(families,
		family{name: runtimeGoroutines, help: "当前 goroutine 数量", kind: "gauge", available: true,
			samples: []sample{{value: strconv.Itoa(rs.Goroutines)}}},
		family{name: runtimeHeapBytes, help: "当前堆占用字节数", kind: "gauge", available: true,
			samples: []sample{{value: strconv.FormatUint(rs.HeapBytes, 10)}}},
		family{name: runtimeGCTotal, help: "累计 GC 次数", kind: "counter", available: true,
			samples: []sample{{value: strconv.FormatUint(uint64(rs.GCCount), 10)}}},
	)

	sort.Slice(families, func(i, j int) bool { return families[i].name < families[j].name })
	var b strings.Builder
	for _, f := range families {
		// 固定指标族即使暂无样本也输出 HELP / TYPE：抓取端据此发现指标，样本行只反映真实数据。
		if !f.available {
			continue
		}
		sortSamples(f.samples)
		// 逐片写入而不是拼接字符串：拼接串每族 / 每样本各多分配一次，
		// 而分片写进 builder 的字节与拼接结果完全相同（输出逐字节不变）。
		b.WriteString("# HELP ")
		b.WriteString(f.name)
		b.WriteString(" ")
		b.WriteString(escapeHelp(f.help))
		b.WriteString("\n")
		b.WriteString("# TYPE ")
		b.WriteString(f.name)
		b.WriteString(" ")
		b.WriteString(f.kind)
		b.WriteString("\n")
		for _, s := range f.samples {
			b.WriteString(f.name)
			b.WriteString(s.suffix)
			writeLabels(&b, s.labels)
			b.WriteString(" ")
			b.WriteString(s.value)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// protocolFamily 汇总制品协议请求计数；进程存在即视为可用（首抓无样本时仍输出 HELP / TYPE）。
func (e *Exposition) protocolFamily() family {
	f := family{
		name:      protocolMetric,
		help:      "制品协议请求完成计数（按方法、状态码与缓存结果分区）",
		kind:      "counter",
		available: true,
	}
	for key, count := range e.registry.protocolSnapshot() {
		f.samples = append(f.samples, sample{
			labels: []labelPair{
				{name: "cache_result", value: key.cacheResult},
				{name: "method", value: key.method},
				{name: "status", value: key.status},
			},
			value: strconv.FormatUint(count, 10),
		})
	}
	return f
}

// protocolDurationFamily 渲染协议请求端到端耗时直方图；进程存在即视为可用，
// 首抓无样本时仍输出 HELP / TYPE。桶按上界升序、+Inf 居末，随后紧跟 _sum 与 _count。
func (e *Exposition) protocolDurationFamily() family {
	f := family{
		name:      protocolDurationMetric,
		help:      "制品协议请求端到端耗时分布（秒；含响应写出，按方法与状态码分区）",
		kind:      "histogram",
		available: true,
	}
	for key, hist := range e.registry.durationSnapshot() {
		// 分组键只含 method / status：_bucket（带 le）与 _sum / _count（不带 le）要排在一起。
		group := labelsKey([]labelPair{{name: "method", value: key.method}, {name: "status", value: key.status}})
		base := []labelPair{{name: "method", value: key.method}, {name: "status", value: key.status}}
		for i, bucket := range protocolDurationBuckets {
			f.samples = append(f.samples, sample{
				suffix: "_bucket",
				group:  group,
				order:  i,
				labels: []labelPair{
					{name: "le", value: bucket.le},
					{name: "method", value: key.method},
					{name: "status", value: key.status},
				},
				value: strconv.FormatUint(hist.buckets[i], 10),
			})
		}
		// +Inf 桶：le 为常量文本，恒居末位（下标 len(protocolDurationBuckets)），_sum / _count 紧随其后。
		f.samples = append(f.samples, sample{
			suffix: "_bucket",
			group:  group,
			order:  len(protocolDurationBuckets),
			labels: []labelPair{
				{name: "le", value: protocolDurationInfLE},
				{name: "method", value: key.method},
				{name: "status", value: key.status},
			},
			value: strconv.FormatUint(hist.buckets[len(protocolDurationBuckets)], 10),
		})
		f.samples = append(f.samples,
			sample{
				suffix: "_sum",
				group:  group,
				order:  protocolDurationBucketCount(),
				labels: base,
				value:  strconv.FormatFloat(hist.sum, 'g', -1, 64),
			},
			sample{
				suffix: "_count",
				group:  group,
				order:  protocolDurationBucketCount() + 1,
				labels: base,
				value:  strconv.FormatUint(hist.total(), 10),
			},
		)
	}
	return f
}

// protocolInFlightFamily 渲染当前正在处理的协议请求数；进程存在即视为可用。
// 无标签：路径 / 仓库名 / 用户等无界值一律不做标签（ARCHITECTURE.md 标签基数约定）。
func (e *Exposition) protocolInFlightFamily() family {
	return family{
		name:      protocolInFlightMetric,
		help:      "当前正在处理的制品协议请求数（含响应写出）",
		kind:      "gauge",
		available: true,
		samples:   []sample{{value: strconv.FormatInt(e.registry.inFlight.Load(), 10)}},
	}
}

// rejectionFamily 汇总发布拒绝计数；进程存在即视为可用，
// 首抓无样本时仍输出 HELP / TYPE，样本行只反映真实数据。
func (e *Exposition) rejectionFamily() family {
	f := family{
		name:      rejectionMetric,
		help:      "发布被拒绝的累计次数（按拒绝原因分区；原因取值是闭集枚举）",
		kind:      "counter",
		available: true,
	}
	for reason, count := range e.registry.rejectionSnapshot() {
		f.samples = append(f.samples, sample{
			labels: []labelPair{{name: "reason", value: reason}},
			value:  strconv.FormatUint(count, 10),
		})
	}
	return f
}

// blockEventFamily 汇总上游断路器判定事件计数（reason 含「被判为不阻断」的
// upstream_timeout，故该族语义是**判定事件类别**而非「阻断发生次数」）；
// 进程存在即视为可用，首抓无样本时仍输出 HELP / TYPE，样本行只反映真实数据。
func (e *Exposition) blockEventFamily() family {
	f := family{
		name:      blockEventsMetric,
		help:      "上游断路器判定事件累计次数（按原因分区；原因取值是闭集枚举）",
		kind:      "counter",
		available: true,
	}
	for reason, count := range e.registry.blockEventSnapshot() {
		f.samples = append(f.samples, sample{
			labels: []labelPair{{name: "reason", value: reason}},
			value:  strconv.FormatUint(count, 10),
		})
	}
	return f
}

// blockedRepositoriesFamily 报告当前处于阻止态（AUTO_BLOCKED / HALF_OPEN）的仓库数。
// 无标签：仓库名/路径不得作为标签（ARCHITECTURE.md 标签基数约定）。
// 未接入状态机（回调为 nil）时该族不可用，整族不输出——无值可报，不虚构 0。
func (e *Exposition) blockedRepositoriesFamily() family {
	f := family{
		name:      blockedRepoMetric,
		help:      "当前处于阻止态（自动阻止或半开试探）的上游仓库数",
		kind:      "gauge",
		available: e.blockedRepositories != nil,
	}
	if e.blockedRepositories == nil {
		return f
	}
	f.samples = []sample{{value: strconv.Itoa(e.blockedRepositories())}}
	return f
}

// resolveFailureFamily 汇总解析失败结论计数；进程存在即视为可用，
// 首抓无样本时仍输出 HELP / TYPE，样本行只反映真实数据。
//
// 与 blockEventFamily 的边界：本族是「请求解析结果」维度，只回答这次解析的结论；
// 同一次上游故障可能让两族各自加一，但两者不可相加、不可互相推导。
func (e *Exposition) resolveFailureFamily() family {
	f := family{
		name:      resolveFailuresMetric,
		help:      "解析失败累计次数（按结论分区；结论取值是闭集枚举：confirmed / uncertain）",
		kind:      "counter",
		available: true,
	}
	for resolution, count := range e.registry.resolveFailureSnapshot() {
		f.samples = append(f.samples, sample{
			labels: []labelPair{{name: "resolution", value: resolution}},
			value:  strconv.FormatUint(count, 10),
		})
	}
	return f
}

// negativeCacheEntriesFamily 报告当前负缓存有效条目数（无标签）。
// 无标签：仓库名/路径不得作为标签（ARCHITECTURE.md 标签基数约定）。
// 未接线（回调为 nil）时该族不可用，整族不输出——无值可报，不虚构 0。
func (e *Exposition) negativeCacheEntriesFamily() family {
	f := family{
		name:      negativeCacheMetric,
		help:      "当前 404 负缓存的有效条目数（清理过期后统计）",
		kind:      "gauge",
		available: e.negativeCacheEntries != nil,
	}
	if e.negativeCacheEntries == nil {
		return f
	}
	f.samples = []sample{{value: strconv.Itoa(e.negativeCacheEntries())}}
	return f
}

// schedulerFamily 汇总某个调度器作业指标；suffix 为指标名后缀。// 未接入调度器（jobs 为 nil）时该族不可用，整族不输出。
func (e *Exposition) schedulerFamily(suffix, kind, help string, build func(JobStatus) *sample) family {
	f := family{name: metricPrefix + "scheduler_job_" + suffix, help: help, kind: kind, available: e.jobs != nil}
	if e.jobs == nil {
		return f
	}
	for _, st := range e.jobs() {
		if s := build(st); s != nil {
			f.samples = append(f.samples, *s)
		}
	}
	return f
}

// jobLabels 返回作业指标的标签集合。
func jobLabels(name string) []labelPair {
	return []labelPair{{name: "job", value: name}}
}

// boolValue 把布尔量渲染为 0 / 1。
func boolValue(v bool) string {
	if v {
		return "1"
	}
	return "0"
}

// timestampValue 把时间渲染为秒级浮点（保留毫秒精度）。
func timestampValue(t time.Time) string {
	return strconv.FormatFloat(float64(t.UnixMilli())/1000, 'f', -1, 64)
}

// normalizeMethod 归一化请求方法：未知方法归 other。
func normalizeMethod(method string) string {
	upper := strings.ToUpper(method)
	if knownMethods[upper] {
		return upper
	}
	return labelOther
}

// normalizeStatus 归一化状态码：合法三位码按字面量，其余归 other。
func normalizeStatus(status int) string {
	if status < 100 || status > 599 {
		return labelOther
	}
	return strconv.Itoa(status)
}

// normalizeCacheResult 归一化缓存结果：仅保留 hit / miss，其余归 unknown。
func normalizeCacheResult(result string) string {
	switch result {
	case cacheHit:
		return cacheHit
	case cacheMiss:
		return cacheMiss
	default:
		return cacheUnknown
	}
}

// sortSamples 按分组键与组内序号排序，保证输出稳定。
func sortSamples(samples []sample) {
	// 分组键在排序前一次性落地：比较器里现算会让 O(n log n) 次比较各拼一次标签值字符串
	// （未显式给键的既有族每次比较都分配一个拼接串，是 /metrics 渲染的主要分配来源之一）。
	// groupKey 对已显式给键的样本原样返回，故此处等价于「只给空 group 的样本补上兜底键」。
	// group 只参与排序、不进暴露文本，回填它不改变任何输出字节。
	for i := range samples {
		samples[i].group = samples[i].groupKey()
	}
	sort.Slice(samples, func(i, j int) bool {
		if samples[i].group != samples[j].group {
			return samples[i].group < samples[j].group
		}
		return samples[i].order < samples[j].order
	})
}

// labelsKey 生成用于排序的标签值拼接键。
func labelsKey(labels []labelPair) string {
	var b strings.Builder
	// 分片写入而不是逐标签拼接：拼接串每个标签多分配一次，而键只用于排序、不进暴露文本。
	for _, l := range labels {
		b.WriteString(l.name)
		b.WriteString("\x00")
		b.WriteString(l.value)
		b.WriteString("\x00")
	}
	return b.String()
}

// writeLabels 写出标签集合，值按文本暴露格式转义。
func writeLabels(b *strings.Builder, labels []labelPair) {
	if len(labels) == 0 {
		return
	}
	b.WriteString("{")
	for i, l := range labels {
		if i > 0 {
			b.WriteString(",")
		}
		// 分片写入而不是 l.name + `="` + 转义值 + `"` 拼接：拼接串每标签多分配一次，
		// 而逐片写进 builder 的字节完全相同。
		b.WriteString(l.name)
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(l.value))
		b.WriteString(`"`)
	}
	b.WriteString("}")
}

// labelValueEscaper 转义标签值中的反斜杠、双引号与换行。
// 包级只建一次：Replacer 构造完成后不可变，strings 包文档保证它可被多个 goroutine 并发使用
// （抓取与渲染本就会并发跑在同一进程里）；而在每样本每标签的路径上重建一次转义表，
// 会把 /metrics 的分配量放大到输出体积的数十倍。
var labelValueEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// helpEscaper 转义 HELP 文本中的反斜杠与换行；与标签值转义同理，包级只建一次。
var helpEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`)

// escapeLabelValue 转义标签值中的反斜杠、双引号与换行。
func escapeLabelValue(value string) string { return labelValueEscaper.Replace(value) }

// escapeHelp 转义 HELP 文本中的反斜杠与换行。
func escapeHelp(help string) string { return helpEscaper.Replace(help) }
