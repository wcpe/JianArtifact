package main

import (
	"runtime"
	"sync"
	"time"
)

// statsResponse 是自检端点 /__loadharness/stats 的响应体：桩上游命中数、进程运行时读数
// 与本次运行的元信息。压测报告的环境与证据字段（Go 版本、GOMAXPROCS、回源次数、峰值内存）
// 都取自这里。
type statsResponse struct {
	// Harness 是 harness 版本标识。
	Harness string `json:"harness"`
	// RunID 是本次运行的随机标识：单飞等场景用它构造「从未被拉取过」的新键。
	RunID string `json:"runId"`
	// StartedAt 是进程启动时刻（RFC3339，UTC）。
	StartedAt string `json:"startedAt"`
	// UptimeSeconds 是已运行秒数。
	UptimeSeconds float64 `json:"uptimeSeconds"`
	// GoVersion 是构建本进程的 Go 版本。
	GoVersion string `json:"goVersion"`
	// Build 是构建来源标识（-ldflags 注入的 git commit / 分支 / dirty）。
	Build buildInfo `json:"build"`
	// GOMAXPROCS 是 Go 调度器可用的逻辑处理器数（并发度的环境维度）。
	GOMAXPROCS int `json:"gomaxprocs"`
	// NumCPU 是机器报告的 CPU 核数。
	NumCPU int `json:"numCpu"`
	// Upstream 是桩上游命中计数。
	Upstream upstreamStats `json:"upstream"`
	// Memory 是进程内存与 GC 读数（含**自采样起点起**的峰值，非瞬时值；
	// 采样起点是播种后的一次显式 GC，播种期的分配不计入峰值）。
	Memory memoryStats `json:"memory"`
	// Seed 是播种摘要。
	Seed seedInfo `json:"seed"`
}

// memoryStats 是进程内存与 GC 读数。
type memoryStats struct {
	// HeapAllocBytes 是当前堆分配字节数（runtime.ReadMemStats 的 HeapAlloc）。
	HeapAllocBytes uint64 `json:"heapAllocBytes"`
	// HeapInuseBytes 是正在使用的堆区字节数。
	HeapInuseBytes uint64 `json:"heapInuseBytes"`
	// SysBytes 是向操作系统申请的总字节数。
	SysBytes uint64 `json:"sysBytes"`
	// TotalAllocBytes 是累计分配字节数（只增不减，可看出分配压力）。
	TotalAllocBytes uint64 `json:"totalAllocBytes"`
	// GCCount 是累计 GC 次数。
	GCCount uint32 `json:"gcCount"`
	// Goroutines 是当前 goroutine 数量。
	Goroutines int `json:"goroutines"`
	// BaseHeapAllocBytes 是采样起点（播种后一次 GC 之后）的堆占用基线：
	// 报告用「峰值 - 基线」度量负载自身带来的内存增长，避开播种期的一次性分配。
	BaseHeapAllocBytes uint64 `json:"baseHeapAllocBytes"`
	// PeakHeapAllocBytes 是**自采样起点（播种后一次显式 GC）以来** HeapAlloc 的峰值。
	// 峰值必须由进程自己采样：外部经 /metrics 抓到的只是离散瞬时值，
	// 大文件场景的峰值极易落在两次抓取之间而被漏掉。
	PeakHeapAllocBytes uint64 `json:"peakHeapAllocBytes"`
	// PeakHeapInuseBytes 是自采样起点以来 HeapInuse 的峰值。
	PeakHeapInuseBytes uint64 `json:"peakHeapInuseBytes"`
	// PeakSysBytes 是自采样起点以来 Sys 的峰值。
	PeakSysBytes uint64 `json:"peakSysBytes"`
}

// harnessStats 汇总自检端点的取数来源。
type harnessStats struct {
	runID     string
	startedAt time.Time
	goVersion string
	stub      *stubUpstream
	sampler   *memorySampler
	seed      seedInfo
}

