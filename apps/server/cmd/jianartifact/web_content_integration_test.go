package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/api"
	"github.com/wcpe/jianartifact/apps/server/internal/guard"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// 覆盖应用实际装配下的网页登录、候选接收、存储配额、冻结与审计。此测试不注入发布替身。
func TestWebContentApplication(t *testing.T) {
	cfg, app := newSourceTestApplication(t, "raw")
	startTestSecurityAudit(t, app)
	if _, _, err := app.authSvc.Bootstrap("web-owner", auditTestPassword); err != nil {
		t.Fatal(err)
	}
	repo, err := app.repoSvc.Create("web-content", "raw", "hosted", "private", "", repository.RepositoryConfig{QuotaBytes: 64})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newApplicationHandler(cfg, app, nil))
	t.Cleanup(srv.Close)
	status, _, body := auditTestRequest(t, srv, http.MethodPost, "/api/v1/auth/login", "application/json", fmt.Sprintf("{\"username\":\"web-owner\",\"password\":%q}", auditTestPassword), "")
	if status != http.StatusOK {
		t.Fatal(status)
	}
	session := queryDecode[api.LoginResponse](t, body).Token
	const payload = "valid web content"
	const relative = "notes/密封 上传.txt"
	base := "/api/v1/repositories/" + repo.Name + "/content?path="
	target := base + url.QueryEscape(relative)
	status, _, body = auditTestRequest(t, srv, http.MethodPut, target, "text/plain", payload, session)
	sum := sha256.Sum256([]byte(payload))
	if status != http.StatusCreated || !strings.Contains(body, hex.EncodeToString(sum[:])) {
		t.Fatalf("网页上传未发布 %d %s", status, body)
	}
	status, _, body = auditTestRequest(t, srv, http.MethodGet, target, "", "", session)
	if status != http.StatusOK || body != payload {
		t.Fatalf("下载不一致 %d %s", status, body)
	}
	var count int
	if err = app.db.Get(&count, "SELECT count(*) FROM audit_log WHERE repo=? AND action='asset.put' AND result='ok' AND auth_source='web_jwt'", repo.Name); err != nil || count != 1 {
		t.Fatalf("网页上传成功审计 %d %v", count, err)
	}
	if err = app.db.Get(&count, "SELECT count(*) FROM private_admission_candidate WHERE repository_id=?", repo.ID); err != nil || count != 1 {
		t.Fatalf("准入候选 %d %v", count, err)
	}
	status, _, body = auditTestRequest(t, srv, http.MethodPut, base+"quota.txt", "text/plain", strings.Repeat("a", 128), session)
	if status != http.StatusTooManyRequests || !strings.Contains(body, "quota_exceeded") {
		t.Fatalf("存储配额未拒绝 %d %s", status, body)
	}
	app.freeze.Freeze(time.Time{}, "冻结测试")
	status, _, _ = auditTestRequest(t, srv, http.MethodPut, base+"frozen.txt", "text/plain", payload, session)
	app.freeze.Unfreeze()
	if status != http.StatusServiceUnavailable {
		t.Fatalf("冻结期写入 %d", status)
	}
	for _, name := range []string{"quota.txt", "frozen.txt"} {
		status, _, _ = auditTestRequest(t, srv, http.MethodGet, base+name, "", "", session)
		if status != http.StatusNotFound {
			t.Fatalf("失败写入出现可见文件 %s %d", name, status)
		}
	}
}

// 已存制品在启用内容治理后必须按新策略复核，不能返回附件或内部错误。
func TestWebContentSupplyDenial(t *testing.T) {
	cfg, app := newSourceTestApplication(t, "raw")
	startTestSecurityAudit(t, app)
	if _, _, err := app.authSvc.Bootstrap("web-owner", auditTestPassword); err != nil {
		t.Fatal(err)
	}
	repo, err := app.repoSvc.Create("web-policy", "raw", "hosted", "private", "", repository.RepositoryConfig{})
	if err != nil {
		t.Fatal(err)
	}
	const payload = "stored before policy"
	if _, err = app.assetSvc.Put(repo.Name, "restricted/file.txt", strings.NewReader(payload), "text/plain"); err != nil {
		t.Fatal(err)
	}
	policy := guard.Policy{Curation: []guard.Curation{{Repository: repo.Name, Mode: "enforce", Deny: []string{"restricted"}}}}
	if err = app.assetSvc.SetSupplyPolicy(policy, cfg.DataDir); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newApplicationHandler(cfg, app, nil))
	t.Cleanup(srv.Close)
	status, _, body := auditTestRequest(t, srv, http.MethodPost, "/api/v1/auth/login", "application/json", fmt.Sprintf(`{"username":"web-owner","password":%q}`, auditTestPassword), "")
	if status != http.StatusOK {
		t.Fatal(status)
	}
	session := queryDecode[api.LoginResponse](t, body).Token
	target := "/api/v1/repositories/" + repo.Name + "/content?path=restricted%2Ffile.txt"
	status, _, body = auditTestRequest(t, srv, http.MethodGet, target, "", "", session)
	if status != http.StatusForbidden || !strings.Contains(body, "supply_denied") || strings.Contains(body, payload) {
		t.Fatalf("供应链策略拒绝应返回 403 和统一错误码，实际状态 %d", status)
	}
}
