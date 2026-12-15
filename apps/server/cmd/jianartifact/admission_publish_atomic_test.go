package main

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/blobstore"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

const failCandidatePublish = `CREATE TRIGGER fail_admission_publish BEFORE UPDATE OF state ON private_admission_candidate
	WHEN NEW.state='published' BEGIN SELECT RAISE(ABORT, 'injected-admission-publish'); END`

const failCandidateOpen = `CREATE TRIGGER fail_admission_publish AFTER UPDATE OF state ON private_admission_candidate
	WHEN NEW.state='awaiting_review' BEGIN UPDATE private_admission_candidate SET blob_hash=lower(hex(zeroblob(32))) WHERE operation_id=NEW.operation_id; END`

// 延迟外键让真实完成事务在提交时才报错。回执回退到可进入完成事务的 prepared，
// 使协调器回读时既不能确认已提交，也不能凭 staged 确认未提交。
var unknownAssetCommit = []string{
	`CREATE TABLE fail_commit (id TEXT REFERENCES asset_mutation(id) DEFERRABLE INITIALLY DEFERRED)`,
	`CREATE TRIGGER obscure_receipt AFTER UPDATE OF status ON asset_mutation WHEN NEW.status='staged'
	BEGIN UPDATE asset_mutation SET status='prepared' WHERE id=NEW.id; END`,
	`CREATE TRIGGER fail_completion AFTER UPDATE OF status ON asset_mutation WHEN NEW.status='completed'
	BEGIN INSERT INTO fail_commit VALUES ('missing-operation'); END`,
}

