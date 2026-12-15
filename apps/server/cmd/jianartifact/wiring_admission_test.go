package main

import (
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/auditctx"
	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/config"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// 验证首次播种、重启保留设置页值、保存后热更新，以及非正数不覆盖当前上限。
func TestAdmissionPendingCount重启保留与保存后立即生效(t *testing.T) {
	t.Setenv(config.EnvAdmissionRepoPendingCount, "4")
	t.Setenv(config.EnvAdmissionTotalPendingCount, "5")
	cfg, first := newSourceTestApplication(t, "raw")
	if n, ok := first.settingSvc.AdmissionRepoPendingCount(); !ok || n != 4 {
		t.Fatalf("单仓库首次播种为 %d/%v，期望 4", n, ok)
	}
	if n, ok := first.settingSvc.AdmissionTotalPendingCount(); !ok || n != 5 {
		t.Fatalf("全实例首次播种为 %d/%v，期望 5", n, ok)
	}
	if err := first.settingSvc.UpdateSettings(domain.SettingsUpdate{
		AdmissionRepoPendingCount: int64Ptr(1), AdmissionTotalPendingCount: int64Ptr(2),
	}); err != nil {
		t.Fatal(err)
	}
	if err := first.db.Close(); err != nil {
		t.Fatal(err)
	}

	// 保持环境变量初值不变，重启后通过真实候选登记证明设置表中的两项都已生效。
	app, err := openServices(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.db.Close() })
	token, _, err := app.authSvc.Bootstrap("quota-admin", auditTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := app.repoSvc.Create("quota-raw", "raw", "hosted", "public", "", repository.RepositoryConfig{})
	if err != nil {
		t.Fatal(err)
	}
	startTestSecurityAudit(t, app)
	server := httptest.NewServer(newApplicationHandler(cfg, app, nil))
	t.Cleanup(server.Close)
	put := func(body string) {
		t.Helper()
		status, _, resp := auditTestRequest(t, server, http.MethodPut, "/api/v1/settings", "application/json", body, token)
		if status != http.StatusOK {
			t.Fatalf("保存准入配额失败：%d %s", status, resp)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "http://localhost/internal-candidate-test", nil)
	req.RemoteAddr = "127.0.0.1:49153"
	req.Header.Set("Authorization", "Bearer "+token)
	principal, err := auth.NewAuthenticator(app.jwt, app.store).AdmissionPrincipal(req)
	if err != nil {
		t.Fatal(err)
	}
	tryPrepare := func(path string) error {
		ctx := auditctx.WithSource(t.Context(), cfg.SourcePolicy.Resolve(req, rand.Text()))
		_, err := app.admission.Prepare(ctx, principal, repo.ID, path, "text/plain", strings.NewReader("测试候选"), nil)
		return err
	}
	prepare := func(path, scope string, limit int64) {
		t.Helper()
		err := tryPrepare(path)
		if scope == "" {
			if err != nil {
				t.Fatalf("登记 %s 失败：%v", path, err)
			}
			return
		}
		var full *domain.AdmissionLimitError
		if !errors.As(err, &full) || !full.IsCount || full.Scope != scope || full.Limit != limit {
			t.Fatalf("登记 %s 应命中 %s 上限 %d，实际 %v", path, scope, limit, err)
		}
	}
	prepare("first.txt", "", 0)
	app.admission.SetPendingCountLimits(0, -1)
	prepare("second.txt", "repo", 1)
	put(`{"admissionRepoPendingCount":3}`)
	prepare("second.txt", "", 0)
	prepare("third.txt", "total", 2)
	put(`{"admissionTotalPendingCount":4}`)
	prepare("third.txt", "", 0)

	// 已有三条候选。两组配额都应拒绝下一条，只有混读出 4/4 才会误放行。
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			app.admission.SetPendingCountLimits(4, 3)
			runtime.Gosched()
			app.admission.SetPendingCountLimits(3, 4)
			runtime.Gosched()
		}
	}()
	defer func() { close(stop); <-done }()
	for range 32 {
		err := tryPrepare("fourth.txt")
		var full *domain.AdmissionLimitError
		if !errors.As(err, &full) || !full.IsCount || full.Limit != 3 || (full.Scope != "repo" && full.Scope != "total") {
			t.Fatalf("登记应命中同一组配额中的一个上限，实际 %v", err)
		}
	}
}
