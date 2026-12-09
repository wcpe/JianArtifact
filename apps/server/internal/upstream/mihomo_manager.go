package upstream

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrMihomoNotInstalled 表示宿主机未找到可用的 mihomo / clash-meta 可执行文件。
var ErrMihomoNotInstalled = errors.New("upstream: 未检测到 mihomo 可执行文件，请安装 mihomo 或设置 JIAN_MIHOMO_BIN")

// MihomoCapabilities 描述当前宿主机上受管 mihomo 运行时的可用状态。
type MihomoCapabilities struct {
	Available  bool
	BinaryPath string
	Version    string
}

type managedMihomo struct {
	configHash string
	// generation 是本实例的启动代际号（管理器级单调递增）：流量采样据它识别
	// 「累计值来自另一个进程」——没有它，新实例累计值超过旧实例时会被当成正增量混记。
	generation int64
	port       int
	workDir    string
	cmd        *exec.Cmd
	done       chan struct{}
	stderr     *tailBuffer
	transport  *http.Transport

	// apiPort / apiSecret 是同一进程上 external-controller 的监听端口与 secret，
	// 仅供本进程查流量与连接数（见 mihomo_api.go）。它为 0 表示本次启动没有开启
	// 管理 API（例如显式关闭），此时所有统计调用直接返回「不可用」而不是报错。
	apiPort   int
	apiSecret string
}

// mihomoStderrTailBytes 是保留的子进程 stderr 尾部字节数。
//
// 必须限长：os/exec 会为 Stderr 起一个拷贝 goroutine 并在**整个子进程生命周期内**
// 持续写入，用 bytes.Buffer 时一个反复告警/崩溃重启的 mihomo 可以让它无限增长直到 OOM。
// 只保留尾部是因为启动失败的诊断信息（解析错误、端口占用）总在最后几行。
const mihomoStderrTailBytes = 4096

// instExited 报告子进程是否已退出（done 只由等待 goroutine 关闭一次）。
func instExited(inst *managedMihomo) bool {
	if inst == nil {
		return true
	}
	select {
	case <-inst.done:
		return true
	default:
		return false
	}
}

// mihomoStartupBackoffBase / Max 控制「启动失败后的冷却窗口」。
//
// 没有退避时，一个必然秒退的坏节点（口令错、协议不支持、证书问题）会让**每个回源请求**
// 都 fork 一次进程：分配端口 → 写含密钥的配置 → Start → 等最多 5s。这既是资源浪费，
// 也会把单节点故障放大成整站尾延迟。退避期内直接快速失败，让调用方按普通上游不可用处理。
const (
	mihomoStartupBackoffBase = time.Second
	mihomoStartupBackoffMax  = 60 * time.Second
)

// tailBuffer 是带锁、限长的字节缓冲：并发写入只保留最后 max 字节，读取安全。
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newTailBuffer(max int) *tailBuffer {
	return &tailBuffer{max: max}
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		// 从尾部保留，避免无限增长；拷贝一份防止底层数组一直持有旧数据。
		trimmed := make([]byte, t.max)
		copy(trimmed, t.buf[len(t.buf)-t.max:])
		t.buf = trimmed
	}
	return len(p), nil
}

// String 返回当前尾部内容（并发安全）。
func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// MihomoManager 负责按需拉起、健康托管与销毁本地受管 mihomo 子进程。
//
// 进程隔离设计：
//   - 每个启用的 Mihomo 代理节点独立生成最小化配置并绑定 127.0.0.1:<随机空闲端口> + 随机认证口令；
//   - 不将 GPL-3.0 的 mihomo 源码静态链接进 MIT 许可的 JianArtifact 单二进制；
//   - 代理配置变更或进程退出时自动终止旧子进程并清除含密钥的临时配置文件。
type MihomoManager struct {
	mu            sync.Mutex
	configuredBin string
	// binProvider 非 nil 时优先于 configuredBin 现读路径，用于「设置里改了就生效」
	// 而不必重启进程。它返回空串表示未配置，回落到 configuredBin 与默认探测。
	// 用回调而不是每次重建 MihomoManager：管理器持有 instances / backoff / startSem，
	// 重建会丢掉全部运行态并让在跑的代理无法再被回收。
	binProvider func() string
	dataDir     string
	instances   map[int64]*managedMihomo
	// backoff 记录每个代理 ID 的启动失败冷却状态（见 mihomoStartupBackoffBase）。
	backoff map[int64]*mihomoBackoff
	// startSem 按代理 ID 提供启动互斥：启动含进程派生与最长 5s 端口等待，
	// 必须按代理分锁而不是全局一把——全局锁会让 N 个代理首次回源时串行等待 5N 秒，
	// 可能超过回源超时（#12）。
	// 用容量 1 的 channel 而非 sync.Mutex，是为了让等锁也能被 ctx 取消：
	// Mutex.Lock 不感知 ctx，排队的请求在客户端已放弃后仍会继续等下去。
	startSem map[int64]chan struct{}
	// capCached / capAt 缓存二进制能力探测结果（见 mihomoCapabilityTTL）。
	// capGen 是失效代际号：探测在锁外进行，回写前比对它，避免把「按旧路径
	// 探测到的结果」在 InvalidateCapabilities 之后又写回缓存。
	capMu     sync.Mutex
	capCached *MihomoCapabilities
	capAt     time.Time
	capGen    uint64
	// instanceGen 是实例代际号分配器（原子，单调递增，不回绕——进程生命周期内启动次数有限）。
	instanceGen atomic.Int64
}

