package httpserver

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/metrics"
)

// observedDuration 是一次延迟观察的入参快照。
type observedDuration struct {
	method  string
	status  int
	elapsed time.Duration
}

// observerSpy 是 ProtocolObserver 的测试替身：记录成对增减与观察值，
// 并在处理期间读取当前在途数，验证 +1 确实先于业务处理。
type observerSpy struct {
	mu        sync.Mutex
	starts    int
	ends      int
	inFlight  int
	peak      int
	durations []observedDuration
}

func (s *observerSpy) ProtocolInFlightStart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starts++
	s.inFlight++
	if s.inFlight > s.peak {
		s.peak = s.inFlight
	}
}

func (s *observerSpy) ProtocolInFlightEnd() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ends++
	s.inFlight--
}

func (s *observerSpy) ObserveProtocolDuration(method string, status int, elapsed time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.durations = append(s.durations, observedDuration{method: method, status: status, elapsed: elapsed})
}

// snapshot 返回当前的在途数（处理期间读取用）。
func (s *observerSpy) snapshot() (starts, ends, inFlight, peak int, durations []observedDuration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.starts, s.ends, s.inFlight, s.peak, append([]observedDuration(nil), s.durations...)
}

// TestProtocolObserverPairsInFlightAndObservesDuration 协议中间件内：
// 处理期间在途并发为 1（+1 先于业务处理）、处理结束后成对归零（-1）；
// 延迟观察值按端到端口径记录（含响应写出），标签为方法 / 最终状态码。
func TestProtocolObserverPairsInFlightAndObservesDuration(t *testing.T) {
	t.Parallel()
	spy := &observerSpy{}
	inFlightDuringHandling := -1
	protocolMetricCalls := 0

	h := New("test",
		WithProtocolPrefixes("/repository"),
		WithProtocolObserver(spy),
		WithProtocolMetric(func(*gin.Context) { protocolMetricCalls++ }),
		WithProtocolRoutes(func(r gin.IRouter) {
			r.GET("/repository/raw/demo/slow.txt", func(c *gin.Context) {
				_, _, current, _, _ := spy.snapshot()
				inFlightDuringHandling = current
				// 模拟慢响应：与迟到的响应写出一起构成端到端耗时。
				time.Sleep(10 * time.Millisecond)
				c.String(http.StatusOK, "payload")
			})
		}),
	).Handler(nil)

	req := httptest.NewRequest(http.MethodGet, "/repository/raw/demo/slow.txt", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("协议请求应 200，实际 %d", rec.Code)
	}
	if inFlightDuringHandling != 1 {
		t.Fatalf("处理期间在途并发应为 1，实际 %d", inFlightDuringHandling)
	}
	starts, ends, inFlight, peak, durations := spy.snapshot()
	if starts != 1 || ends != 1 || inFlight != 0 {
		t.Fatalf("在途计数应成对（+1/-1）且结束归零：starts=%d ends=%d inFlight=%d", starts, ends, inFlight)
	}
	if peak != 1 {
		t.Fatalf("峰值在途并发应为 1，实际 %d", peak)
	}
	if len(durations) != 1 {
		t.Fatalf("应记录一次延迟观察，实际 %d 次", len(durations))
	}
	got := durations[0]
	if got.method != http.MethodGet || got.status != http.StatusOK {
		t.Fatalf("观察标签应为 GET/200，实际 %s/%d", got.method, got.status)
	}
	// 端到端耗时含业务处理与响应写出，不得小于处理耗时（含毫秒截断余量）。
	if got.elapsed < 10*time.Millisecond {
		t.Fatalf("端到端耗时应 ≥10ms，实际 %s", got.elapsed)
	}
	// 既有协议指标钩子行为不变：协议路径照常调用一次。
	if protocolMetricCalls != 1 {
		t.Fatalf("协议指标钩子应调用 1 次，实际 %d 次", protocolMetricCalls)
	}
}

// TestProtocolObserverOnlyCoversProtocolPaths 观察器与既有协议指标钩子同口径：
// 只有协议路径才计数（管理端点不计数、不观察）。
func TestProtocolObserverOnlyCoversProtocolPaths(t *testing.T) {
	t.Parallel()
	spy := &observerSpy{}
	protocolMetricCalls := 0

	h := New("test",
		WithProtocolPrefixes("/repository"),
		WithProtocolObserver(spy),
		WithProtocolMetric(func(*gin.Context) { protocolMetricCalls++ }),
		WithProtocolRoutes(func(r gin.IRouter) {
			r.GET("/repository/raw/demo/a.txt", func(c *gin.Context) { c.String(http.StatusOK, "a") })
		}),
	).Handler(nil)

	for _, path := range []string{"/healthz", "/repository/raw/demo/a.txt"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}

	starts, ends, inFlight, _, durations := spy.snapshot()
	if starts != 1 || ends != 1 || inFlight != 0 || len(durations) != 1 {
		t.Fatalf("只有协议路径才应计数与观察：starts=%d ends=%d inFlight=%d durations=%d", starts, ends, inFlight, len(durations))
	}
	if durations[0].method != http.MethodGet {
		t.Fatalf("观察标签应为 GET，实际 %s", durations[0].method)
	}
	if protocolMetricCalls != 1 {
		t.Fatalf("协议指标钩子应只被协议路径调用 1 次，实际 %d 次", protocolMetricCalls)
	}
}

