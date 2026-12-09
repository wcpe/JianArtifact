package domain

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// MihomoStatsReader 是采样器对上游管理器的依赖面（便于测试替身）。
// 只声明实际用到的方法，避免把整个 MihomoManager 的接口拖进来。
type MihomoStatsReader interface {
	// Stats 返回该代理当前实例的累计指标。Available=false 表示无运行实例，
	// 此时不应产生采样（否则会给「没在跑」的代理刷出零值桶）。
	Stats(ctx context.Context, proxyID int64) (MihomoStatsView, bool)
}

// MihomoStatsView 是采样器视角的指标快照（与 upstream 包的 MihomoStats 同形，
// 单独定义是为了让 domain 不依赖 upstream 的细节类型）。
type MihomoStatsView struct {
	Available bool
	// Reason 在 Available 为 false 时说明具体原因（无运行实例 / 未开启管理 API / 实例已退出）。
	// 必须透传：上游已经区分了这三种情况，在视图层丢掉就会让端点只能回一句笼统的
	// 「没有运行中的实例」，把「管理 API 没开」误报成「实例没起」——排查方向完全不同。
	Reason        string
	UploadBytes   int64
	DownloadBytes int64
	// ActiveConnections 是当前活跃连接数，透传给观测端点。
	// 采样本体不关心它（增量只算字节），但同一个 Stats 调用已把它取回来了，
	// 在视图里丢掉会让端点永远返回 0——那是「有字段但没值」的假数据。
	ActiveConnections int
	// Generation 是实例启动代际号：与上次采样不一致即「换了进程」，
	// 必须重建基线而不是对两个进程的累计值做减法（审查回归）。
	Generation int64
}

// MihomoTrafficSampler 周期读取受管 mihomo 的累计流量，把**增量**写入分钟桶。
//
// 为什么需要它：mihomo 的 /connections 只给自进程启动以来的累计值，
// 进程重启就归零，且没有时间维度。本采样器把累计值的差按分钟落盘，
// 形成可回看的趋势（详见 migrations/0078 的注释）。
//
// 重启处理：累计值变小说明进程重启过（或换了实例）。此时**该次增量为 0**，
// 并把基线更新为新值——不能把「负数」入账，也不能把新累计值当增量（那会把
// 历史流量重复计一次）。
type MihomoTrafficSampler struct {
	reader  MihomoStatsReader
	repo    *repository.MihomoTrafficRepo
	proxyID func(ctx context.Context) []int64 // 返回需要采样的代理 ID（仅 kind=mihomo）

	interval time.Duration
	now      func() time.Time

	mu      sync.Mutex
	lastUp  map[int64]int64
	lastDn  map[int64]int64
	lastGen map[int64]int64
	pending map[int64]*pendingTraffic // 当前分钟桶的中间态，按代理
	// queue 是跨分钟切桶时暂存的已完成桶，等下一次 flush 一并落盘。
	// 用切片而非 map：同一代理可能同时有多个桶待落盘（采样间隔跨了分钟边界）。
	queue []repository.MihomoTrafficBucket

	// startOnce/started 用于「启动防重」：注释里早就写了要防重，但此前只有 stopOnce，
	// 两次 Start 会起两个循环、二者都 close(doneCh) 从而 panic。用 Once + 标志位，
	// 既保证只起一个循环，也让 Stop 能判断「从未启动」的情况。
	startOnce sync.Once
	started   atomic.Bool
	stopOnce  sync.Once
	stopCh    chan struct{}
	doneCh    chan struct{}
}

// pendingTraffic 是采样桶的中间态。
type pendingTraffic struct {
	bucketStart int64
	upload      int64
	download    int64
	samples     int64
}

// mihomoTrafficFlushInterval 是落盘间隔：采样可以频繁（拿数据便宜），
// 但没必要每次都写库——与上游健康历史同样的「进程内合并 + 周期刷盘」策略。
const mihomoTrafficFlushInterval = 15 * time.Second