// startSemFor 返回某个代理 ID 的启动信号量（惰性创建，容量 1）。
func (m *MihomoManager) startSemFor(proxyID int64) chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.startSem == nil {
		m.startSem = make(map[int64]chan struct{})
	}
	sem, ok := m.startSem[proxyID]
	if !ok {
		sem = make(chan struct{}, 1)
		m.startSem[proxyID] = sem
	}
	return sem
}

// acquireStartSem 获取某代理的启动权，等锁期间可被 ctx 取消。
// 成功时返回 true（调用方负责 release），ctx 先结束时返回 false 与其错误。
func (m *MihomoManager) acquireStartSem(ctx context.Context, proxyID int64) (func(), error) {
	sem := m.startSemFor(proxyID)
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type mihomoBackoff struct {
	failures int
	until    time.Time
}

// NewMihomoManager 构造 Mihomo 子进程管理器。
func NewMihomoManager(configuredBin, dataDir string) *MihomoManager {
	return &MihomoManager{
		configuredBin: strings.TrimSpace(configuredBin),
		dataDir:       strings.TrimSpace(dataDir),
		instances:     make(map[int64]*managedMihomo),
		backoff:       make(map[int64]*mihomoBackoff),
	}
}

// mihomoCapabilityTTL 是二进制能力探测结果的缓存时长。
//
// 探测要 resolveBinary（os.Stat / exec.LookPath）再 fork 一个 `mihomo -v` 子进程（3s 超时），
// 而它挂在设置页的代理列表端点上——每次打开设置页都同步 fork 一次子进程，最坏阻塞数秒。
// 二进制在运行期几乎不会变，短 TTL 缓存既消除开销，又能让运维装好 mihomo 后短暂等待即可见。
const mihomoCapabilityTTL = 30 * time.Second

// Capabilities 探测本机可用的 mihomo 二进制与版本信息（带短 TTL 缓存）。
//
// 代际号（capGen）解决一个具体的覆盖问题：探测在锁外进行（要 fork 子进程，
// 绝不能持锁），若期间有人保存了新的二进制路径并调用 InvalidateCapabilities，
// 探测回来时会**无条件**把「按旧路径得到的结果」写回缓存——界面于是继续显示
// 旧路径的探测结果，正是 InvalidateCapabilities 想消除的症状。
// 因此：探测前取号，回写前比对，号变了就丢弃本次结果（下一次调用会重新探测）。
func (m *MihomoManager) Capabilities(ctx context.Context) MihomoCapabilities {
	m.capMu.Lock()
	if m.capCached != nil && time.Since(m.capAt) < mihomoCapabilityTTL {
		caps := *m.capCached
		m.capMu.Unlock()
		return caps
	}
	gen := m.capGen
	m.capMu.Unlock()

	caps := m.probeCapabilities(ctx)
	m.capMu.Lock()
	if m.capGen == gen {
		m.capCached = &caps
		m.capAt = time.Now()
	}
	m.capMu.Unlock()
	return caps
}

// probeCapabilities 实际执行探测（不做缓存）。
func (m *MihomoManager) probeCapabilities(ctx context.Context) MihomoCapabilities {
	bin, err := m.resolveBinary()
	if err != nil {
		return MihomoCapabilities{Available: false}
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	// 与环境变量策略保持一致：探测同样是派生第三方二进制，
	// 不能让它继承 JIAN_JWT_SECRET / JIAN_OUTBOUND_PROXY_KEY / JIAN_UPSTREAM_CREDENTIAL_*
	// 等本进程密钥（可经 /proc/<pid>/environ 或核心转储带出）。
	// 探测本身不读节点配置，工作目录用系统临时目录即可。
	cmd := exec.CommandContext(probeCtx, bin, "-v")
	cmd.Env = minimalMihomoEnv(os.TempDir())
	out, err := cmd.CombinedOutput()
	if err != nil {
		// 找到文件不等于能跑：架构不符、缺动态库、无执行位都会在这一步失败。
		// 此时若仍报 Available=true，前端会把「可用」显示给运维，而实际每次回源都会失败。
		return MihomoCapabilities{Available: false, BinaryPath: bin}
	}
	version := ""
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) > 0 {
		version = strings.TrimSpace(lines[0])
	}
	return MihomoCapabilities{
		Available:  true,
		BinaryPath: bin,
		Version:    version,
	}
}

// SetBinProvider 注入运行期二进制路径读取器（设置项）。
// 传 nil 恢复为只用构造时的 configuredBin。调用会清空能力缓存，
// 使「刚在设置里改了路径」下一次探测即生效（否则要等 mihomoCapabilityTTL 过期）。
func (m *MihomoManager) SetBinProvider(provider func() string) {
	m.mu.Lock()
	m.binProvider = provider
	m.mu.Unlock()
	// 能力缓存由 capMu 保护，必须用那把锁清；混用 m.mu 属数据竞态。
	m.InvalidateCapabilities()
}

// InvalidateCapabilities 丢弃已缓存的能力探测结果，使下一次 Capabilities 真正重探。
//
// 由设置写入侧在 mihomo 路径**实际变更后**调用。没有它，路径读取器虽然已是动态值，
// 30s 缓存窗口内仍会把旧路径的探测结果（版本/可用状态）交给界面，看起来像没保存成功。
func (m *MihomoManager) InvalidateCapabilities() {
	m.capMu.Lock()
	m.capCached = nil
	m.capAt = time.Time{}
	// 递增代际号：若有探测正在锁外进行，它回来时会发现号变了而放弃回写，
	// 否则它会用旧路径的探测结果把刚清掉的缓存又填回去。
	m.capGen++
	m.capMu.Unlock()
}

// effectiveConfiguredBin 返回当前应使用的显式路径（可能为空，表示走默认探测）。
//
// binProvider 由 SetBinProvider 在 m.mu 下写入，因此这里必须同样在 m.mu 下读取：
// 目前它只在装配期写一次，但运行期重设与探测并发时无锁读就是数据竞态
// （-race 会直接报）。读取后必须**先释放锁再调用 provider**——provider 内部会查库，
// 持锁执行数据库 IO 是明确的禁忌。
func (m *MihomoManager) effectiveConfiguredBin() string {
	m.mu.Lock()
	provider := m.binProvider
	m.mu.Unlock()
	if provider != nil {
		if v := strings.TrimSpace(provider()); v != "" {
			return v
		}
	}
	return m.configuredBin
}

func (m *MihomoManager) resolveBinary() (string, error) {
	configured := m.effectiveConfiguredBin()
	if configured != "" {
		if st, err := os.Stat(configured); err == nil && !st.IsDir() {
			return configured, nil
		}
		if resolved, err := exec.LookPath(configured); err == nil {
			return resolved, nil
		}
		return "", ErrMihomoNotInstalled
	}
	candidates := []string{}
	if m.dataDir != "" {
		names := []string{"mihomo", "clash-meta"}
		if runtime.GOOS == "windows" {
			names = []string{"mihomo.exe", "clash-meta.exe"}
		}
		for _, n := range names {
			candidates = append(candidates, filepath.Join(m.dataDir, "bin", n))
		}
	}
	for _, p := range candidates {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
	}
	for _, name := range []string{"mihomo", "clash-meta"} {
		if resolved, err := exec.LookPath(name); err == nil {
			return resolved, nil
		}
	}
	return "", ErrMihomoNotInstalled
}

// TransportFor 返回 proxyID 对应的受管 mihomo 本地 SOCKS5 传输层；
// 若尚未启动、子进程已退出或 configHash 发生变更，则自动重启并等待本地端口就绪。
//
// 锁边界：mu 只保护 instances / backoff 两个 map 的读写，**进程派生与端口等待都在锁外**
// （startMu 按代理串行化同一代理的并发启动）。把启动放在 mu 里会让任一代理首次使用或
// 崩溃重启期间，所有其它代理的回源一起阻塞最长 7s，形成整站尾延迟。
func (m *MihomoManager) TransportFor(ctx context.Context, proxyID int64, configHash string, node map[string]any) (*http.Transport, error) {
	// 快路径：已就绪且配置未变，直接复用（只在 mu 内做一次 map 查找）。
	if tr, ok, stale := m.reuseTransport(proxyID, configHash); ok {
		return tr, nil
	} else if stale != nil {
		m.stopInstance(stale)
	}
	if err := m.checkBackoff(proxyID); err != nil {
		return nil, err
	}

	// 同一代理的启动串行化：按 proxyID 分锁，不同代理互不阻塞（#12）。
	// 等锁感知 ctx：冷启动含进程派生与最长 5s 端口等待，排队的请求若不能在自身
	// 超时/取消时退出，就会在客户端已放弃之后继续占着 goroutine 与连接。
	release, err := m.acquireStartSem(ctx, proxyID)
	if err != nil {
		return nil, err
	}
	defer release()

	// 二次检查：等锁期间可能已被别的请求启动完成（或配置又被改回去）。
	if tr, ok, stale := m.reuseTransport(proxyID, configHash); ok {
		return tr, nil
	} else if stale != nil {
		m.stopInstance(stale)
	}
	if err := m.checkBackoff(proxyID); err != nil {
		return nil, err
	}

	tr, err := m.start(ctx, proxyID, configHash, node)
	if err != nil {
		m.recordStartupFailure(proxyID)
		return nil, err
	}
	m.clearBackoff(proxyID)
	return tr, nil
}

// reuseTransport 在实例已就绪且配置未变时返回其传输层；否则摘除过期实例。
//
// 返回的 stale 由调用方在**解锁后**停止：清理含 Kill + 最长 2s 等待 + RemoveAll，
// 在 m.mu 内执行会阻塞所有代理的快路径（#13）。
func (m *MihomoManager) reuseTransport(proxyID int64, configHash string) (*http.Transport, bool, *managedMihomo) {
	m.mu.Lock()
	existing, ok := m.instances[proxyID]
	if !ok {
		m.mu.Unlock()
		return nil, false, nil
	}
	select {
	case <-existing.done:
		// 子进程已异常退出：摘除后由调用方重建。
		delete(m.instances, proxyID)
		m.mu.Unlock()
		return nil, false, existing
	default:
		if existing.configHash == configHash {
			m.mu.Unlock()
			return existing.transport, true, nil
		}
		delete(m.instances, proxyID)
		m.mu.Unlock()
		return nil, false, existing
	}
}

// checkBackoff 在冷却窗口内快速失败，避免坏节点让每个请求都 fork 一次进程。
func (m *MihomoManager) checkBackoff(proxyID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.backoff[proxyID]
	if !ok || b.failures == 0 {
		return nil
	}
	if time.Now().Before(b.until) {
		return fmt.Errorf("%w: mihomo 启动连续失败 %d 次，冷却中", ErrProxyUnavailable, b.failures)
	}
	return nil
}

func (m *MihomoManager) recordStartupFailure(proxyID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.backoff[proxyID]
	if !ok {
		b = &mihomoBackoff{}
		m.backoff[proxyID] = b
	}
	b.failures++
	wait := mihomoStartupBackoffBase
	for i := 1; i < b.failures && wait < mihomoStartupBackoffMax; i++ {
		wait *= 2
	}
	if wait > mihomoStartupBackoffMax {
		wait = mihomoStartupBackoffMax
	}
	b.until = time.Now().Add(wait)
}

func (m *MihomoManager) clearBackoff(proxyID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.backoff, proxyID)
}