// snapshot 生成一份自检快照。
func (h *harnessStats) snapshot(now time.Time) statsResponse {
	read := runtime.MemStats{}
	runtime.ReadMemStats(&read)
	peak := h.sampler.currentPeaks()
	return statsResponse{
		Harness:       harnessVersion,
		RunID:         h.runID,
		StartedAt:     h.startedAt.Format(time.RFC3339),
		UptimeSeconds: now.UTC().Sub(h.startedAt).Seconds(),
		GoVersion:     h.goVersion,
		Build:         currentBuildInfo(),
		GOMAXPROCS:    runtime.GOMAXPROCS(0),
		NumCPU:        runtime.NumCPU(),
		Upstream:      h.stub.snapshot(),
		Memory: memoryStats{
			HeapAllocBytes:     read.HeapAlloc,
			HeapInuseBytes:     read.HeapInuse,
			SysBytes:           read.Sys,
			TotalAllocBytes:    read.TotalAlloc,
			GCCount:            read.NumGC,
			Goroutines:         runtime.NumGoroutine(),
			BaseHeapAllocBytes: peak.baseHeapAlloc,
			PeakHeapAllocBytes: peak.heapAlloc,
			PeakHeapInuseBytes: peak.heapInuse,
			PeakSysBytes:       peak.sys,
		},
		Seed: h.seed,
	}
}

// memoryPeaks 是一组内存读数（既作采样基线，也作峰值）。
type memoryPeaks struct {
	baseHeapAlloc uint64
	heapAlloc     uint64
	heapInuse     uint64
	sys           uint64
}

// readMemory 读取一次运行时内存读数。
func readMemory() memoryPeaks {
	read := runtime.MemStats{}
	runtime.ReadMemStats(&read)
	return memoryPeaks{heapAlloc: read.HeapAlloc, heapInuse: read.HeapInuse, sys: read.Sys}
}

// memorySampler 周期读取运行时内存并记录峰值。
//
// 采样间隔取 200ms：runtime.ReadMemStats 会短暂 STW，间隔过密会给被测延迟引入可观测扰动，
// 过疏则可能漏掉大文件传输的峰值——200ms 与 64MiB 级传输的时长相比足够密。
// 采样只读进程内数据，不查库、不访问网络。
type memorySampler struct {
	mu     sync.Mutex
	base   memoryPeaks
	peaks  memoryPeaks
	stopCh chan struct{}
	doneCh chan struct{}
}

// startMemorySampler 启动后台采样，返回可直接读取峰值的采样器。
// 构造时立即取一次读数作为基线，此后按固定间隔推进峰值：**峰值与基线的统计起点都是这一刻**，
// 播种期（含口令哈希的硬化分配）的读数不在其中。
func startMemorySampler() *memorySampler {
	base := readMemory()
	base.baseHeapAlloc = base.heapAlloc
	s := &memorySampler{base: base, peaks: base, stopCh: make(chan struct{}), doneCh: make(chan struct{})}
	go s.loop()
	return s
}

// loop 按固定间隔采样直至 stop。
func (s *memorySampler) loop() {
	defer close(s.doneCh)
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			s.sample()
		}
	}
}

// sample 读取一次运行时内存并推进峰值。
func (s *memorySampler) sample() {
	read := readMemory()
	s.mu.Lock()
	defer s.mu.Unlock()
	if read.heapAlloc > s.peaks.heapAlloc {
		s.peaks.heapAlloc = read.heapAlloc
	}
	if read.heapInuse > s.peaks.heapInuse {
		s.peaks.heapInuse = read.heapInuse
	}
	if read.sys > s.peaks.sys {
		s.peaks.sys = read.sys
	}
}

// currentPeaks 返回当前峰值读数（含采样基线）。
func (s *memorySampler) currentPeaks() memoryPeaks {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peaks
}

// stop 停止采样并等待后台 goroutine 退出。
func (s *memorySampler) stop() {
	close(s.stopCh)
	<-s.doneCh
}

// goVersion 返回构建本进程的 Go 版本（报告的环境维度之一）。
func goVersion() string { return runtime.Version() }
