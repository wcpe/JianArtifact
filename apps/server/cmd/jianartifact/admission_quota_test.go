package main

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/api"
	"github.com/wcpe/jianartifact/apps/server/internal/auditctx"
	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/blobstore"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

const snapshotPath = "com/example/demo/1.0-SNAPSHOT/demo-1.0-20261214.120000-1.pom"

type admissionQuotaApp struct {
	*appServices
	server    *httptest.Server
	token     string
	repo      *repository.Repository
	principal *auth.Principal
	ctx       context.Context
	blobs     *blobstore.Store
}

// 沿用 Maven 发布集成用例的真实凭据、审计、路由和文件存储。
func newAdmissionQuotaApp(t *testing.T, repoLimit, totalLimit int64) *admissionQuotaApp {
	t.Helper()
	cfg, app := newSourceTestApplication(t, "maven")
	app.admission.SetPendingCountLimits(repoLimit, totalLimit)
	if _, _, err := app.authSvc.Bootstrap("quota-admin", auditTestPassword); err != nil {
		t.Fatal(err)
	}
	owner, err := app.userSvc.Create("quota-owner", auditTestPassword, "user")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := app.repoSvc.Create("mvn-quota", "maven", "hosted", "public", "", repository.RepositoryConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.NewAclRepo(app.db).Replace(repo.ID, []repository.Acl{{SubjectID: owner.ID, Action: repository.ActionPublish}}); err != nil {
		t.Fatal(err)
	}
	startTestSecurityAudit(t, app)
	server := httptest.NewServer(newApplicationHandler(cfg, app, nil))
	t.Cleanup(server.Close)
	token, _, err := app.tokenSvc.Create(owner.ID, "mvn-quota-issuer")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPut, "http://localhost/repository/"+repo.Name+"/"+snapshotPath, nil)
	req.RemoteAddr = "127.0.0.1:49153"
	req.Header.Set("Authorization", "Bearer "+token)
	principal, err := auth.NewAuthenticator(app.jwt, app.store).AdmissionPrincipal(req)
	if err != nil {
		t.Fatal(err)
	}
	ctx := auditctx.WithSource(t.Context(), cfg.SourcePolicy.Resolve(req, rand.Text()))
	return &admissionQuotaApp{appServices: app, server: server, token: token, repo: repo, principal: principal, ctx: ctx, blobs: blobstore.NewStore(cfg.BlobDir)}
}

func snapshotPOM() string {
	const pom = `<project xmlns="http://maven.apache.org/POM/4.0.0"><modelVersion>4.0.0</modelVersion><groupId>com.example</groupId><artifactId>demo</artifactId><version>1.0-SNAPSHOT</version></project>`
	return pom + strings.Repeat(" ", 4096-len(pom))
}

func (app *admissionQuotaApp) publishSnapshot(t *testing.T) {
	t.Helper()
	payload := snapshotPOM()
	path := "/repository/" + app.repo.Name + "/" + snapshotPath
	status, _, body := auditTestRequest(t, app.server, http.MethodPut, path, "application/xml", payload, app.token)
	if status != http.StatusCreated {
		t.Fatalf("空出一个名额后 4096 字节快照应发布成功，实际 %d %s", status, body)
	}
	status, _, body = auditTestRequest(t, app.server, http.MethodGet, path, "", "", "")
	if status != http.StatusOK || body != payload {
		t.Fatalf("快照公开读取不符，状态 %d，长度 %d", status, len(body))
	}
}