// mihomoStartAttempts 是一次启动内允许的端口重试次数。
//
// 只针对「端口被别的进程抢占」这一类失败重试：pickFreeLoopbackPort 拿到端口后立即
// Close，到 mihomo 真正 bind 之间存在 TOCTOU 窗口。抢占者会让真实握手探测失败
// （见 socks5HandshakeProbe），此时换一个端口重来是唯一能自愈的做法。
// 取 3 次是因为连续三次都撞车已属异常，继续重试只会拉长启动路径。
const mihomoStartAttempts = 3

// start 实际派生 mihomo 子进程。调用方必须已持有 startMu（保证同一代理只有一个启动在跑）。
func (m *MihomoManager) start(ctx context.Context, proxyID int64, configHash string, node map[string]any) (*http.Transport, error) {
	bin, err := m.resolveBinary()
	if err != nil {
		return nil, err
	}
	var lastErr error
	for attempt := 1; attempt <= mihomoStartAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, err
		}
		tr, retryable, err := m.startOnce(ctx, bin, proxyID, configHash, node)
		if err == nil {
			return tr, nil
		}
		lastErr = err
		if !retryable {
			return nil, err
		}
	}
	return nil, lastErr
}

// startOnce 用一个新端口尝试启动一次。retryable 表示失败属于「端口被抢占」，
// 换端口重试有意义；其余失败（二进制缺失、配置非法、进程退出）重试也不会变好。
func (m *MihomoManager) startOnce(ctx context.Context, bin string, proxyID int64, configHash string, node map[string]any) (tr *http.Transport, retryable bool, err error) {
	port, err := pickFreeLoopbackPort()
	if err != nil {
		return nil, false, fmt.Errorf("upstream: 分配 Mihomo 本地端口失败：%w", err)
	}
	authUser := "jian"
	authPass, err := randomHexSecret(16)
	if err != nil {
		return nil, false, fmt.Errorf("upstream: 生成 Mihomo 本地认证口令失败：%w", err)
	}
	// 管理 API 端口与 secret：仅用于本进程读取流量/连接数。
	// secret 独立于 mixed-port 的认证口令——两者是不同机制，共用口令会让
	// 任一处泄露同时失守代理端口与管理接口。
	apiPort, err := pickFreeLoopbackPort()
	if err != nil {
		return nil, false, fmt.Errorf("upstream: 分配 Mihomo 管理 API 端口失败：%w", err)
	}
	apiSecret, err := randomHexSecret(24)
	if err != nil {
		return nil, false, fmt.Errorf("upstream: 生成 Mihomo 管理 API 口令失败：%w", err)
	}
	yamlBytes, err := RenderMihomoRuntimeYAML(node, port, authUser, authPass, apiPort, apiSecret)
	if err != nil {
		return nil, false, err
	}
	baseTmp := filepath.Join(os.TempDir(), "jianartifact-mihomo")
	if m.dataDir != "" {
		baseTmp = filepath.Join(m.dataDir, "tmp", "mihomo")
	}
	workDir := filepath.Join(baseTmp, fmt.Sprintf("proxy-%d", proxyID))
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return nil, false, fmt.Errorf("upstream: 创建 Mihomo 工作目录失败：%w", err)
	}
	cfgPath := filepath.Join(workDir, "config.yaml")
	if err := os.WriteFile(cfgPath, yamlBytes, 0o600); err != nil {
		return nil, false, fmt.Errorf("upstream: 写入 Mihomo 配置失败：%w", err)
	}

	stderr := newTailBuffer(mihomoStderrTailBytes)
	cmd := exec.Command(bin, "-d", workDir, "-f", cfgPath)
	cmd.Stderr = stderr
	cmd.Stdout = stderr
	// 最小化环境变量：默认继承 os.Environ() 会把 JIAN_JWT_SECRET、
	// JIAN_OUTBOUND_PROXY_KEY、JIAN_UPSTREAM_CREDENTIAL_* 等本进程密钥一并交给
	// 一个第三方（GPL）二进制。这里只给 mihomo 运行必需的几项。
	cmd.Env = minimalMihomoEnv(workDir)
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(workDir)
		return nil, false, fmt.Errorf("upstream: 启动 mihomo 进程失败：%w", err)
	}
	inst := &managedMihomo{
		configHash: configHash,
		generation: m.instanceGen.Add(1),
		port:       port,
		workDir:    workDir,
		cmd:        cmd,
		done:       make(chan struct{}),
		stderr:     stderr,
		apiPort:    apiPort,
		apiSecret:  apiSecret,
	}
	go func() {
		_ = cmd.Wait()
		close(inst.done)
	}()

	if err := waitPortReady(ctx, port, inst.done); err != nil {
		detail := sanitizeMihomoStderr(stderr.String())
		m.stopInstance(inst)
		if detail != "" {
			return nil, false, fmt.Errorf("upstream: mihomo 本地代理未能就绪（%s）：%w", detail, err)
		}
		return nil, false, fmt.Errorf("upstream: mihomo 本地代理未能就绪：%w", err)
	}

	// 端口探测只证明了「有人在监听」，没证明「监听者是我们刚派生的子进程」。
	// 补一次真实带认证的 SOCKS5 握手；失败即说明端口被抢，换端口重试（CU-3）。
	if err := socks5HandshakeProbe(ctx, port, authUser, authPass); err != nil {
		detail := sanitizeMihomoStderr(stderr.String())
		// 必须在 stopInstance 之前判定：停掉之后再问「是否已退出」永远为真。
		// 只在「子进程本来仍活着、却拒绝了我们自己的口令」时重试——那是端口被抢的特征。
		// 若子进程已经退出，说明是配置或启动错误，换端口重来只会把同一个错误再演三遍。
		aliveWhenProbed := !instExited(inst)
		m.stopInstance(inst)
		msg := fmt.Sprintf("upstream: 本地代理端口 %d 的监听者未通过认证（疑似被其它进程占用）：%v", port, err)
		if detail != "" {
			msg = fmt.Sprintf("%s（%s）", msg, detail)
		}
		return nil, aliveWhenProbed, errors.New(msg)
	}

	socksURL := (&url.URL{
		Scheme: "socks5h",
		User:   url.UserPassword(authUser, authPass),
		Host:   fmt.Sprintf("127.0.0.1:%d", port),
	}).String()
	tr, err = NewProxyTransport("socks5", socksURL)
	if err != nil {
		m.stopInstance(inst)
		return nil, false, err
	}
	inst.transport = tr
	// 锁内只做 map 替换并摘出旧实例，解锁后再停止它。
	// stopInstance 内含 Kill + 最长 2s 等待 + RemoveAll，持 m.mu 执行会让
	// 所有代理的 reuseTransport / checkBackoff 快路径一起阻塞（#13）。
	m.mu.Lock()
	old := m.instances[proxyID]
	m.instances[proxyID] = inst
	m.mu.Unlock()
	if old != nil {
		m.stopInstance(old)
	}
	return tr, false, nil
}

