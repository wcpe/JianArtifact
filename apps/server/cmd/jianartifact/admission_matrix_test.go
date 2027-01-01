package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/auditctx"
	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/contentscan"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// 在每个格式的共同准入边界注入扫描故障。原生协议的提交和索引行为另由各自的端到端用例覆盖。
func TestAdmissionFormatFailureMatrix(t *testing.T) {
	cfg, app := newSourceTestApplication(t, "raw,maven,npm,cargo,nuget,pypi,docker")
	if _, _, e := app.authSvc.Bootstrap("matrix-admin", auditTestPassword); e != nil {
		t.Fatal(e)
	}
	srv := httptest.NewServer(newApplicationHandler(cfg, app, nil))
	defer srv.Close()
	status, _, body := auditTestRequest(t, srv, http.MethodPost, "/api/v1/auth/login", "application/json", fmt.Sprintf(`{"username":"matrix-admin","password":%q}`, auditTestPassword), "")
	if status != http.StatusOK {
		t.Fatalf("登录失败 %d", status)
	}
	token := queryDecode[struct {
		Token string `json:"token"`
	}](t, body).Token
	req := httptest.NewRequest(http.MethodPost, "http://localhost/test", nil)
	req.RemoteAddr = "127.0.0.1:49153"
	req.Header.Set("Authorization", "Bearer "+token)
	principal, err := auth.NewAuthenticator(app.jwt, app.store).AdmissionPrincipal(req)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zipWriter := zip.NewWriter(&buf)
	entry, err := zipWriter.Create("fixture.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(entry, "harmless"); err != nil {
		t.Fatal(err)
	}
	if err = zipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	parse := func(_ context.Context, r io.Reader, n int64) ([]byte, error) {
		var out bytes.Buffer
		err := contentscan.Worker(r, &out, n)
		return out.Bytes(), err
	}
	for _, format := range []string{"raw", "maven", "npm", "cargo", "nuget", "pypi", "docker"} {
		t.Run(format, func(t *testing.T) {
			repo, e := app.repoSvc.Create("matrix-"+format, format, "hosted", "private", "", repository.RepositoryConfig{})
			if e != nil {
				t.Fatal(e)
			}
			intake := func(data []byte) (repository.AdmissionCandidateRow, error) {
				ctx := auditctx.WithSource(t.Context(), cfg.SourcePolicy.Resolve(req, rand.Text()))
				return app.admission.IntakeCandidate(ctx, principal, repo.ID, "pkg/payload", "application/octet-stream", bytes.NewReader(data))
			}
			for _, failure := range []error{context.DeadlineExceeded, contentscan.ErrBlocked} {
				app.admission.SetScanRunner(func(context.Context, io.Reader, int64) ([]byte, error) { return nil, failure })
				if _, e = intake(buf.Bytes()); !errors.Is(e, domain.ErrAdmissionUnavailable) {
					t.Fatalf("隔离失败仍准入 %v", e)
				}
			}
			app.admission.SetScanRunner(parse)
			var pending *domain.ReviewRequired
			if _, e = intake([]byte("_authToken=mock-only")); !errors.As(e, &pending) || pending.OperationID == "" {
				t.Fatalf("待审必须保留关联操作 %v", e)
			}
			if _, e = intake(buf.Bytes()[:10]); !errors.Is(e, domain.ErrAdmissionIntegrityRejected) {
				t.Fatalf("受损对象不能重试放行 %v", e)
			}
			row, e := intake(buf.Bytes())
			if e != nil {
				t.Fatal(e)
			}
			rc, _, e := app.admission.PromoteBytes(t.Context(), row)
			if e != nil {
				t.Fatal(e)
			}
			_ = rc.Close()
			if _, e = app.db.Exec("UPDATE admission_scan_job SET rules_version='old' WHERE operation_id=?", row.OperationID); e != nil {
				t.Fatal(e)
			}
			if _, _, e = app.admission.PromoteBytes(t.Context(), row); e == nil {
				t.Fatal("规则过期后旧回执仍可提升")
			}
			var count int
			if e = app.db.Get(&count, "SELECT COUNT(*) FROM asset WHERE repository_id=?", repo.ID); e != nil || count != 0 {
				t.Fatalf("检测或预备提升阶段出现公开资产 %d %v", count, e)
			}
		})
	}
}
