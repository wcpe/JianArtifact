package httpserver_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/api"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// 用网页上传器生成真实的两套 XML 和校验文件。只放一个嵌套 JAR 无法覆盖元数据误删。
func TestMavenWebUploadDeletePreservesNestedCoordinate(t *testing.T) {
	for _, kind := range []api.AssetOperationTargetType{api.MavenArtifact, api.MavenVersion, api.AssetPath} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			e := newProtocolEnv(t)
			token := e.bootstrapAdmin(t)
			const repo = "mvn-overlap"
			e.createMavenRepo(t, token, repo, "hosted", "", nil)
			upload := func(group, artifact string) []string {
				t.Helper()
				rec := e.mavenUpload(t, token, repo, map[string]string{
					"groupId": group, "artifactId": artifact, "version": "1.0",
				}, artifact+".jar", []byte(artifact))
				var result mavenUploadResp
				if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &result) != nil || len(result.Files) != 9 {
					t.Fatalf("上传 %s 返回 %d：%s", artifact, rec.Code, rec.Body.String())
				}
				return result.Files
			}
			parent := upload("org.example", "parent")
			child := upload("org.example.parent", "child")
			r, err := e.repoRepo.GetByName(repo)
			if err != nil {
				t.Fatal(err)
			}
			before, err := e.assetRepo.ListByRepo(r.ID, "", 30, 0)
			if err != nil || len(before) != 18 {
				t.Fatalf("上传后资产数 %d：%v", len(before), err)
			}
			hashes := map[string]string{}
			for _, a := range before {
				hashes[a.Path] = a.BlobHash
			}

			target := "org/example/parent"
			if kind == api.AssetPath {
				target += "/1.0/parent-1.0.jar"
			}
			var out api.AssetOperationResponse
			status := e.jsonReq(t, http.MethodPost, "/api/v1/repositories/"+repo+"/assets/operations", token, api.AssetOperationRequest{
				Action: api.AssetOperationRequestActionDelete, OverrideReason: "验证坐标隔离",
				Targets: []api.AssetOperationTarget{{Type: kind, Path: target}},
			}, &out)
			if status != http.StatusOK || out.OperationId == "" || out.Affected != len(parent) {
				t.Errorf("删除返回 %d，affected=%d，期望仅变更 %d 项", status, out.Affected, len(parent))
			}
			after, err := e.assetRepo.ListByRepo(r.ID, "", 30, 0)
			if err != nil || len(after) != len(child) {
				t.Errorf("删除后剩余 %d 项，期望 %d：%v", len(after), len(child), err)
			}
			remaining := map[string]string{}
			for _, a := range after {
				remaining[a.Path] = a.BlobHash
			}
			for _, p := range child {
				if hashes[p] == "" || remaining[p] != hashes[p] {
					t.Errorf("非目标资产缺失或摘要变化：%s", p)
					continue
				}
				e.getBody(t, token, repo, p)
			}
			entries, err := e.auditLogs.List(repository.AuditFilter{Action: "asset.delete", Repos: []string{repo}, Limit: 30})
			if err != nil || len(entries) != len(parent) {
				t.Fatalf("删除审计 %d 条，期望 %d：%v", len(entries), len(parent), err)
			}
			want := map[string]bool{}
			for _, p := range parent {
				want[repo+"/"+p] = true
			}
			for _, entry := range entries {
				if !want[entry.EntityKey] || entry.CorrelationID != out.OperationId || entry.Result != "ok" {
					t.Errorf("审计与本次变更不符：%s", entry.EntityKey)
				}
				delete(want, entry.EntityKey)
			}
		})
	}
}