// minimalMihomoEnv 构造交给 mihomo 的最小环境变量集合。
//
// 刻意不透传 os.Environ()：本进程的密钥（JWT、出站代理主密钥、上游凭据）不该出现在
// 第三方子进程的环境里（子进程可被 /proc/<pid>/environ 读取，核心转储也会带出）。
// HOME/TMPDIR 指向本次工作目录，避免 mihomo 把缓存写到数据目录之外或复用他人状态。
func minimalMihomoEnv(workDir string) []string {
	env := []string{
		"HOME=" + workDir,
		"TMPDIR=" + workDir,
	}
	if path := os.Getenv("PATH"); path != "" {
		env = append(env, "PATH="+path)
	}
	if os.Getenv("SystemRoot") != "" {
		// Windows 下 Go 运行时与部分库依赖 SystemRoot。
		env = append(env, "SystemRoot="+os.Getenv("SystemRoot"))
	}
	return env
}

// sanitizeMihomoStderr 把子进程 stderr 压成单行诊断片段并裁短。
//
// 两个目的：① mihomo 的启动期解析错误常回显配置片段（如 proxies[0].password: ...），
// 这段文本最终会进入 API 响应，必须裁剪到固定长度且保留可读性；
// ② 去掉换行避免日志注入（攻击者可控的节点名会把伪造的日志行塞进服务端日志）。
// 凭据本身已经在 RenderMihomoRuntimeYAML 里以随机口令生成，不会出现管理员的原值，
// 但节点名等字段仍来自用户输入，仍按不可信处理。
func sanitizeMihomoStderr(raw string) string {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return ""
	}
	// 折叠所有换行与制表为单空格，并压掉连续空白。
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if len(cleaned) > 240 {
		cleaned = cleaned[:240]
	}
	return cleaned
}

