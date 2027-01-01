package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

func TestAdmissionUnverifiedArchiveNeverPublished(t *testing.T) {
	cfg, app := newSourceTestApplication(t, "raw")
	_, _, err := app.authSvc.Bootstrap("scan-owner", auditTestPassword)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := app.repoSvc.Create("scan-raw", "raw", "hosted", "public", "", repository.RepositoryConfig{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newApplicationHandler(cfg, app, nil))
	defer srv.Close()
	path := "/repository/" + repo.Name + "/fixture.bin"
	req, err := http.NewRequest(http.MethodPut, srv.URL+path, strings.NewReader("PK\x03\x04incomplete"))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("scan-owner", auditTestPassword)
	r, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode < 400 {
		t.Fatalf("归档未经隔离完整检查即发布，状态 %d", r.StatusCode)
	}
	status, _, _ := auditTestRequest(t, srv, http.MethodGet, path, "", "", "")
	if status != http.StatusNotFound {
		t.Fatalf("未通过检测的对象可读：%d", status)
	}
}

// 测试二进制与正式命令共用相同的隔离入口，不让子进程递归执行套件。
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "scan-worker" {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestAdmissionReviewIsPrivate(t *testing.T) {
	cfg, app := newSourceTestApplication(t, "raw")
	if _, _, err := app.authSvc.Bootstrap("review-owner", auditTestPassword); err != nil {
		t.Fatal(err)
	}
	repo, err := app.repoSvc.Create("review-raw", "raw", "hosted", "public", "", repository.RepositoryConfig{})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newApplicationHandler(cfg, app, nil))
	defer srv.Close()
	path := "/repository/" + repo.Name + "/private.txt"
	req, err := http.NewRequest(http.MethodPut, srv.URL+path, strings.NewReader(strings.Repeat("a", 32762)+"_authToken=mock-only"))
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth("review-owner", auditTestPassword)
	r, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != 409 || r.Header.Get("X-Admission-Operation-ID") == "" {
		t.Fatalf("风险材料必须待审且返回关联标识，实际 %d", r.StatusCode)
	}
	status, _, _ := auditTestRequest(t, srv, http.MethodGet, path, "", "", "")
	if status != 404 {
		t.Fatalf("待审对象可读：%d", status)
	}
	var findings string
	if e := app.db.Get(&findings, "SELECT findings FROM admission_scan_fact WHERE verdict='pending_review'"); e != nil || !strings.Contains(findings, "sensitive_material") || strings.Contains(findings, "mock-only") {
		t.Fatalf("未写脱敏证据：%v", e)
	}
}
