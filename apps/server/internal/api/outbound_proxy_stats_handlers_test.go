package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/auth"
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