func TestMavenAdmissionPublishAtomic(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trigger string
	}{
		{"覆盖写关联真实资产", ""},
		{"标记失败后回滚并重试", failCandidatePublish},
		{"预留失败后释放候选", `CREATE TRIGGER fail_admission_publish BEFORE INSERT ON quota_reservation
			BEGIN SELECT RAISE(ABORT, 'injected-reserve'); END`},
		{"打开封存内容失败后释放预留和候选", failCandidateOpen},
		{"完成前候选已过期", `CREATE TRIGGER fail_admission_publish AFTER INSERT ON asset
			BEGIN UPDATE private_admission_candidate SET expires_unix=1 WHERE state='awaiting_review'; END`},
		{"完成前候选版本已变更", `CREATE TRIGGER fail_admission_publish AFTER INSERT ON asset
			BEGIN UPDATE private_admission_candidate SET target_version=target_version+1 WHERE state='awaiting_review'; END`},
		{"实际写入与封存摘要不符", `CREATE TRIGGER fail_admission_publish AFTER INSERT ON asset
			BEGIN UPDATE asset SET blob_hash=lower(hex(zeroblob(32))) WHERE id=NEW.id; END`},
		{"额度结算失败时回滚发布标记", `CREATE TRIGGER fail_admission_publish BEFORE UPDATE OF settled_at ON quota_reservation
			BEGIN SELECT RAISE(ABORT, 'injected-settle'); END`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, app := newSourceTestApplication(t, "maven")
			if _, _, err := app.authSvc.Bootstrap("mvn-adm", auditTestPassword); err != nil {
				t.Fatal(err)
			}
			owner, err := app.userSvc.Create("mvn-owner", auditTestPassword, "user")
			if err != nil {
				t.Fatal(err)
			}
			repo, err := app.repoSvc.Create("mvn-adm-hosted", "maven", "hosted", "public", "", repository.RepositoryConfig{})
			if err != nil {
				t.Fatal(err)
			}
			if err := repository.NewAclRepo(app.db).Replace(repo.ID, []repository.Acl{{SubjectID: owner.ID, Action: repository.ActionPublish}}); err != nil {
				t.Fatal(err)
			}
			if err := app.securityAudit.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(newApplicationHandler(cfg, app, nil))
			t.Cleanup(server.Close)
			token, _, err := app.tokenSvc.Create(owner.ID, "mvn-issuer")
			if err != nil {
				t.Fatal(err)
			}
			const path = "com/example/demo/1.0-SNAPSHOT/demo-1.0-20261214.090000-1.jar"
			url := "/repository/" + repo.Name + "/" + path
			content := strings.Repeat("maven-01", 512)
			// 仅允许一次发布，失败后必须能用相同配额重试。
			if _, err := app.db.Exec(`INSERT INTO publish_policy(user_id,repository_id,max_assets_hour,max_bytes_day,max_file_bytes) VALUES(?,?,1,?,?)`, owner.ID, repo.ID, len(content), len(content)); err != nil {
				t.Fatal(err)
			}
			put := func() int {
				status, _, _ := auditTestRequest(t, server, http.MethodPut, url, "application/java-archive", content, token)
				return status
			}
			if tc.trigger == "" {
				// 让目标行号既不是首行也不是最后一行，覆盖后必须引用真实行号。
				for _, seed := range []string{path + ".md5", path, path + ".sha1"} {
					if _, err := app.assetSvc.Put(repo.Name, seed, strings.NewReader("旧内容"), "text/plain"); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				if _, err := app.db.Exec(tc.trigger); err != nil {
					t.Fatal(err)
				}
				if status := put(); status < http.StatusBadRequest {
					t.Errorf("故障注入后仍返回 %d", status)
				}
				var closed int
				if err := app.db.Get(&closed, `SELECT count(*) FROM private_admission_candidate WHERE state IN ('rejected','expired') AND published_asset_id IS NULL`); err != nil || closed != 1 {
					t.Errorf("本次候选未关闭：%d / %v", closed, err)
				}
				for _, query := range []string{
					`SELECT count(*) FROM asset`,
					`SELECT count(*) FROM security_event WHERE event_type='asset.change_committed'`,
					`SELECT count(*) FROM quota_usage`,
					`SELECT count(*) FROM quota_reservation`,
					`SELECT count(*) FROM private_admission_candidate WHERE state IN ('receiving','staged','awaiting_review','published') OR published_asset_id IS NOT NULL`,
				} {
					var count int
					if err := app.db.Get(&count, query); err != nil || count != 0 {
						t.Errorf("失败后有残留：%s → %d / %v", query, count, err)
					}
				}
				if status, _, _ := auditTestRequest(t, server, http.MethodGet, url, "", "", ""); status != http.StatusNotFound {
					t.Errorf("未提交资产应不可见，实际状态 %d", status)
				}
				if _, err := app.db.Exec(`DROP TRIGGER fail_admission_publish`); err != nil {
					t.Fatal(err)
				}
			}
			if status := put(); status != http.StatusCreated {
				t.Fatalf("正常发布应返回 201，实际状态 %d", status)
			}
			var committed int
			if err := app.db.Get(&committed, `SELECT count(*) FROM security_event WHERE event_type='asset.change_committed'`); err != nil || committed != 1 {
				t.Errorf("发布成功事件数不符：%d / %v", committed, err)
			}
			var storedID, publishedID int64
			if err := app.db.QueryRow(`SELECT a.id,c.published_asset_id FROM asset a JOIN private_admission_candidate c
				ON c.repository_id=a.repository_id AND c.canonical_path=a.path AND c.blob_hash=a.blob_hash AND c.size_bytes=a.size
				WHERE a.repository_id=? AND a.path=? AND c.actor_user_id=? AND c.state='published'`, repo.ID, path, owner.ID).Scan(&storedID, &publishedID); err != nil {
				t.Fatal(err)
			}
			if storedID <= 0 || publishedID != storedID {
				t.Errorf("候选关联资产号 %d，实际资产号 %d", publishedID, storedID)
			}
			if status, _, body := auditTestRequest(t, server, http.MethodGet, url, "", "", ""); status != http.StatusOK || body != content {
				t.Errorf("发布后读取不符，状态 %d，长度 %d", status, len(body))
			}
		})
	}
}

type mavenWebUploadFixture struct {
	app     *appServices
	server  *httptest.Server
	token   string
	repo    *repository.Repository
	blobDir string
}

const mavenWebMainPath = "com/example/app/1.0.0/app-1.0.0.jar"

