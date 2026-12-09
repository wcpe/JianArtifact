package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// 本文件钉住观测端点在「读不到指标」时的原因分流。
//
// 真机验证时踩到的坑：一次 mihomo /connections 解析失败（id 是字符串而非数字）
// 被统一报成「该代理类型不提供流量统计」，运维会去查类型配置而不是查实例。
// 三种情况必须给出不同结论：
//   - 代理不存在 → 404；
//   - 非 mihomo 类型 → 明确说类型不支持；
//   - 非管理员 → 403。
func TestOutboundProxyStatsDistinguishesFailureReasons(t *testing.T) {
	env := newOutboundProxyTestEnv(t)
	// 观测端点的依赖不是默认装配的一部分：把真实服务接上，才谈得上验证分流。
	env.h.outboundStats = env.proxySvc
	router := newOutboundStatsTestRouter(env.h)

	createRec := serveOutboundProxyRoute(env.h, adminPrincipal(), http.MethodPost, "/api/v1/outbound-proxies", map[string]any{
		"name": "stats-http", "kind": "http", "config": "http://127.0.0.1:8080", "enabled": true,
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("创建代理失败：%d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析创建响应：%v", err)
	}
	idStr := strconv.FormatInt(created.ID, 10)

	t.Run("不存在的代理返回 404", func(t *testing.T) {
		rec := serveOutboundStatsRoute(router, adminPrincipal(), "/api/v1/outbound-proxies/999999/stats")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("不存在应返回 404，实际 %d（body=%s）", rec.Code, rec.Body.String())
		}
	})

	t.Run("非 mihomo 类型说明类型不支持", func(t *testing.T) {
		rec := serveOutboundStatsRoute(router, adminPrincipal(), "/api/v1/outbound-proxies/"+idStr+"/stats")
		if rec.Code != http.StatusOK {
			t.Fatalf("非 mihomo 类型应返回 200，实际 %d", rec.Code)
		}
		var resp OutboundProxyStatsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析响应：%v", err)
		}
		if resp.Available {
			t.Fatal("http 类型代理不应报告 available=true")
		}
		// 原因必须说明是类型不支持，且不能是空串（空串会被前端读成「无数据」）。
		if !strings.Contains(resp.Reason, "不提供流量统计") {
			t.Fatalf("原因应说明类型不支持，实际 %q", resp.Reason)
		}
	})

	t.Run("非管理员被拒绝", func(t *testing.T) {
		rec := serveOutboundStatsRoute(router, userPrincipal(), "/api/v1/outbound-proxies/"+idStr+"/stats")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("普通用户应返回 403，实际 %d", rec.Code)
		}
	})
}

// newOutboundStatsTestRouter 挂观测端点。它们不走契约 wrapper，是裸 gin handler，
// 故身份由中间件在测试里注入（测试没有真实鉴权中间件）。
func newOutboundStatsTestRouter(h *Handlers) *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if p, ok := c.Request.Context().Value(testPrincipalKey{}).(*auth.Principal); ok {
			c.Set("auth.principal", p)
		}
	})
	router.GET("/api/v1/outbound-proxies/:id/stats", h.GetOutboundProxyStats)
	router.GET("/api/v1/outbound-proxies/:id/traffic", h.GetOutboundProxyTraffic)
	return router
}

// serveOutboundStatsRoute 发一次请求，principal 经中间件写入 gin.Context
// （handler 是从 gin.Context 取身份的，放 http.Request 上下文无效）。
func serveOutboundStatsRoute(router *gin.Engine, principal *auth.Principal, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	if principal != nil {
		// 借 gin.Context 传递：把 principal 塞进请求上下文由中间件取出。
		req = req.WithContext(context.WithValue(req.Context(), testPrincipalKey{}, principal))
	}
	router.ServeHTTP(rec, req)
	return rec
}

// testPrincipalKey 是测试用 principal 的上下文键。
type testPrincipalKey struct{}

// TestOutboundProxyTrafficEndpointGuards 覆盖趋势端点的三类守卫。
//
// 为什么要单独钉：趋势端点此前对「代理不存在」也返回 200 + 空 points，和
// 「这段时间没有流量」完全同形（前端只能画一条空线），排查时会往采样器/时序上找，
// 而真实原因是 id 写错了或代理已被删除。时间参数同理：写错时静默回落成「最近 1 小时」
// 会让人对着错误的窗口下结论。
func TestOutboundProxyTrafficEndpointGuards(t *testing.T) {
	env := newOutboundProxyTestEnv(t)
	env.h.outboundStats = env.proxySvc
	// 趋势端点需要只读仓储；这里用真实仓储，避免假实现掩盖 SQL/边界问题。
	env.h.mihomoTraffic = repository.NewMihomoTrafficRepo(env.db)
	router := newOutboundStatsTestRouter(env.h)

	createRec := serveOutboundProxyRoute(env.h, adminPrincipal(), http.MethodPost, "/api/v1/outbound-proxies", map[string]any{
		"name": "traffic-http", "kind": "http", "config": "http://127.0.0.1:8080", "enabled": true,
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("创建代理失败：%d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析创建响应：%v", err)
	}
	idPath := "/api/v1/outbound-proxies/" + strconv.FormatInt(created.ID, 10) + "/traffic"

	t.Run("不存在的代理返回 404 而不是空的 200", func(t *testing.T) {
		rec := serveOutboundStatsRoute(router, adminPrincipal(), "/api/v1/outbound-proxies/999999/traffic")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("不存在应返回 404，实际 %d（body=%s）", rec.Code, rec.Body.String())
		}
	})

	t.Run("时间参数非法返回 400 而不是静默回落", func(t *testing.T) {
		rec := serveOutboundStatsRoute(router, adminPrincipal(), idPath+"?from=not-a-time")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("非法 from 应返回 400，实际 %d（body=%s）", rec.Code, rec.Body.String())
		}
	})

	t.Run("合法请求返回 200 且合计与点集一致", func(t *testing.T) {
		rec := serveOutboundStatsRoute(router, adminPrincipal(), idPath)
		if rec.Code != http.StatusOK {
			t.Fatalf("合法请求应返回 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
		}
		var resp OutboundProxyTrafficResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("解析响应：%v", err)
		}
		var sumUp, sumDn int64
		for _, p := range resp.Points {
			sumUp += p.UploadBytes
			sumDn += p.DownloadBytes
		}
		if sumUp != resp.TotalUpload || sumDn != resp.TotalDownload {
			t.Fatalf("合计应与点集求和一致：合计 %d/%d，点集 %d/%d",
				resp.TotalUpload, resp.TotalDownload, sumUp, sumDn)
		}
	})
}