// NewMihomoTrafficSampler 构造采样器。interval 为采样间隔（通常 20-30 秒）。
func NewMihomoTrafficSampler(reader MihomoStatsReader, repo *repository.MihomoTrafficRepo,
	proxyID func(ctx context.Context) []int64, interval time.Duration) *MihomoTrafficSampler {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	return &MihomoTrafficSampler{
		reader:   reader,
		repo:     repo,
		proxyID:  proxyID,
		interval: interval,
		now:      time.Now,
		lastUp:   make(map[int64]int64),
		lastDn:   make(map[int64]int64),
		lastGen:  make(map[int64]int64),
		pending:  make(map[int64]*pendingTraffic),
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
}

// Start 启动后台采样循环。重复调用无效（stopOnce 只保证停一次，但启动也要防重）。
func (s *MihomoTrafficSampler) Start(parent context.Context) {
	if s == nil {
		return
	}
	s.startOnce.Do(func() {
		s.started.Store(true)
		go func() {
			defer close(s.doneCh)
			tick := time.NewTicker(s.interval)
			defer tick.Stop()
			flush := time.NewTicker(mihomoTrafficFlushInterval)
			defer flush.Stop()
			for {
				select {
				case <-parent.Done():
					s.flushOnce()
					return
				case <-s.stopCh:
					s.flushOnce()
					return
				case <-tick.C:
					s.sampleOnce(parent)
				case <-flush.C:
					s.flushOnce()
				}
			}
		}()
	})
}

// Stop 通知循环退出并等待其收尾（含最后一次刷盘）。
//
// 关机顺序要求：必须在数据库 Close **之前**调用，否则最后一次 flushOnce 会与
// db.Close() 竞速——输了就丢掉内存里最后一个桶（最后 ≤15 秒流量），并打一条
// 「落盘失败」的假故障日志。
func (s *MihomoTrafficSampler) Stop() {
	if s == nil {
		return
	}
	// 从未启动就没有 goroutine 会 close(doneCh)，此时等待会永久阻塞。
	if !s.started.Load() {
		return
	}
	s.stopOnce.Do(func() { close(s.stopCh) })
	<-s.doneCh
}

// sampledSnapshot 是一次采样在锁外取得的快照。
type sampledSnapshot struct {
	id    int64
	stats MihomoStatsView
}

// sampleOnce 对所有在跑的 mihomo 代理取一次累计值并折算增量。
//
// 为什么分两段（先锁外取数、再锁内折算）：reader.Stats 会打 mihomo 管理 API，
// 是网络调用且逐个串行（单个最长 3 秒超时）。若持锁做这件事，flushOnce 与 Stop
// 都要跟着等，N 个代理时持锁时间可达 N×3s，既违反「高开销 IO 一律在锁外」的约定，
// 也会把关停时的最后一次刷盘拖到与 db.Close() 竞速。
func (s *MihomoTrafficSampler) sampleOnce(ctx context.Context) {
	ids := s.proxyID(ctx)
	if len(ids) == 0 {
		return
	}

	// 第一段：锁外取数。取不到（没在跑）的直接跳过——给没在跑的代理刷零值桶，
	// 会让趋势图出现「一直在跑但没流量」的假象，与「没运行」无法区分。
	snapshots := make([]sampledSnapshot, 0, len(ids))
	for _, id := range ids {
		st, ok := s.reader.Stats(ctx, id)
		if !ok || !st.Available {
			continue
		}
		snapshots = append(snapshots, sampledSnapshot{id: id, stats: st})
	}
	if len(snapshots) == 0 {
		return
	}

	// 第二段：锁内只做纯内存的增量折算与入桶。
	bucket := s.now().Unix() / 60 * 60
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sn := range snapshots {
		id := sn.id
		st := sn.stats
		prevUp, hasPrev := s.lastUp[id]
		prevDn := s.lastDn[id]
		// 代际不一致 = 实例换过进程（配置变更重启/进程崩溃重拉）。两个进程的累计值
		// 没有可比性：按首次见到处理只建基线——否则新实例累计值一旦超过旧实例
		// 终止值，负差值钳零的防护就失效，差额会被当成正增量永久入账（审查回归）。
		if hasPrev && s.lastGen[id] != st.Generation {
			hasPrev = false
		}

		var dUp, dDn int64
		if hasPrev {
			dUp = st.UploadBytes - prevUp
			dDn = st.DownloadBytes - prevDn
			// 负差值 = 进程重启（累计值归零后重新累加）。该间隔的增量无法得知，
			// 记 0；然后以新值为基线，下一轮正常累计。
			if dUp < 0 {
				dUp = 0
			}
			if dDn < 0 {
				dDn = 0
			}
		}
		// 首次见到该代理：只建基线，不把「自启动以来的全部流量」一次性记进当前分钟，
		// 否则第一个桶会出现一根毫无意义的巨柱。
		s.lastUp[id] = st.UploadBytes
		s.lastDn[id] = st.DownloadBytes
		s.lastGen[id] = st.Generation
		if !hasPrev {
			continue
		}

		p, ok := s.pending[id]
		if !ok || p.bucketStart != bucket {
			// 跨分钟：把上一桶先推进待落盘队列（下一轮 flush 落库）。
			if ok {
				s.enqueueLocked(id, p)
			}
			p = &pendingTraffic{bucketStart: bucket}
			s.pending[id] = p
		}
		p.upload += dUp
		p.download += dDn
		p.samples++
	}
}

// queued 是待落盘但尚未进 pending map 的桶（跨分钟时暂存）。
// 单独放一个切片而不是 map，因为同一个代理可能有多个不同桶同时待落盘。
func (s *MihomoTrafficSampler) enqueueLocked(id int64, p *pendingTraffic) {
	if p == nil || (p.upload == 0 && p.download == 0) {
		return
	}
	s.queue = append(s.queue, repository.MihomoTrafficBucket{
		BucketStart:     p.bucketStart,
		OutboundProxyID: id,
		UploadBytes:     p.upload,
		DownloadBytes:   p.download,
		Samples:         p.samples,
	})
}

// flushOnce 把当前累积的增量与队列一起落盘。
//
// 不接收 ctx：写库没有可用的取消/超时来源（AddTraffic 也不接 ctx），
// 此前的 ctx 参数声明了却从未使用，容易让人误以为这里支持取消。
func (s *MihomoTrafficSampler) flushOnce() {
	s.mu.Lock()
	buckets := s.queue
	s.queue = nil
	for id, p := range s.pending {
		if p.upload == 0 && p.download == 0 {
			continue
		}
		buckets = append(buckets, repository.MihomoTrafficBucket{
			BucketStart:     p.bucketStart,
			OutboundProxyID: id,
			UploadBytes:     p.upload,
			DownloadBytes:   p.download,
			Samples:         p.samples,
		})
	}
	s.pending = make(map[int64]*pendingTraffic)
	s.mu.Unlock()

	if len(buckets) == 0 {
		return
	}
	if err := s.repo.AddTraffic(buckets); err != nil {
		// 落盘失败只记日志：这是观测数据，丢一个桶不该影响业务；
		// 但必须留痕，否则「趋势图有空洞」会无从解释。
		log.Printf("mihomo 流量采样落盘失败（%d 个桶）：%v", len(buckets), err)
	}
}
