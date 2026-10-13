package main

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// stubUpstream 是进程内桩上游：对任意路径返回确定性字节，并统计命中次数。
//
// 命中计数是 single-flight 场景的证据来源——同键 N 并发首拉之后，桩上游的 GET 命中数
// 必须恰好为 1（按路径记账，因此「同键」的判定不依赖请求数目推算）。
// 它只监听回环地址，且只在 harness 进程内存在，**不得用于生产部署**。
type stubUpstream struct {
	payload  []byte
	delay    time.Duration
	listener net.Listener
	server   *http.Server

	gets  atomic.Int64
	heads atomic.Int64
	other atomic.Int64

	mu         sync.Mutex
	getsByPath map[string]int64
}

// newStubUpstream 构造桩上游；payloadBytes 为每次回源的正文大小，delay 为人为延迟。
func newStubUpstream(payloadBytes int64, delay time.Duration) *stubUpstream {
	if payloadBytes < 0 {
		payloadBytes = 0
	}
	if delay < 0 {
		delay = 0
	}
	payload := make([]byte, payloadBytes)
	for i := range payload {
		// 确定性填充：同一路径每次回源都得到逐字节相同的正文，
		// 冷回源与热命中可作为同一份内容比对。
		payload[i] = byte(i*7%251) + 1
	}
	return &stubUpstream{
		payload:    payload,
		delay:      delay,
		getsByPath: make(map[string]int64),
	}
}

// start 起监听并开始服务：绑定回环随机端口，避免与其它进程抢端口。
// 返回后 url() 即可用。
func (s *stubUpstream) start() error {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	s.listener = listener
	s.server = &http.Server{Handler: http.HandlerFunc(s.serve), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.server.Serve(listener) }()
	return nil
}

// url 返回桩上游基址（形如 http://127.0.0.1:<随机端口>）。
func (s *stubUpstream) url() string {
	if s.listener == nil {
		return ""
	}
	return "http://" + s.listener.Addr().String()
}

// stop 优雅关停桩上游。
func (s *stubUpstream) stop() {
	if s.server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.server.Shutdown(ctx)
}

// serve 处理 GET / HEAD：返回确定性正文并记账；其余方法一律 405（不回源）。
func (s *stubUpstream) serve(w http.ResponseWriter, r *http.Request) {
	// 人为延迟：把冷回源窗口拉宽到明显大于并发请求的到达间隔，
	// single-flight 场景才能稳定把 N 个并发首拉压进同一次回源；请求提前取消时立即返回。
	if s.delay > 0 {
		timer := time.NewTimer(s.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-r.Context().Done():
			return
		}
	}
	switch r.Method {
	case http.MethodGet:
		s.gets.Add(1)
		s.countPath(r.URL.Path)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(s.payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(s.payload)
	case http.MethodHead:
		s.heads.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(s.payload)))
		w.WriteHeader(http.StatusOK)
	default:
		s.other.Add(1)
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// countPath 按请求路径累加 GET 次数。
func (s *stubUpstream) countPath(path string) {
	s.mu.Lock()
	s.getsByPath[path]++
	s.mu.Unlock()
}

// upstreamStats 是桩上游的命中计数快照。
type upstreamStats struct {
	// URL 是桩上游基址（回环随机端口）。
	URL string `json:"url"`
	// GetsTotal 是累计 GET 命中数（一次回源一次）。
	GetsTotal int64 `json:"getsTotal"`
	// HeadsTotal 是累计 HEAD 命中数（连接探测走 HEAD）。
	HeadsTotal int64 `json:"headsTotal"`
	// OtherTotal 是其它方法的请求数（桩上游一律 405）。
	OtherTotal int64 `json:"otherTotal"`
	// GetsByPath 是按请求路径的 GET 命中数：single-flight 证据即「该键恰好 1 次」。
	GetsByPath map[string]int64 `json:"getsByPath"`
	// DelayMillis 是桩上游人为延迟（毫秒）。
	DelayMillis int64 `json:"delayMillis"`
	// PayloadBytes 是每次回源的正文大小。
	PayloadBytes int64 `json:"payloadBytes"`
}

// snapshot 复制一份命中计数快照。
func (s *stubUpstream) snapshot() upstreamStats {
	s.mu.Lock()
	byPath := make(map[string]int64, len(s.getsByPath))
	for path, count := range s.getsByPath {
		byPath[path] = count
	}
	s.mu.Unlock()
	return upstreamStats{
		URL:          s.url(),
		GetsTotal:    s.gets.Load(),
		HeadsTotal:   s.heads.Load(),
		OtherTotal:   s.other.Load(),
		GetsByPath:   byPath,
		DelayMillis:  s.delay.Milliseconds(),
		PayloadBytes: int64(len(s.payload)),
	}
}