func TestMavenSnapshotAdmissionScanFailure(t *testing.T) {
	app := newAdmissionQuotaApp(t, 3, 3)
	independent, err := app.admission.Prepare(app.ctx, app.principal, app.repo.ID, "review.pom", "application/xml", strings.NewReader("<project/>"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.Exec(`CREATE TRIGGER fail_scan BEFORE INSERT ON admission_scan_job BEGIN SELECT RAISE(ABORT,'scan_fail'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.admission.Status(app.ctx, app.principal, independent.OperationID); err == nil {
		t.Fatal("独立查询未命中扫描故障")
	}
	status, _, body := auditTestRequest(t, app.server, http.MethodPut, "/repository/"+app.repo.Name+"/"+snapshotPath, "application/xml", snapshotPOM(), app.token)
	if status != http.StatusServiceUnavailable || queryDecode[api.Error](t, body).Error.Code != "admission_unavailable" || strings.Contains(body, "scan_fail") {
		t.Fatalf("同步上传的扫描故障应脱敏，实际 %d %s", status, body)
	}
	if _, err := app.db.Exec(`DROP TRIGGER fail_scan`); err != nil {
		t.Fatal(err)
	}
	var row repository.AdmissionCandidateRow
	if err := app.db.Get(&row, `SELECT * FROM private_admission_candidate WHERE canonical_path=?`, snapshotPath); err != nil {
		t.Fatal(err)
	}
	if row.State != "rejected" || row.TargetVersion != 3 || row.ErrorCode != "" || row.SizeBytes == nil || *row.SizeBytes != 4096 || row.StagedEventID == nil {
		t.Errorf("同步上传的扫描故障应释放名额并保留封存证据，实际 %s 版本 %d 错误码 %q", row.State, row.TargetVersion, row.ErrorCode)
	}
	got, err := app.admission.Status(app.ctx, app.principal, independent.OperationID)
	if err != nil || got.State != "awaiting_review" {
		t.Fatalf("独立封存的候选应仍然可以重试并待审，实际 %s，错误 %v", got.State, err)
	}
	app.publishSnapshot(t)
}

func TestMavenSnapshotAdmissionLastSlot(t *testing.T) {
	app := newAdmissionQuotaApp(t, 1, 1)
	app.publishSnapshot(t)
	var published repository.AdmissionCandidateRow
	if err := app.db.Get(&published, `SELECT * FROM private_admission_candidate WHERE canonical_path=?`, snapshotPath); err != nil {
		t.Fatal(err)
	}
	if published.State != "published" || published.PublishedAssetID == nil || published.SizeBytes == nil || *published.SizeBytes != 4096 {
		t.Fatal("快照未持久绑定实际资产和大小")
	}
	// 迟到的失败通知携带发布前版本，不得覆盖成功提交。
	stale := published
	stale.State, stale.TargetVersion, stale.PublishedAssetID = "awaiting_review", published.TargetVersion-1, nil
	_ = app.admission.AbortIntake(app.ctx, stale)
	got, err := app.admission.Status(app.ctx, app.principal, published.OperationID)
	if err != nil || got.State != "published" || got.TargetVersion != published.TargetVersion || got.PublishedAssetID == nil || *got.PublishedAssetID != *published.PublishedAssetID {
		t.Fatalf("迟到通知改变了已发布候选，状态 %s，错误 %v", got.State, err)
	}
}

func TestMavenSnapshotAdmissionAbort(t *testing.T) {
	app := newAdmissionQuotaApp(t, 1, 1)
	row, err := app.admission.IntakeCandidate(app.ctx, app.principal, app.repo.ID, snapshotPath, "application/xml", strings.NewReader(snapshotPOM()))
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*repository.AdmissionCandidateRow){
		func(r *repository.AdmissionCandidateRow) { r.ActorUserID++ },
		func(r *repository.AdmissionCandidateRow) { r.BootID = "other" },
		func(r *repository.AdmissionCandidateRow) { r.TargetVersion++ },
		func(r *repository.AdmissionCandidateRow) { r.ObjectKey = "other" },
	} {
		wrong := row
		change(&wrong)
		if err := app.admission.AbortIntake(app.ctx, wrong); err == nil {
			t.Fatal("不属于原请求的候选不能被收尾")
		}
	}
	app.freeze.Freeze(time.Time{}, "验证准入失败收尾受冻结保护")
	err = app.admission.AbortIntake(app.ctx, row)
	app.freeze.Unfreeze()
	if !errors.Is(err, domain.ErrWriteFrozen) {
		t.Fatalf("冻结应阻止失败收尾，实际 %v", err)
	}
	ctx, cancel := context.WithCancel(app.ctx)
	cancel()
	if err := app.admission.AbortIntake(ctx, row); err != nil {
		t.Fatal(err)
	}
	got, err := app.admission.Status(app.ctx, app.principal, row.OperationID)
	if err != nil || got.State != "rejected" || got.TargetVersion != row.TargetVersion+1 || got.ErrorCode != "" || got.ManifestDigest == nil || *got.ManifestDigest != *row.ManifestDigest {
		t.Fatalf("已取消请求应保留原清单并仅推进一次，状态 %s，错误 %v", got.State, err)
	}
	if err := app.blobs.VerifyRegisteredPrivateCandidate(app.ctx, row.ObjectKey, *row.BlobHash, *row.SizeBytes); err != nil {
		t.Fatalf("失败收尾未保留私有字节，错误 %v", err)
	}
	app.publishSnapshot(t)
}

func TestMavenSnapshotAdmissionFull(t *testing.T) {
	app := newAdmissionQuotaApp(t, 1, 1)
	other, err := app.repoSvc.Create("mvn-other", "maven", "hosted", "public", "", repository.RepositoryConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.NewAclRepo(app.db).Replace(other.ID, []repository.Acl{{SubjectID: app.principal.UserID, Action: repository.ActionPublish}}); err != nil {
		t.Fatal(err)
	}
	// 两个接收请求同时争抢最后一个名额。先登记者停住，后者应在读取请求体前被拒绝。
	ctx, cancel := context.WithCancel(app.ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	start := make(chan struct{})
	registered := make(chan string, 2)
	done := make(chan error, 2)
	for _, path := range []string{"held-a.pom", "held-b.pom"} {
		wg.Go(func() {
			<-start
			body := strings.NewReader(snapshotPOM())
			_, err := app.admission.Prepare(ctx, app.principal, app.repo.ID, path, "application/xml", body, func(id string) {
				registered <- id
				<-ctx.Done()
			})
			if body.Len() != 4096 {
				t.Error("被拒或取消的接收不应读取请求体")
			}
			done <- err
		})
	}
	close(start)
	var op string
	for range 2 {
		select {
		case id := <-registered:
			if op != "" {
				t.Fatal("两个请求同时取得了最后一个名额")
			}
			op = id
		case err := <-done:
			var limit *domain.AdmissionLimitError
			if !errors.As(err, &limit) || !errors.Is(err, domain.ErrAdmissionLimit) || limit.Dimension != "count" || limit.Scope != "repo" || limit.Current != 1 || limit.Limit != 1 {
				t.Fatalf("争抢失败应返回单仓条数详情，实际 %v", err)
			}
		}
	}
	if op == "" {
		t.Fatal("空仓应有一个接收成功登记")
	}
	for _, tc := range []struct{ repo, scope string }{{app.repo.Name, "单仓库"}, {other.Name, "全实例"}} {
		for range 2 {
			status, _, body := auditTestRequest(t, app.server, http.MethodPut, "/repository/"+tc.repo+"/"+snapshotPath, "application/xml", snapshotPOM(), app.token)
			if status != http.StatusRequestEntityTooLarge || queryDecode[api.Error](t, body).Error.Code != "admission_limit" || !strings.Contains(body, tc.scope+"待审条数已达上限（当前 1 条，上限 1 条）") {
				t.Errorf("%s配额应返回带实际占用的 413，实际 %d %s", tc.scope, status, body)
			}
		}
	}
	var count int
	if err := app.db.Get(&count, `SELECT COUNT(*) FROM private_admission_candidate`); err != nil || count != 1 {
		t.Errorf("超限请求不应新增候选，实际 %d，错误 %v", count, err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("接收取消应保留原始错误，实际 %v", err)
	}
	var row repository.AdmissionCandidateRow
	if err := app.db.Get(&row, `SELECT * FROM private_admission_candidate WHERE operation_id=?`, op); err != nil {
		t.Fatal(err)
	}
	if row.State != "rejected" || row.TargetVersion != 2 || row.ErrorCode != "" || row.StagedEventID != nil {
		t.Errorf("取消后应立即归还名额并保留登记，实际 %s 版本 %d 错误码 %q", row.State, row.TargetVersion, row.ErrorCode)
	}
	app.publishSnapshot(t)
}