// Invalidate 停止指定代理 ID 的受管 mihomo 子进程、删除其临时配置目录，并清空启动退避。
//
// 清退避是必需的：管理端修正节点配置后走的就是这条路（OutboundProxyService.Update →
// invalidateTransport → Invalidate）。若不清 backoff，刚修好的配置仍会在最长 60s 的
// 冷却窗口内被 checkBackoff 直接拒绝，看起来像「改了也没用」（#14）。
func (m *MihomoManager) Invalidate(proxyID int64) {
	if m == nil {
		return
	}
	inst := m.takeInstance(proxyID)
	m.clearBackoff(proxyID)
	m.stopInstance(inst)
}

// StopAllInstances 停止全部在跑的受管实例但不清退管理器本身：
// 二进制路径变更后调用——设置里换路径的语义是「下一次拉起按新路径」，
// 而在跑实例不退出就永远不会发生下一次拉起，路径改了等于没改。
// 停止后旧实例上的在途回源会中断（换二进制的固有你中断面，管理员显式动作），
// 下一次回源按新路径惰性拉起。退避计数保留：路径错误导致的连续失败不该被换路径动作洗白。
func (m *MihomoManager) StopAllInstances() {
	if m == nil {
		return
	}
	pending := m.sweepInstances()
	// 并发停止：钩子在设置写入的请求路径上同步执行，串行「每个最多等 2s」会把
	// 设置保存拖成 N×2s 直到请求超时。并发后最坏只等一个实例的退出窗口（OCR 回归）。
	m.stopInstancesConcurrently(pending, mihomoShutdownBudget)
}