func mavenWebBatchPaths() []string {
	return []string{
		mavenWebMainPath, mavenWebMainPath + ".md5", mavenWebMainPath + ".sha1",
		"com/example/app/1.0.0/app-1.0.0.pom", "com/example/app/1.0.0/app-1.0.0.pom.md5", "com/example/app/1.0.0/app-1.0.0.pom.sha1",
		"com/example/app/maven-metadata.xml", "com/example/app/maven-metadata.xml.md5", "com/example/app/maven-metadata.xml.sha1",
	}
}

func newMavenWebUploadFixture(t *testing.T) *mavenWebUploadFixture {
	t.Helper()
	cfg, app := newSourceTestApplication(t, "maven")
	if _, _, err := app.authSvc.Bootstrap("web-adm", auditTestPassword); err != nil {
		t.Fatal(err)
	}
	owner, err := app.userSvc.Create("web-owner", auditTestPassword, "user")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := app.repoSvc.Create("mvn-web-hosted", "maven", "hosted", "public", "", repository.RepositoryConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.NewAclRepo(app.db).Replace(repo.ID, []repository.Acl{{SubjectID: owner.ID, Action: repository.ActionPublish}}); err != nil {
		t.Fatal(err)
	}
	startTestSecurityAudit(t, app)
	server := httptest.NewServer(newApplicationHandler(cfg, app, nil))
	t.Cleanup(server.Close)
	token, _, err := app.tokenSvc.Create(owner.ID, "web-issuer")
	if err != nil {
		t.Fatal(err)
	}
	return &mavenWebUploadFixture{app: app, server: server, token: token, repo: repo, blobDir: cfg.BlobDir}
}

func postMavenUpload(t *testing.T, f *mavenWebUploadFixture, content string) (int, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range map[string]string{"groupId": "com.example", "artifactId": "app", "version": "1.0.0", "packaging": "jar"} {
		if err := w.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	fw, err := w.CreateFormFile("file", "app-1.0.0.jar")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, f.server.URL+"/api/v1/repositories/"+f.repo.Name+"/maven-upload", &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+f.token)
	resp, err := f.server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

func countMavenUploadAudit(t *testing.T, f *mavenWebUploadFixture, result string) int {
	t.Helper()
	var count int
	if err := f.app.db.Get(&count, `SELECT count(*) FROM audit_log WHERE action='asset.put' AND repo=? AND result=?`, f.repo.Name, result); err != nil {
		t.Fatalf("统计审计行：%v", err)
	}
	return count
}

func assertMavenUploadUnpublished(t *testing.T, f *mavenWebUploadFixture) {
	t.Helper()
	var closed int
	if err := f.app.db.Get(&closed, `SELECT count(*) FROM private_admission_candidate WHERE state='rejected' AND published_asset_id IS NULL`); err != nil || closed != 1 {
		t.Errorf("本次候选未关闭：%d / %v", closed, err)
	}
	for _, query := range []string{
		`SELECT count(*) FROM asset`,
		`SELECT count(*) FROM private_admission_candidate WHERE state NOT IN ('rejected','expired') OR published_asset_id IS NOT NULL`,
	} {
		var count int
		if err := f.app.db.Get(&count, query); err != nil || count != 0 {
			t.Errorf("失败后有残留：%s → %d / %v", query, count, err)
		}
	}
	if got := countMavenUploadAudit(t, f, "ok"); got != 0 {
		t.Errorf("失败时不应记录成功发布审计：%d", got)
	}
	if status, _, _ := auditTestRequest(t, f.server, http.MethodGet, "/repository/"+f.repo.Name+"/"+mavenWebMainPath, "", "", ""); status != http.StatusNotFound {
		t.Errorf("未提交资产应不可见，实际状态 %d", status)
	}
}

func assertMavenUploadPublished(t *testing.T, f *mavenWebUploadFixture, content string) {
	t.Helper()
	var storedID, publishedID int64
	if err := f.app.db.QueryRow(`SELECT a.id, c.published_asset_id FROM asset a JOIN private_admission_candidate c
		ON c.repository_id=a.repository_id AND c.canonical_path=a.path AND c.blob_hash=a.blob_hash AND c.size_bytes=a.size
		WHERE a.repository_id=? AND a.path=? AND c.state='published'`, f.repo.ID, mavenWebMainPath).Scan(&storedID, &publishedID); err != nil {
		t.Fatal(err)
	}
	if storedID <= 0 || publishedID != storedID {
		t.Errorf("候选关联资产号 %d，实际资产号 %d", publishedID, storedID)
	}
	if status, _, body := auditTestRequest(t, f.server, http.MethodGet, "/repository/"+f.repo.Name+"/"+mavenWebMainPath, "", "", ""); status != http.StatusOK || body != content {
		t.Errorf("发布后读取不符：%d，长度 %d", status, len(body))
	}
}

// TestMavenWebUploadAdmissionPublishAtomic 管理端表单的主文件候选必须与整批资产同事务提交。
func TestMavenWebUploadAdmissionPublishAtomic(t *testing.T) {
	t.Run("覆盖写关联主文件真实行号且整批审计", func(t *testing.T) {
		f := newMavenWebUploadFixture(t)
		// 让主文件行号既不是首行也不是最后一行，覆盖后必须引用真实行号。
		for _, seed := range []string{"com/example/other/0.9/other-0.9.jar", mavenWebMainPath, mavenWebMainPath + ".sha1"} {
			if _, err := f.app.assetSvc.Put(f.repo.Name, seed, strings.NewReader("旧内容"), "text/plain"); err != nil {
				t.Fatal(err)
			}
		}
		var seededID int64
		if err := f.app.db.Get(&seededID, `SELECT id FROM asset WHERE repository_id=? AND path=?`, f.repo.ID, mavenWebMainPath); err != nil {
			t.Fatal(err)
		}
		if seededID <= 1 {
			t.Fatalf("主文件预置行号应非首行，实际 %d", seededID)
		}
		content := "web-release-jar-payload"
		if status, body := postMavenUpload(t, f, content); status != http.StatusCreated {
			t.Fatalf("表单上传状态 %d：%s", status, body)
		}
		for _, p := range mavenWebBatchPaths() {
			var count int
			if err := f.app.db.Get(&count, `SELECT count(*) FROM asset WHERE repository_id=? AND path=?`, f.repo.ID, p); err != nil || count != 1 {
				t.Errorf("整批资产缺失：%s → %d / %v", p, count, err)
			}
		}
		var storedID, publishedID int64
		if err := f.app.db.QueryRow(`SELECT a.id, c.published_asset_id FROM asset a JOIN private_admission_candidate c
			ON c.repository_id=a.repository_id AND c.canonical_path=a.path AND c.blob_hash=a.blob_hash AND c.size_bytes=a.size
			WHERE a.repository_id=? AND a.path=? AND c.state='published'`, f.repo.ID, mavenWebMainPath).Scan(&storedID, &publishedID); err != nil {
			t.Fatal(err)
		}
		if storedID != seededID || publishedID != storedID {
			t.Errorf("主文件应沿用原行号 %d，实际 %d，候选关联 %d", seededID, storedID, publishedID)
		}
		var candidateTotal, otherCandidates int
		if err := f.app.db.Get(&candidateTotal, `SELECT count(*) FROM private_admission_candidate`); err != nil || candidateTotal != 1 {
			t.Errorf("应仅主文件生成一个候选：%d / %v", candidateTotal, err)
		}
		if err := f.app.db.Get(&otherCandidates, `SELECT count(*) FROM private_admission_candidate WHERE canonical_path<>?`, mavenWebMainPath); err != nil || otherCandidates != 0 {
			t.Errorf("派生文件不应生成候选：%d / %v", otherCandidates, err)
		}
		if got := countMavenUploadAudit(t, f, "ok"); got != len(mavenWebBatchPaths()) {
			t.Errorf("整批成功审计行数 %d，期望 %d", got, len(mavenWebBatchPaths()))
		}
		for _, p := range []string{"com/example/app/1.0.0/app-1.0.0.pom", "com/example/app/maven-metadata.xml"} {
			if status, _, _ := auditTestRequest(t, f.server, http.MethodGet, "/repository/"+f.repo.Name+"/"+p, "", "", ""); status != http.StatusOK {
				t.Errorf("整批派生资产应可读取：%s → %d", p, status)
			}
		}
		if status, _, body := auditTestRequest(t, f.server, http.MethodGet, "/repository/"+f.repo.Name+"/"+mavenWebMainPath, "", "", ""); status != http.StatusOK || body != content {
			t.Errorf("发布后读取不符：%d，长度 %d", status, len(body))
		}
	})

	for _, tc := range []struct {
		name    string
		trigger string
	}{
		{"主文件标记失败整批回滚", failCandidatePublish},
		{"打开封存字节失败释放候选", failCandidateOpen},
		{"发布前资产登记失败释放候选", `CREATE TRIGGER fail_admission_publish BEFORE INSERT ON asset_mutation BEGIN SELECT RAISE(ABORT, 'injected-mutation'); END`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMavenWebUploadFixture(t)
			if _, err := f.app.db.Exec(tc.trigger); err != nil {
				t.Fatal(err)
			}
			content := "web-release-jar-payload"
			if status, body := postMavenUpload(t, f, content); status < http.StatusBadRequest {
				t.Fatalf("故障注入后仍返回 %d：%s", status, body)
			}
			assertMavenUploadUnpublished(t, f)
			if _, err := f.app.db.Exec(`DROP TRIGGER fail_admission_publish`); err != nil {
				t.Fatal(err)
			}
			if status, body := postMavenUpload(t, f, content); status != http.StatusCreated {
				t.Fatalf("重试应返回 201，实际 %d：%s", status, body)
			}
			assertMavenUploadPublished(t, f, content)
		})
	}

	t.Run("提交结果未知保留候选与恢复材料", func(t *testing.T) {
		f := newMavenWebUploadFixture(t)
		for _, stmt := range unknownAssetCommit {
			if _, err := f.app.db.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
		if status, body := postMavenUpload(t, f, "web-unknown-payload"); status < http.StatusBadRequest {
			t.Fatalf("提交结果未知不应返回成功：%d：%s", status, body)
		}
		var state string
		var publishedID *int64
		if err := f.app.db.QueryRow(`SELECT state,published_asset_id FROM private_admission_candidate`).Scan(&state, &publishedID); err != nil {
			t.Fatal(err)
		}
		if state != "awaiting_review" || publishedID != nil {
			t.Errorf("未决时不得否决或发布候选：%s / %v", state, publishedID)
		}
		var count int
		if err := f.app.db.Get(&count, `SELECT count(*) FROM asset`); err != nil || count != 0 {
			t.Errorf("未决事务不应公开资产：%d / %v", count, err)
		}
		if err := f.app.db.Get(&count, `SELECT count(*) FROM audit_log WHERE action='asset.put' AND repo=?`, f.repo.Name); err != nil || count != 0 {
			t.Errorf("未决时不应记录成功或失败发布审计：%d / %v", count, err)
		}
		var objectKey, blobHash string
		var size int64
		if err := f.app.db.QueryRow(`SELECT object_key,blob_hash,size_bytes FROM private_admission_candidate`).Scan(&objectKey, &blobHash, &size); err != nil {
			t.Fatal(err)
		}
		store := blobstore.NewStore(f.blobDir)
		if err := store.VerifyRegisteredPrivateCandidate(t.Context(), objectKey, blobHash, size); err != nil {
			t.Errorf("封存候选材料应保留：%v", err)
		}
		if !store.Exists(blobHash) {
			t.Errorf("暂存内容应保留供恢复")
		}
		if status, _, _ := auditTestRequest(t, f.server, http.MethodGet, "/repository/"+f.repo.Name+"/"+mavenWebMainPath, "", "", ""); status != http.StatusNotFound {
			t.Errorf("未提交资产应不可见，实际状态 %d", status)
		}
	})
}
