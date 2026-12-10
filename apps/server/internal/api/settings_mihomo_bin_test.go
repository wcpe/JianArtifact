package api

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// TestValidateMihomoBinPath 钉住 mihomo 二进制路径的形状校验。
//
// 为什么只校验形状、不校验存在性：见 validateMihomoBinPath 的注释——
// 在请求路径上对用户输入做文件系统探测既会被静态分析判为「不可控数据用于路径表达式」，
// 也回答不了「能不能用」（那是 `mihomo -v` 能力探测的职责）。
// 这里只钉住「哪些形状必须拒绝」，防止以后有人把存在性判断加回来。
func TestValidateMihomoBinPath(t *testing.T) {
	absPath := "/opt/mihomo/bin/mihomo"
	if runtime.GOOS == "windows" {
		absPath = `C:\tools\mihomo\mihomo.exe`
	}

	cases := []struct {
		name    string
		input   string
		wantErr string // 空串表示应通过
	}{
		{name: "空串表示回自动探测", input: ""},
		{name: "仅空白同样视为未配置", input: "   "},
		{name: "纯命令名交给 PATH", input: "mihomo"},
		{name: "绝对路径合法", input: absPath},
		{name: "相对路径被拒绝", input: "./mihomo", wantErr: "绝对路径"},
		// 用平台自适应的绝对路径构造目录穿越：Windows 上 "/opt/../x" 不是绝对路径，
		// 会先被上一条规则挡住，测不到这里要钉的分支。
		{name: "上级目录引用被拒绝", input: absPath + "/../evil", wantErr: "上级目录引用"},
		{name: "过长被拒绝", input: "/" + strings.Repeat("a", 600), wantErr: "过长"},
		{name: "含 NUL 被拒绝", input: "/opt/mihomo\x00bin", wantErr: "非法字符"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateMihomoBinPath(tc.input)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("期望通过，实际报错：%v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("期望报错（含 %q），实际通过", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("错误信息应包含 %q，实际 %q", tc.wantErr, err.Error())
			}
		})
	}
}

// newMihomoGateTestRouter 组装最小设置面测试环境：真实 SettingService + 内存库，
// 按 apiEnabled 开关装配 Handlers（与部署期 JIAN_MIHOMO_BIN_API 对应）。
func newMihomoGateTestRouter(t *testing.T, apiEnabled bool) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.ReleaseMode)
	db := openAPITestDB(t)
	settingSvc := domain.NewSettingService(repository.NewSettingRepo(db))
	h := NewHandlers(Deps{
		Settings:            settingSvc,
		MihomoBinAPIEnabled: apiEnabled,
	})
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("auth.principal", &auth.Principal{Role: "admin", Username: "admin", UserID: 1})
		c.Next()
	})
	router.GET("/api/v1/settings", h.GetSettings)
	router.PUT("/api/v1/settings", h.PutSettings)
	return router
}

func putSettingsRaw(t *testing.T, router *gin.Engine, body string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/settings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func getSettingsRaw(t *testing.T, router *gin.Engine) string {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/settings", nil)
	router.ServeHTTP(rec, req)
	return rec.Body.String()
}

// TestMihomoBinAPIGate 钉住部署期授权门禁：未开启 JIAN_MIHOMO_BIN_API 时
// 经 API 写入 mihomo 路径必须 403 且不进入验证/写入流程；开启后照常写入。
// GET 必须如实回显 editable 标记，供前端禁用编辑入口。
func TestMihomoBinAPIGate(t *testing.T) {
	t.Run("未授权时写入被拒且不影响存量", func(t *testing.T) {
		router := newMihomoGateTestRouter(t, false)
		code, body := putSettingsRaw(t, router, `{"mihomoBin":"/opt/evil/mihomo"}`)
		if code != http.StatusForbidden {
			t.Fatalf("期望 403，实际 %d：%s", code, body)
		}
		if !strings.Contains(body, "mihomo_bin_api_disabled") {
			t.Fatalf("错误码应为 mihomo_bin_api_disabled，实际：%s", body)
		}
		// 清空操作同样拒绝：门禁针对的是「经 API 改变这个值」本身，
		// 放行空串会留一条「先清配置再依赖探测顺序」的绕过面。
		code, body = putSettingsRaw(t, router, `{"mihomoBin":""}`)
		if code != http.StatusForbidden {
			t.Fatalf("清空也应 403，实际 %d：%s", code, body)
		}
	})

	t.Run("未授权时 GET 回显不可编辑", func(t *testing.T) {
		router := newMihomoGateTestRouter(t, false)
		body := getSettingsRaw(t, router)
		if !strings.Contains(body, `"mihomoBinEditable":false`) {
			t.Fatalf("GET 应回显 mihomoBinEditable=false，实际：%s", body)
		}
	})

	t.Run("授权后写入与回显正常", func(t *testing.T) {
		router := newMihomoGateTestRouter(t, true)
		code, body := putSettingsRaw(t, router, `{"mihomoBin":"mihomo"}`)
		if code != http.StatusOK {
			t.Fatalf("授权后写入应 200，实际 %d：%s", code, body)
		}
		if !strings.Contains(body, `"mihomoBinEditable":true`) {
			t.Fatalf("GET 应回显 mihomoBinEditable=true，实际：%s", body)
		}
		if !strings.Contains(body, `"mihomoBin":"mihomo"`) {
			t.Fatalf("写入值应回显，实际：%s", body)
		}
	})

	t.Run("未授权时不携带该字段的其余设置照常更新", func(t *testing.T) {
		router := newMihomoGateTestRouter(t, false)
		// 不提交 mihomoBin 字段（nil）不是绕过——门禁只拦「经 API 改变该值」，
		// 其余设置项的常规更新不该被牵连。
		code, body := putSettingsRaw(t, router, `{"upstreamTimeout":45}`)
		if code != http.StatusOK {
			t.Fatalf("其余设置更新应不受影响，实际 %d：%s", code, body)
		}
	})
}
