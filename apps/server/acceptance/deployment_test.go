package acceptance

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"testing"
)

// TestDeployment 不会自动使用开发者的站点或凭据。只有显式启动抽查才允许访问外部实例。
func TestDeployment(t *testing.T) {
	if !*deployment {
		t.Skip("通过 task spotcheck 显式运行部署抽查")
	}
	base := os.Getenv("BASE")
	if base == "" {
		base = "http://127.0.0.1:8080"
	}
	c := newClient(t, base)
	c.publicChecks(t)
	user, password, otp := os.Getenv("TEST_ADMIN_USER"), os.Getenv("TEST_ADMIN_PASSWORD"), os.Getenv("TEST_ADMIN_OTP")
	if user == "" && password == "" && otp == "" {
		t.Log("仅执行免认证抽查")
		return
	}
	if user == "" || password == "" {
		t.Fatal("须同时提供 TEST_ADMIN_USER 和 TEST_ADMIN_PASSWORD")
	}
	token := c.login(t, user, password, otp)
	c.adminChecks(t, token)
	c.call(t, "POST", api+"/auth/logout", token, nil, 200, 204)
}

func (c client) publicChecks(t *testing.T) {
	t.Run("SPA", func(t *testing.T) {
		if !bytes.Contains(c.get(t, "/", ""), []byte(`<div id="root">`)) {
			t.Fatal("首页没有 SPA 根节点")
		}
	})
	t.Run("就绪", func(t *testing.T) { c.get(t, "/readyz", "") })
	t.Run("匿名探针", func(t *testing.T) {
		health := decode[struct{ Version *string }](t, c.get(t, "/healthz", ""))
		if health.Version == nil || *health.Version != "" {
			t.Fatal("匿名探针必须显式返回空版本号")
		}
	})
	t.Run("公开仓库", func(t *testing.T) { c.call(t, "GET", api+"/public/repositories", "", nil, 200, 401) })
}

func (c client) adminChecks(t *testing.T, token string) {
	t.Run("认证版本", func(t *testing.T) {
		if decode[struct{ Version string }](t, c.get(t, api+"/status", token)).Version == "" {
			t.Fatal("认证后版本为空")
		}
	})
	t.Run("用户分页", func(t *testing.T) {
		users := decode[struct {
			Items []json.RawMessage
			Total *int
		}](t, c.get(t, api+"/users?page=1&page_size=1", token))
		if len(users.Items) != 1 || users.Total == nil || *users.Total < 1 {
			t.Fatal("用户分页或总数不符")
		}
	})
	t.Run("置顶", func(t *testing.T) { c.pins(t, token) })
	t.Run("主机小时桶", func(t *testing.T) {
		data := decode[struct {
			EffectiveBucket string
			Samples         []json.RawMessage
		}](t, c.get(t, api+"/observability/host", token))
		if data.EffectiveBucket != "hour" || data.Samples == nil || len(data.Samples) > 26 {
			t.Fatalf("主机监控桶或样本异常，样本数 %d", len(data.Samples))
		}
	})
	const trend = api + "/observability/downloads/trend"
	t.Run("下载小时桶", func(t *testing.T) {
		b := c.get(t, trend, token)
		data := decode[struct{ Points []json.RawMessage }](t, b)
		if data.Points == nil || len(data.Points) > 26 || len(b) >= 200000 {
			t.Fatalf("下载趋势异常，点数 %d，响应 %d B", len(data.Points), len(b))
		}
	})
	t.Run("未知仓库趋势", func(t *testing.T) { c.call(t, "GET", trend+"?repo=__no_such_repo__", token, nil, 404) })
	const audit = api + "/observability/audit/events?limit=5"
	t.Run("审计列表", func(t *testing.T) { c.get(t, audit, token) })
	t.Run("审计未知仓库", func(t *testing.T) { c.get(t, audit+"&repository=__no_such_repo__", token) })
}

func (c client) pins(t *testing.T, token string) {
	const endpoint = api + "/settings/pinned-repositories"
	ids := func(b []byte) []int64 {
		t.Helper()
		result := decode[struct {
			IDs []int64 `json:"repositoryIds"`
		}](t, b)
		if result.IDs == nil {
			t.Fatal("置顶列表缺失，停止回写")
		}
		return result.IDs
	}
	original := ids(c.get(t, endpoint, token))
	unchanged := func(b []byte) {
		t.Helper()
		if !slices.Equal(ids(b), original) {
			t.Fatal("置顶顺序或内容发生变化")
		}
	}
	c.call(t, "PUT", endpoint, token, object{}, 400)
	unchanged(c.get(t, endpoint, token))
	unchanged(c.call(t, "PUT", endpoint, token, object{"repositoryIds": original}, 200))
	tooMany := make([]int, 201)
	for i := range tooMany {
		tooMany[i] = i + 1
	}
	c.call(t, "PUT", endpoint, token, object{"repositoryIds": tooMany}, 400)
	unchanged(c.get(t, endpoint, token))
}