// sweepInstances 锁内摘取全部实例并清空 map；调用方负责在解锁后停止它们。
func (m *MihomoManager) sweepInstances() []*managedMihomo {
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := make([]*managedMihomo, 0, len(m.instances))
	for id, inst := range m.instances {
		pending = append(pending, inst)
		delete(m.instances, id)
	}
	return pending
}

// Close 停止全部受管 mihomo 子进程并清理临时配置目录（优雅停机调用）。
func (m *MihomoManager) Close() {
	if m == nil {
		return
	}
	// 锁内只摘取全部实例并清空 map，解锁后再逐个停止：
	// 停机路径同样不能用「持锁 Kill + 等待 2s × N」把关停时间拖长（#13）。
	pending := m.sweepInstances()
	// 并发停止并加总超时：stopInstance 每个实例最多等 2s 子进程退出，
	// 串行停止在代理多时会把关停拖过编排器的 TimeoutStopSec——一旦被 SIGKILL，
	// 恰好留下本段要避免的孤儿 mihomo 与含明文配置的工作目录。
	// 整段回收因此必须有自己的预算，宁可放弃清理也要让关停走完。
	m.stopInstancesConcurrently(pending, mihomoShutdownBudget)
}

// stopInstancesConcurrently 并发停止一批实例，总耗时以 budget 为上限。
func (m *MihomoManager) stopInstancesConcurrently(pending []*managedMihomo, budget time.Duration) {
	if len(pending) == 0 {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		for _, inst := range pending {
			wg.Add(1)
			go func(inst *managedMihomo) {
				defer wg.Done()
				m.stopInstance(inst)
			}(inst)
		}
		wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(budget):
		log.Printf("mihomo 实例回收超出 %s 预算，仍有 %d 个实例未确认退出；下次启动会清扫其工作目录",
			budget, len(pending))
	}
}