// TestProtocolObserverReleasesInFlightOnPanic 业务侧 panic 时在途并发仍成对释放：
// gin.Recovery 在最外层，panic 直接穿透本中间件，释放若写在 c.Next() 之后的普通语句里
// 就拿不到执行机会——+1 会永久泄漏，把「服务是否饱和」这一读数污染成单调上升。
// panic 由 gin.Recovery 恢复为 500；该路径不记录观察值（与既有协议指标钩子同口径）。
func TestProtocolObserverReleasesInFlightOnPanic(t *testing.T) {
	// 本用例改 gin 包级全局（屏蔽 Recovery 打印的 panic 栈），故不并行：
	// 并行用例在顺序用例全部结束后才启动，不会被这里的改写影响。
	prevWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = io.Discard
	defer func() { gin.DefaultErrorWriter = prevWriter }()

	spy := &observerSpy{}
	protocolMetricCalls := 0
	h := New("test",
		WithProtocolPrefixes("/repository"),
		WithProtocolObserver(spy),
		WithProtocolMetric(func(*gin.Context) { protocolMetricCalls++ }),
		WithProtocolRoutes(func(r gin.IRouter) {
			r.GET("/repository/raw/demo/boom.txt", func(*gin.Context) { panic("boom") })
		}),
	).Handler(nil)

	req := httptest.NewRequest(http.MethodGet, "/repository/raw/demo/boom.txt", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("panic 应被 gin.Recovery 恢复为 500，实际 %d", rec.Code)
	}
	starts, ends, inFlight, _, durations := spy.snapshot()
	if starts != 1 || ends != 1 || inFlight != 0 {
		t.Fatalf("panic 后仍应在途成对且归零：starts=%d ends=%d inFlight=%d", starts, ends, inFlight)
	}
	if len(durations) != 0 {
		t.Fatalf("panic 路径不应记录延迟观察值，实际 %d 次", len(durations))
	}
	if protocolMetricCalls != 0 {
		t.Fatalf("panic 路径既有协议指标钩子行为不变（不应调用），实际 %d 次", protocolMetricCalls)
	}
	// 释放后继续承接新请求：泄漏会让计数只增不减。
	req = httptest.NewRequest(http.MethodGet, "/repository/raw/demo/boom.txt", nil)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if starts, ends, inFlight, _, _ = spy.snapshot(); starts != 2 || ends != 2 || inFlight != 0 {
		t.Fatalf("连续 panic 请求仍应成对归零：starts=%d ends=%d inFlight=%d", starts, ends, inFlight)
	}
}

// TestProtocolObserverPairsOnErrorStatus 异常终态（500）与提前返回同样成对，
// 且观察值记录的是最终状态码（500 是合法三位码，不被归入 other）。
func TestProtocolObserverPairsOnErrorStatus(t *testing.T) {
	t.Parallel()
	spy := &observerSpy{}
	protocolMetricCalls := 0
	h := New("test",
		WithProtocolPrefixes("/repository"),
		WithProtocolObserver(spy),
		WithProtocolMetric(func(*gin.Context) { protocolMetricCalls++ }),
		WithProtocolRoutes(func(r gin.IRouter) {
			r.GET("/repository/raw/demo/broken.txt", func(c *gin.Context) {
				c.AbortWithStatus(http.StatusInternalServerError)
			})
		}),
	).Handler(nil)

	req := httptest.NewRequest(http.MethodGet, "/repository/raw/demo/broken.txt", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("应返回 500，实际 %d", rec.Code)
	}
	starts, ends, inFlight, _, durations := spy.snapshot()
	if starts != 1 || ends != 1 || inFlight != 0 {
		t.Fatalf("异常终态仍应成对归零：starts=%d ends=%d inFlight=%d", starts, ends, inFlight)
	}
	if len(durations) != 1 {
		t.Fatalf("异常终态应记录一次观察值，实际 %d 次", len(durations))
	}
	if durations[0].status != http.StatusInternalServerError {
		t.Fatalf("观察值应记录最终状态码 500，实际 %d", durations[0].status)
	}
	if protocolMetricCalls != 1 {
		t.Fatalf("既有协议指标钩子应照常调用 1 次，实际 %d 次", protocolMetricCalls)
	}
}

// TestProtocolObserverAcceptsMetricsRegistry *metrics.Registry 结构化满足 ProtocolObserver
// （装配层无需适配器）：抓取文本能看到一次观察与归零后的在途并发。
func TestProtocolObserverAcceptsMetricsRegistry(t *testing.T) {
	t.Parallel()
	reg := metrics.New()
	h := New("test",
		WithProtocolPrefixes("/repository"),
		WithProtocolObserver(reg),
		WithProtocolRoutes(func(r gin.IRouter) {
			r.GET("/repository/raw/demo/a.txt", func(c *gin.Context) { c.String(http.StatusOK, "a") })
		}),
	).Handler(nil)

	req := httptest.NewRequest(http.MethodGet, "/repository/raw/demo/a.txt", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("协议请求应 200，实际 %d", rec.Code)
	}

	exp := metrics.NewExposition(reg, nil)
	var buf strings.Builder
	exp.WritePrometheus(&buf)
	out := buf.String()
	for _, want := range []string{
		`jianartifact_protocol_request_duration_seconds_count{method="GET",status="200"} 1`,
		"jianartifact_protocol_requests_in_flight 0",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("暴露文本缺少 %q：\n%s", want, out)
		}
	}
}
