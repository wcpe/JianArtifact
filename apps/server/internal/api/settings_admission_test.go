package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

func admissionSettingsRouter(h *Handlers) *gin.Engine {
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("auth.principal", &auth.Principal{Role: "admin", Username: "admin", UserID: 1})
	})
	router.GET("/api/v1/settings", h.GetSettings)
	router.PUT("/api/v1/settings", h.PutSettings)
	return router
}

// 验证设置缺键时的默认回显、单项保存的合并结果、边界夹取与回调时机。
func TestAdmissionPendingCount设置回显与回调(t *testing.T) {
	var calls [][2]int64
	router := admissionSettingsRouter(NewHandlers(Deps{
		Settings: domain.NewSettingService(repository.NewSettingRepo(openAPITestDB(t))),
		OnAdmissionPendingCountChange: func(repo, total int64) {
			calls = append(calls, [2]int64{repo, total})
		},
	}))
	checkGET := func(repo, total int64) {
		t.Helper()
		var got struct {
			Repo  int64 `json:"admissionRepoPendingCount"`
			Total int64 `json:"admissionTotalPendingCount"`
		}
		if err := json.Unmarshal([]byte(getSettingsRaw(t, router)), &got); err != nil {
			t.Fatal(err)
		}
		if got.Repo != repo || got.Total != total {
			t.Fatalf("读取配额为 %d/%d，期望 %d/%d", got.Repo, got.Total, repo, total)
		}
	}
	checkGET(4096, 32768)
	for _, tc := range []struct {
		name, body  string
		repo, total int64
		callback    [2]int64
	}{
		{"单项保存沿用另一项默认值", `{"admissionRepoPendingCount":1}`, 1, 32768, [2]int64{1, 0}},
		{"同时保存", `{"admissionRepoPendingCount":7,"admissionTotalPendingCount":80}`, 7, 80, [2]int64{7, 80}},
		{"仅改全实例", `{"admissionTotalPendingCount":16}`, 7, 16, [2]int64{0, 16}},
		{"仅改单仓库", `{"admissionRepoPendingCount":8}`, 8, 16, [2]int64{8, 0}},
		{"非正值回落默认", `{"admissionRepoPendingCount":-1,"admissionTotalPendingCount":0}`, 4096, 32768, [2]int64{4096, 32768}},
		{"两项超上限", `{"admissionRepoPendingCount":1000001,"admissionTotalPendingCount":9999999999}`, 1_000_000, 1_000_000, [2]int64{1_000_000, 1_000_000}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls = nil
			got, code := putSettingsJSON(t, router, tc.body)
			if code != http.StatusOK || got.AdmissionRepoPendingCount != tc.repo || got.AdmissionTotalPendingCount != tc.total {
				t.Fatalf("保存返回 %d，配额 %d/%d，期望 %d/%d", code, got.AdmissionRepoPendingCount, got.AdmissionTotalPendingCount, tc.repo, tc.total)
			}
			if len(calls) != 1 || calls[0] != tc.callback {
				t.Fatalf("应只回调一次 %v，实际 %v", tc.callback, calls)
			}
			checkGET(tc.repo, tc.total)
		})
	}
	calls = nil
	if _, code := putSettingsJSON(t, router, `{"upstreamTimeout":5}`); code != http.StatusOK || len(calls) != 0 {
		t.Fatalf("更新其他设置不应触发配额回调，状态 %d，回调 %v", code, calls)
	}
	if _, code := putSettingsJSON(t, router, `{"upstreamTimeout":0,"admissionRepoPendingCount":8}`); code != http.StatusBadRequest || len(calls) != 0 {
		t.Fatalf("校验失败不应触发配额回调，状态 %d，回调 %v", code, calls)
	}
	checkGET(1_000_000, 1_000_000)
}

// 验证前一次保存的回调尚未结束时，后一次保存不会让旧回调覆盖新的生效值。
func TestAdmissionPendingCount并发保存按顺序应用(t *testing.T) {
	settings := domain.NewSettingService(repository.NewSettingRepo(openAPITestDB(t)))
	firstSeen, release := make(chan struct{}, 1), make(chan struct{})
	var mu sync.Mutex
	var applied [2]int64
	h := NewHandlers(Deps{
		Settings: settings,
		OnAdmissionPendingCountChange: func(repo, total int64) {
			// 第一次回调先停住，让第二次保存有机会在它之前完成。
			select {
			case firstSeen <- struct{}{}:
				<-release
			default:
			}
			mu.Lock()
			defer mu.Unlock()
			if repo > 0 {
				applied[0] = repo
			}
			if total > 0 {
				applied[1] = total
			}
		},
	})
	router := admissionSettingsRouter(h)
	firstDone := make(chan error, 1)
	go func() {
		_, err := admissionSettingsPUT(router, `{"admissionRepoPendingCount":10,"admissionTotalPendingCount":200}`)
		firstDone <- err
	}()
	<-firstSeen
	secondDone := make(chan error, 1)
	go func() {
		_, err := admissionSettingsPUT(router, `{"admissionTotalPendingCount":300,"upstreamTimeout":5}`)
		secondDone <- err
	}()
	select {
	case err := <-secondDone:
		t.Fatalf("后一次保存不应在前一次回调结束前完成：%v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	if err := <-secondDone; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	got := applied
	mu.Unlock()
	if got != [2]int64{10, 300} {
		t.Fatalf("配额应最终应用为 10/300，实际 %v", got)
	}
}

func admissionSettingsPUT(router *gin.Engine, body string) (int, error) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/settings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return rec.Code, fmt.Errorf("保存返回 %d：%s", rec.Code, rec.Body.String())
	}
	return rec.Code, nil
}