// mihomoShutdownBudget 是停机回收所有受管实例的总预算。
// 取 8s：远小于常见编排器的 TimeoutStopSec，也小于关停序列里 HTTP 排空的 15s。
const mihomoShutdownBudget = 8 * time.Second

// takeInstance 在锁内摘除并返回指定代理的实例；不存在返回 nil。
func (m *MihomoManager) takeInstance(proxyID int64) *managedMihomo {
	m.mu.Lock()
	defer m.mu.Unlock()
	inst, ok := m.instances[proxyID]
	if !ok {
		return nil
	}
	delete(m.instances, proxyID)
	return inst
}

// currentInstance 在锁内取回指定代理当前运行的实例（不摘除），不存在返回 nil。
// 与 takeInstance 的区别：这是只读快照，用于查询统计等旁路读，
// 不做摘除——摘除意味着「这个实例归我了，用完要停」，而查统计不该改变生命周期。
func (m *MihomoManager) currentInstance(proxyID int64) *managedMihomo {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.instances[proxyID]
}

// CleanupStaleWorkDirs 删除上次运行遗留的 mihomo 工作目录（含明文节点配置）。
//
// 为什么需要：正常路径由 stopInstance 删除工作目录，但 SIGKILL、panic、断电，
// 以及旧版本在一键重启时不回收子进程，都会留下 config.yaml（0600，含 UUID/口令/公钥）。
// 这些文件不在 storage-cleanup 的扫描范围内，会一直累积。启动期扫描是安全的窗口：
// 此时本进程尚未启动任何子进程（serving 前调用），目录里的一切都不属于任何存活实例。
// 返回删除的目录数，便于启动日志说明。
func (m *MihomoManager) CleanupStaleWorkDirs() int {
	if m == nil {
		return 0
	}
	baseTmp := filepath.Join(os.TempDir(), "jianartifact-mihomo")
	if m.dataDir != "" {
		baseTmp = filepath.Join(m.dataDir, "tmp", "mihomo")
	}
	entries, err := os.ReadDir(baseTmp)
	if err != nil {
		return 0
	}
	removed := 0
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "proxy-") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(baseTmp, entry.Name())); err == nil {
			removed++
		}
	}
	return removed
}

