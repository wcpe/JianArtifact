package api

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/auth"
)

// 受管 mihomo 的出站代理观测端点（仅管理员，**非契约端点**）。
//
// 为什么不进 api/openapi.yaml：与 /api/v1/search/index、storage-health 同一先例——
// 这两个端点只服务管理端的观测展示，形状随「还能从 mihomo 读到什么」演进，
// 不构成协议客户端依赖的稳定面。
//
// 口径边界（两条，写进响应字段名与前端文案，避免误读）：
//  1. 流量数字来自**受管 mihomo 子进程自身**的累计字节，与 JianArtifact 的
//     下载计数无关，也不是「这个仓库用掉多少带宽」。它回答的是「这个出站节点跑了多少」。
//  2. 只有 kind=mihomo 的代理有数据：http/socks5 是被动转发的裸连接，没有管理 API。
//     对它们返回 available=false 并说明原因，绝不返回 0——0 会被读成「确实没流量」。

// OutboundProxyStatsResponse 是单个代理的实时指标响应。
type OutboundProxyStatsResponse struct {
	ProxyID   int64  `json:"proxyId"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`

	UploadBytes   int64 `json:"uploadBytes"`
	DownloadBytes int64 `json:"downloadBytes"`

	ActiveConnections int `json:"activeConnections"`
}

// GetOutboundProxyStats 返回某出站代理当前运行实例的实时指标。
func (h *Handlers) GetOutboundProxyStats(c *gin.Context) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "代理 ID 非法")
		return
	}
	if h.outboundStats == nil {
		auth.WriteError(c, http.StatusServiceUnavailable, "unavailable", "出站代理服务未启用")
		return
	}
	stats, ok := h.outboundStats.Stats(c.Request.Context(), id)
	if !ok {
		// ok=false 有三种来源，必须分开说，否则会给出误导性原因：
		//   a) 代理不存在 → 404，别说「类型不支持」；
		//   b) 该代理不是 mihomo 类型 → 确实「不提供统计」；
		//   c) 是 mihomo，但这次读取失败（实例异常、管理 API 报错）→ 是临时故障。
		// 早先一律报 (b)，真机实测中把一次 JSON 解析失败显示成「该代理类型不提供
		// 流量统计」，运维会去查类型配置而不是查 mihomo 实例，方向完全错了。
		exists, existsErr := h.outboundStats.HasProxy(id)
		if existsErr != nil {
			// 查询失败不能说成「不存在」：那是把一次存储故障伪装成配置问题。
			auth.WriteError(c, http.StatusInternalServerError, "internal", "读取出站代理失败，详见服务端日志")
			return
		}
		if !exists {
			auth.WriteError(c, http.StatusNotFound, "not_found", "出站代理不存在")
			return
		}
		reason := "该代理类型不提供流量统计（仅 Mihomo 受管节点支持）"
		if h.outboundStats.IsMihomo(id) {
			reason = "读取实时指标失败（Mihomo 实例异常或管理 API 不可用），详见服务端日志"
		}
		c.JSON(http.StatusOK, OutboundProxyStatsResponse{
			ProxyID:   id,
			Available: false,
			Reason:    reason,
		})
		return
	}
	resp := OutboundProxyStatsResponse{
		ProxyID:           id,
		Available:         stats.Available,
		UploadBytes:       stats.UploadBytes,
		DownloadBytes:     stats.DownloadBytes,
		ActiveConnections: stats.ActiveConnections,
	}
	if !stats.Available {
		// 优先用上游给的精确原因（无运行实例 / 本次启动未开启管理 API / 实例已退出）。
		// 只在它为空时兜底，否则会把三种不同故障压成同一句更含糊的话。
		resp.Reason = stats.Reason
		if resp.Reason == "" {
			resp.Reason = "该代理当前没有运行中的实例"
		}
	}
	c.JSON(http.StatusOK, resp)
}

// MihomoTrafficPoint 是趋势图的一个点。
type MihomoTrafficPoint struct {
	// Bucket 是分钟桶起点（RFC3339，UTC）。
	Bucket        string `json:"bucket"`
	UploadBytes   int64  `json:"uploadBytes"`
	DownloadBytes int64  `json:"downloadBytes"`
}

// OutboundProxyTrafficResponse 是流量趋势响应。
type OutboundProxyTrafficResponse struct {
	ProxyID int64                `json:"proxyId"`
	From    string               `json:"from"`
	To      string               `json:"to"`
	Points  []MihomoTrafficPoint `json:"points"`
	// TotalUpload / TotalDownload 是区间内合计，便于直接显示而不必前端求和。
	TotalUpload   int64 `json:"totalUpload"`
	TotalDownload int64 `json:"totalDownload"`
}

