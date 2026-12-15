package main

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// stubPageBytes 是派生正文的基础块大小：整份正文按该块拼接生成。
// 取 4KiB 是「每字节都随路径确定」与「生成开销可忽略」的折中：
// 基础块只与路径有关、与 -upstream-bytes 无关，摊一次即可拼出任意大小的正文。
const stubPageBytes = 4096

// stubUpstream 是进程内桩上游：对任意路径返回**按路径派生**的确定性字节，并统计命中次数。
//
// 为什么正文必须逐路径不同（而不是任意路径返回同一份字节）：
// blob 存储是内容寻址的（按内容 sha256 分片寻址、命中即去重丢弃），若所有路径返回同一份字节，
// 几十个「独立键」在磁盘上会被去重成同一个 blob —— 内容寻址去重路径被严重放大，
// proxy / group 场景的冷回源写盘行为随之失真（修复前实测：6768 次不同路径的冷回源只落下 1 个 blob）。
//
// 派生规则（三件事同时成立）：
//  1. 每路径固定：正文只由请求路径决定，同一路径的任何一次回源都逐字节相同，
//     冷回源与热命中可作为同一份内容比对，跨轮次、跨机器也可复现；
//  2. 跨路径不同：不同路径的正文互不相同，每个键各自落一个 blob，去重路径回到真实形态；
//  3. 大小可控：正文长度恒为 -upstream-bytes（不随路径浮动），报告里的 payloadBytes 仍是单一数值。
//
// 命中计数是 single-flight 场景的证据来源——同键 N 并发首拉之后，桩上游的 GET 命中数
// 必须恰好为 1（按路径记账，因此「同键」的判定不依赖请求数目推算）。
// 它只监听回环地址，且只在 harness 进程内存在，**不得用于生产部署**。
type stubUpstream struct {
	payloadBytes int64
	delay        time.Duration
	listener     net.Listener
	server       *http.Server

	gets  atomic.Int64
	heads atomic.Int64
	other atomic.Int64

	mu         sync.Mutex
	getsByPath map[string]int64
}

// newStubUpstream 构造桩上游；payloadBytes 为每次回源的正文大小，delay 为人为延迟。
// 正文不在此处预生成：它按路径现算（见 payloadFor），因此内存占用与路径数量无关。
func newStubUpstream(payloadBytes int64, delay time.Duration) *stubUpstream {
	if payloadBytes < 0 {
		payloadBytes = 0
	}
	if delay < 0 {
		delay = 0
	}
	return &stubUpstream{
		payloadBytes: payloadBytes,
		delay:        delay,
		getsByPath:   make(map[string]int64),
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
		// GET 的正文随路径派生：HEAD 的 Content-Length 与之一致（同为 -upstream-bytes）。
		payload := s.payloadFor(r.URL.Path)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	case http.MethodHead:
		s.heads.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(s.payloadBytes, 10))
		w.WriteHeader(http.StatusOK)
	default:
		s.other.Add(1)
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// payloadFor 派生该路径的正文：以 sha256(path) 为种子摊出 4KiB 基础块，再按块序号混淆后拼接。
// 纯函数式实现（不缓存任何字节，内存占用与路径数量无关）：每字节都由路径 + 偏移决定，跨轮可复现。
// 代价是 O(正文大小) 的纯计算（1MiB 正文约 1ms 量级，基础块的 128 次摘要约占其中 20µs），
// 相对一次回源的磁盘写入与网络往返可忽略；换算公式本身不依赖任何外部状态。
func (s *stubUpstream) payloadFor(path string) []byte {
	if s.payloadBytes <= 0 {
		return nil
	}
	page := stubPage(path)
	payload := make([]byte, s.payloadBytes)
	for offset := 0; offset < len(payload); offset += len(page) {
		end := offset + len(page)
		if end > len(payload) {
			end = len(payload)
		}
		// 每块按块序号整体异或：否则整份正文就是同一 4KiB 的简单重复，
		// 与「每个键一件独立制品」的形态不符（也容易被按块去重的实现提前压掉）。
		mix := byte(offset/len(page)*37 + 11)
		for i := offset; i < end; i++ {
			payload[i] = page[i-offset] ^ mix
		}
	}
	return payload
}

// stubPage 返回路径对应的 4KiB 基础块：seeded sha256 流，块内第 n 个摘要以块序号为前缀重算。
// 同样的路径恒得同样的字节序列；不同路径的种子不同，基础块不同。
func stubPage(path string) []byte {
	page := make([]byte, stubPageBytes)
	seed := sha256.Sum256([]byte(path))
	var counter [8]byte
	for offset := 0; offset < len(page); offset += sha256.Size {
		binary.BigEndian.PutUint64(counter[:], uint64(offset/sha256.Size))
		hasher := sha256.New()
		_, _ = hasher.Write(seed[:])
		_, _ = hasher.Write(counter[:])
		copy(page[offset:], hasher.Sum(nil))
	}
	return page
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
	// PayloadBytes 是每次回源的正文大小（所有路径同长；正文内容逐路径派生、各不相同）。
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
		PayloadBytes: s.payloadBytes,
	}
}