// stopInstance 停止子进程并清理其工作目录。
// 会阻塞最长约 2s，**调用方必须已释放 mu**（见 Invalidate / Close / reuseTransport）。
// nil 安全：调用方常直接传入「可能不存在的旧实例」。
func (m *MihomoManager) stopInstance(inst *managedMihomo) {
	if inst == nil {
		return
	}
	if inst.transport != nil {
		inst.transport.CloseIdleConnections()
	}
	if inst.cmd != nil && inst.cmd.Process != nil {
		_ = inst.cmd.Process.Kill()
		select {
		case <-inst.done:
		case <-time.After(2 * time.Second):
		}
	}
	if inst.workDir != "" {
		_ = os.RemoveAll(inst.workDir)
	}
}

func pickFreeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = ln.Close() }()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || addr.Port <= 0 {
		return 0, errors.New("无法获取分配的本地端口")
	}
	return addr.Port, nil
}

func randomHexSecret(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func waitPortReady(ctx context.Context, port int, done <-chan struct{}) error {
	deadline := time.Now().Add(5 * time.Second)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			return errors.New("mihomo 进程提前退出")
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		conn, err := net.DialTimeout("tcp4", addr, 150*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		select {
		case <-done:
			return errors.New("mihomo 进程提前退出")
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return errors.New("等待本地监听端口超时")
}

// socks5HandshakeProbe 对本地监听端口做一次**真实带认证的 SOCKS5 握手**。
//
// 为什么需要它：pickFreeLoopbackPort 拿到端口后立即 Close，到 mihomo 真正 bind 之间
// 存在 TOCTOU 窗口。若该端口在这段时间被其它本地进程抢占，waitPortReady 的裸 TCP
// 探测（以及 waitPortReady 本身）都会「拨通」——连到的是别人，判定照样「就绪」。
// 之后经该代理的回源会把目标 URL 与随机认证口令发给那个陌生进程，对方返回的内容
// 还可能被写进制品缓存。裸 TCP 探测无法区分「是我的 mihomo」与「是别人」，
// 只有要求对方按 RFC 1929 校验我们的随机口令，才能证明监听者确实是本次派生的子进程。
//
// 口令是每次启动新生成的 16 字节随机串，其它进程不可能预先知道，因此
// 「认证通过」等价于「对方就是本次启动的 mihomo」。
func socks5HandshakeProbe(ctx context.Context, port int, user, pass string) error {
	deadline := time.Now().Add(2 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	dialer := &net.Dialer{Timeout: 500 * time.Millisecond}
	conn, err := dialer.DialContext(ctx, "tcp4", addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	// 握手本身必须受 deadline 约束：对端可能接受连接后什么都不回（抢占端口的
	// 陌生进程最常见的表现），不设超时会让启动路径无限挂住。
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}

	// ① 问候：只声明用户名/口令认证，让对端无法降级成「无需认证」蒙混过关。
	if _, err := conn.Write([]byte{0x05, 0x01, 0x02}); err != nil {
		return err
	}
	var greet [2]byte
	if _, err := io.ReadFull(conn, greet[:]); err != nil {
		return err
	}
	if greet[0] != 0x05 {
		return errors.New("对端不是 SOCKS5 服务")
	}
	if greet[1] != 0x02 {
		// 0x00 = 无需认证，0xFF = 不接受我们的方法。两种情况都说明对方不是本次启动的
		// mihomo（它对每个实例都用随机口令并要求认证）。
		return fmt.Errorf("对端未要求用户名口令认证（方法字节 0x%02x）", greet[1])
	}

	// ② 认证：用户名口令按 RFC 1929 编码，长度均为 1 字节。
	if len(user) > 255 || len(pass) > 255 {
		return errors.New("SOCKS5 凭据超长")
	}
	authReq := make([]byte, 0, 3+len(user)+len(pass))
	authReq = append(authReq, 0x01, byte(len(user)))
	authReq = append(authReq, user...)
	authReq = append(authReq, byte(len(pass)))
	authReq = append(authReq, pass...)
	if _, err := conn.Write(authReq); err != nil {
		return err
	}
	var authResp [2]byte
	if _, err := io.ReadFull(conn, authResp[:]); err != nil {
		return err
	}
	if authResp[1] != 0x00 {
		// 关键判据：陌生进程（或另一实例的 mihomo）不知道本轮随机口令，这里必然失败。
		return errors.New("SOCKS5 认证被拒绝")
	}
	return nil
}