// TestOutboundProxyTrafficFromBoundaryExcludesPartialBucket 钉住窗口起点的桶边界。
//
// from 带小数秒时 Unix() 会把它截回整分钟边界，导致「从区间起点之前就部分覆盖的
// 首桶」被当成完整桶计入——合计里混入了不属于本窗口的流量（审查回归）。
func TestOutboundProxyTrafficFromBoundaryExcludesPartialBucket(t *testing.T) {
	env := newOutboundProxyTestEnv(t)
	env.h.outboundStats = env.proxySvc
	repo := repository.NewMihomoTrafficRepo(env.db)
	env.h.mihomoTraffic = repo
	router := newOutboundStatsTestRouter(env.h)

	createRec := serveOutboundProxyRoute(env.h, adminPrincipal(), http.MethodPost, "/api/v1/outbound-proxies", map[string]any{
		"name": "traffic-boundary", "kind": "http", "config": "http://127.0.0.1:8080", "enabled": true,
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("创建代理失败：%d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析创建响应：%v", err)
	}
	// 两个相邻分钟桶：10:00 与 10:01。
	base := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	buckets := make([]repository.MihomoTrafficBucket, 0, 2)
	for i, up := range []int64{1000, 2000} {
		buckets = append(buckets, repository.MihomoTrafficBucket{
			BucketStart:     base.Add(time.Duration(i) * time.Minute).Unix(),
			OutboundProxyID: created.ID,
			UploadBytes:     up,
			DownloadBytes:   up,
			Samples:         1,
		})
	}
	if err := repo.AddTraffic(buckets); err != nil {
		t.Fatalf("写入桶：%v", err)
	}
	// from=10:00:00.500：首桶有半秒在窗口外，必须整桶排除，只剩 10:01 桶。
	from := base.Add(500 * time.Millisecond).UTC().Format("2006-01-02T15:04:05.000Z07:00")
	to := base.Add(3 * time.Minute).UTC().Format(time.RFC3339)
	rec := serveOutboundStatsRoute(router, adminPrincipal(),
		"/api/v1/outbound-proxies/"+strconv.FormatInt(created.ID, 10)+"/traffic?from="+from+"&to="+to)
	if rec.Code != http.StatusOK {
		t.Fatalf("应返回 200，实际 %d（body=%s）", rec.Code, rec.Body.String())
	}
	var resp OutboundProxyTrafficResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应：%v", err)
	}
	if resp.TotalUpload != 2000 {
		t.Fatalf("小数秒起点应排除部分覆盖的首桶，只计 2000，实际 %d", resp.TotalUpload)
	}
	// 整秒边界对照：from=10:00:00 整时首桶完整覆盖，必须计入。
	fromExact := base.UTC().Format(time.RFC3339)
	rec = serveOutboundStatsRoute(router, adminPrincipal(),
		"/api/v1/outbound-proxies/"+strconv.FormatInt(created.ID, 10)+"/traffic?from="+fromExact+"&to="+to)
	if rec.Code != http.StatusOK {
		t.Fatalf("应返回 200，实际 %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("解析响应：%v", err)
	}
	if resp.TotalUpload != 3000 {
		t.Fatalf("整分钟边界应保留首桶合计 3000，实际 %d", resp.TotalUpload)
	}
}

// TestOutboundProxyStatsDisabledProxyStillExists 钉住「停用 ≠ 不存在」。
//
// 观测端点的 HasProxy 曾复用 Exists（那是给配置校验用的，对已停用代理返回
// 校验错误），于是「已停用」被报成 404「代理不存在」——代理明明还在列表里，
// 运维会去查它是不是被删了，方向完全错。
func TestOutboundProxyStatsDisabledProxyStillExists(t *testing.T) {
	env := newOutboundProxyTestEnv(t)
	env.h.outboundStats = env.proxySvc
	router := newOutboundStatsTestRouter(env.h)

	createRec := serveOutboundProxyRoute(env.h, adminPrincipal(), http.MethodPost, "/api/v1/outbound-proxies", map[string]any{
		"name": "disabled-http", "kind": "http", "config": "http://127.0.0.1:8080", "enabled": false,
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("创建代理失败：%d %s", createRec.Code, createRec.Body.String())
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析创建响应：%v", err)
	}

	rec := serveOutboundStatsRoute(router, adminPrincipal(),
		"/api/v1/outbound-proxies/"+strconv.FormatInt(created.ID, 10)+"/stats")
	if rec.Code == http.StatusNotFound {
		t.Fatalf("已停用但存在的代理不应返回 404（body=%s）", rec.Body.String())
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("应返回 200 并说明类型不支持，实际 %d", rec.Code)
	}
}