// mihomoTrafficMaxRange 是单次查询允许的最大时间跨度（7 天）。
// 限制理由：分钟桶在 7 天上是 10080 个点，再多对折线图没有意义，
// 却会把整段序列读进内存。
const mihomoTrafficMaxRange = 7 * 24 * time.Hour

// GetOutboundProxyTraffic 返回某代理的分钟级流量趋势。
//
// 参数：from / to（RFC3339 或 Unix 秒；缺省为最近 1 小时）。
func (h *Handlers) GetOutboundProxyTraffic(c *gin.Context) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "代理 ID 非法")
		return
	}
	if h.mihomoTraffic == nil {
		auth.WriteError(c, http.StatusServiceUnavailable, "unavailable", "流量采样未启用")
		return
	}
	// 先判存在：对不存在/已删除的代理返回 200 + 空 points，会与「这段时间没流量」
	// 完全同形（趋势图只画一条空线），也与同文件 /stats 的 404 口径对不上。
	if h.outboundStats != nil {
		exists, existsErr := h.outboundStats.HasProxy(id)
		if existsErr != nil {
			auth.WriteError(c, http.StatusInternalServerError, "internal", "读取出站代理失败，详见服务端日志")
			return
		}
		if !exists {
			auth.WriteError(c, http.StatusNotFound, "not_found", "出站代理不存在")
			return
		}
	}

	now := time.Now().UTC()
	to, ok := parseTrafficTime(c.Query("to"), now)
	if !ok {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "to 格式非法（须为 RFC3339 或 Unix 秒）")
		return
	}
	from, ok := parseTrafficTime(c.Query("from"), to.Add(-time.Hour))
	if !ok {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "from 格式非法（须为 RFC3339 或 Unix 秒）")
		return
	}
	if !from.Before(to) {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "from 必须早于 to")
		return
	}
	if to.Sub(from) > mihomoTrafficMaxRange {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "时间跨度不得超过 7 天")
		return
	}
	// 桶边界对齐：**排除**两端被部分覆盖的桶（from 向上取整、to 向下取整）。
	// 为什么取保守口径：桶里没有分钟内的分布信息，把首桶算进来会把 from 之前
	// 的流量计入本次区间，合计与「用户看到的窗口」不符；宁可少算边界那一分钟，
	// 也不要多算不属于该区间的流量。响应里的合计始终等于 points 求和。
	// 上取整必须按纳秒判定整边界：from.Unix() 会截掉小数秒，from=10:00:00.5 会被
	// 截成 10:00:00 从而把「从区间起点之前就部分覆盖的首桶」按整边界误保留（审查回归）。
	fromNs := from.UnixNano()
	fromBucket := fromNs / int64(time.Minute) * 60
	if fromNs%int64(time.Minute) != 0 {
		fromBucket += 60
	}
	toBucket := to.Unix() / 60 * 60

	rows, err := h.mihomoTraffic.ListTraffic(id, fromBucket, toBucket)
	if err != nil {
		auth.WriteError(c, http.StatusInternalServerError, "internal", "读取流量采样失败")
		return
	}
	points := make([]MihomoTrafficPoint, 0, len(rows))
	var totalUp, totalDn int64
	for _, r := range rows {
		points = append(points, MihomoTrafficPoint{
			Bucket:        time.Unix(r.BucketStart, 0).UTC().Format(time.RFC3339),
			UploadBytes:   r.UploadBytes,
			DownloadBytes: r.DownloadBytes,
		})
		totalUp += r.UploadBytes
		totalDn += r.DownloadBytes
	}
	c.JSON(http.StatusOK, OutboundProxyTrafficResponse{
		ProxyID:       id,
		From:          from.UTC().Format(time.RFC3339),
		To:            to.UTC().Format(time.RFC3339),
		Points:        points,
		TotalUpload:   totalUp,
		TotalDownload: totalDn,
	})
}

// parseTrafficTime 解析 RFC3339 或 Unix 秒。
//
// 返回 ok=false 表示「提供了值但解析不了」——必须让调用方返回 400，而不是
// 静默回落到默认窗口：参数写错时给出 200 + 一个看似合理的区间，调用方无法察觉
// 自己查错了时间段（响应里虽然回显 from/to，但没人会去比对）。
// 空串仍取 def（缺省窗口），这是「未提供」而非「非法」。
func parseTrafficTime(v string, def time.Time) (time.Time, bool) {
	if v == "" {
		return def, true
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t.UTC(), true
	}
	if sec, err := strconv.ParseInt(v, 10, 64); err == nil {
		return time.Unix(sec, 0).UTC(), true
	}
	return time.Time{}, false
}
