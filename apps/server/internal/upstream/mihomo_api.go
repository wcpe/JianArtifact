package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// MihomoStats 是从受管 mihomo 的 external-controller 读到的实时运行指标。
//
// 这些数值反映的是**该 mihomo 子进程自启动以来**的累计状态，不是本产品的业务口径：
// 它与 JianArtifact 自己的下载计数无关，只回答「这个出站节点现在忙不忙、跑了多少流量」。
type MihomoStats struct {
	// Available 为 false 表示本次启动未开启管理 API（或该代理当前没有运行实例）。
	// 此时其余字段为零值，调用方应展示「暂无数据」而不是「0 字节」——后者会被误读成
	// 「确实没跑流量」。
	Available bool `json:"available"`
	// Reason 在 Available 为 false 时说明原因（中文，可直接展示）。
	Reason string `json:"reason,omitempty"`

	UploadBytes   int64 `json:"uploadBytes"`
	DownloadBytes int64 `json:"downloadBytes"`

	// ActiveConnections 是当前活跃连接数。
	ActiveConnections int `json:"activeConnections"`

	// Generation 是本实例的启动代际号（进程内单调，重启不换管理器也不会重复）。
	// 流量采样据此识别「累计值来自另一个进程」并重建基线——没有它，新实例
	// 累计值超过旧实例终止值时会被当成正增量混记（审查回归）。
	// 内部语义，不进对外契约：json:"-"。
	Generation int64 `json:"-"`
}

// mihomoAPITimeout 是单次管理 API 调用的超时。管理 API 只在本机回环，
// 正常响应在毫秒级；给 3 秒是留给进程刚起来时的短暂未就绪。
const mihomoAPITimeout = 3 * time.Second

// mihomoConnectionsResponse 是 GET /connections 的响应形状（只取用到的字段）。
//
// 注意 connections[].id 在 mihomo 各版本/各实现里既有数字也有字符串（实测
// v1.19.34 是字符串），而我们只需要「有几条」。这里用 json.RawMessage 承接，
// 不声明具体类型——声明成 int64 会让整个解析失败，进而把一次正常的读取
// 误报成「该代理类型不提供流量统计」，比不解析这个字段糟得多。
type mihomoConnectionsResponse struct {
	DownloadTotal int64 `json:"downloadTotal"`
	UploadTotal   int64 `json:"uploadTotal"`
	Connections   []struct {
		ID json.RawMessage `json:"id"`
	} `json:"connections"`
}

// Stats 读取该代理当前运行实例的实时指标。
//
// 语义边界：
//   - 代理当前没有运行实例（从未回源过，或已停止）→ Available=false，Reason 说明；
//     这是正常态，不是错误。
//   - 实例在跑但管理 API 调用失败 → 返回错误，由调用方决定是降级展示还是报错。
func (m *MihomoManager) Stats(ctx context.Context, proxyID int64) (MihomoStats, error) {
	inst := m.currentInstance(proxyID)
	if inst == nil {
		return MihomoStats{Available: false, Reason: "该代理当前没有运行中的实例（尚无回源流量或已停止）"}, nil
	}
	if inst.apiPort == 0 || inst.apiSecret == "" {
		return MihomoStats{Available: false, Reason: "本次启动未开启管理 API"}, nil
	}
	if instExited(inst) {
		return MihomoStats{Available: false, Reason: "实例已退出"}, nil
	}

	body, err := m.callMihomoAPI(ctx, inst, http.MethodGet, "/connections")
	if err != nil {
		return MihomoStats{}, err
	}
	var conns mihomoConnectionsResponse
	if err := json.Unmarshal(body, &conns); err != nil {
		return MihomoStats{}, fmt.Errorf("解析 mihomo /connections 响应：%w", err)
	}
	return MihomoStats{
		Available:         true,
		Generation:        inst.generation,
		UploadBytes:       conns.UploadTotal,
		DownloadBytes:     conns.DownloadTotal,
		ActiveConnections: len(conns.Connections),
		// 累计连接数在 /connections 里没有直接给出；用活跃数兜底会让语义含糊，
		// 故留零值并由前端不展示该字段，而不是编一个数。
	}, nil
}

// mihomoAPIClient 是管理 API 专用客户端。
//
// 为什么不每次新建：这个客户端被设置页以 5 秒间隔轮询，逐次新建 http.Client
// 与 Transport 会每轮新开 TCP（原实现还显式 DisableKeepAlives），纯属浪费。
// 为什么 Proxy 必须为 nil：管理 API 在本机回环，走系统/环境代理会绕成环。
// 为什么禁用重定向：如果那个端口被别的本地进程抢占，3xx 会把带 Authorization
// 的请求导向别处（Go 只在跨 host 时剥离该头），直接拒绝跟随最安全。
var mihomoAPIClient = &http.Client{
	Transport: &http.Transport{
		Proxy:               nil,
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     30 * time.Second,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// mihomoAPIMaxBodyBytes 是管理 API 响应体的读取上限（8 MiB）。
//
// 依据：/connections 每条连接约 300–600 字节，8 MiB 可容纳上万条并发连接，
// 远超单机 mihomo 的实际量级；上限的作用只是防止端口被异常进程占用时喂爆内存。
const mihomoAPIMaxBodyBytes = 8 << 20

// callMihomoAPI 以该实例的 secret 调用其管理 API，返回响应体。
//
// 安全要点：只打 127.0.0.1 上的**该实例记录的端口**，不接受外部传入的地址；
// Authorization 用 Bearer secret；响应体限制长度，避免被异常进程喂爆内存。
func (m *MihomoManager) callMihomoAPI(ctx context.Context, inst *managedMihomo, method, path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, mihomoAPITimeout)
	defer cancel()

	url := fmt.Sprintf("http://127.0.0.1:%d%s", inst.apiPort, path)
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, fmt.Errorf("构造 mihomo 管理 API 请求：%w", err)
	}
	req.Header.Set("Authorization", "Bearer "+inst.apiSecret)

	resp, err := mihomoAPIClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("调用 mihomo 管理 API：%w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// 多读 1 字节用于判定「是否超限」：此前直接 LimitReader(1 MiB) 会静默截断，
	// 截断后的 JSON 必然解析失败并被包装成「解析 /connections 响应」，
	// 于是「连接太多」这个真实原因被报成「响应格式错误」，与本次刚修掉的
	// 「字符串 id 被误报成类型不支持」是同一类误导。
	body, err := io.ReadAll(io.LimitReader(resp.Body, mihomoAPIMaxBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取 mihomo 管理 API 响应：%w", err)
	}
	if len(body) > mihomoAPIMaxBodyBytes {
		return nil, fmt.Errorf("mihomo 管理 API 响应超过 %d 字节上限，疑似连接数过高或该端口被其它进程占用", mihomoAPIMaxBodyBytes)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, errors.New("mihomo 管理 API 鉴权失败（secret 不匹配）")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("mihomo 管理 API 返回 %d：%s", resp.StatusCode, truncateForError(string(body)))
	}
	return body, nil
}

// truncateForError 截断错误信息里的响应体，避免把整页 HTML 塞进错误链与日志。
func truncateForError(s string) string {
	const max = 200
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
