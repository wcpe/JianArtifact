package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// snapshotPOMFor 生成坐标与路径一致的快照 POM（与 snapshotPOM 同样补齐到 4096 字节，
// 使不同 artifact 的内容不相同，避免内容寻址去重掩盖并发写入）。
func snapshotPOMFor(artifactID string) string {
	pom := fmt.Sprintf(`<project xmlns="http://maven.apache.org/POM/4.0.0"><modelVersion>4.0.0</modelVersion><groupId>com.example</groupId><artifactId>%s</artifactId><version>1.0-SNAPSHOT</version></project>`, artifactID)
	return pom + strings.Repeat(" ", 4096-len(pom))
}

// admissionPutRaw 与 auditTestRequest 走同一组请求头，但不在 goroutine 内调 t.Fatal：
// 并发用例里任何 t.Fatal 都只会终止那一个 goroutine，错误必须随结果带回主测试。
func admissionPutRaw(app *admissionQuotaApp, path, body string) (int, string) {
	req, err := http.NewRequest(http.MethodPut, app.server.URL+path, strings.NewReader(body))
	if err != nil {
		return -1, err.Error()
	}
	req.Header.Set("Content-Type", "application/xml")
	req.Header.Set("X-Forwarded-For", "203.0.113.31, 192.0.2.11")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("Authorization", "Bearer "+app.token)
	resp, err := app.server.Client().Do(req)
	if err != nil {
		return -1, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return -1, err.Error()
	}
	return resp.StatusCode, string(data)
}

// 多模块 SNAPSHOT 发布的并发洪峰（生产实测单秒 20~30 个 PUT）不应再被准入闸门
// 整批打成 503：旧实现接收/核验容量只有 4/2 且满载立即失败，整条 Gradle 构建随之失败。
// 本用例在真实 HTTP 栈 + 真实 SQLite + 真实 blob 存储上发起 32 个并发 PUT，
// 断言全部 201——容量与有界等待任一环节回退都会在这里复现 503。
func TestMavenSnapshotConcurrentPublish(t *testing.T) {
	app := newAdmissionQuotaApp(t, 64, 64)
	const total = 32

	type result struct {
		path   string
		status int
		body   string
	}
	results := make(chan result, total)
	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := fmt.Sprintf("demo%d", i)
			rel := fmt.Sprintf("com/example/%s/1.0-SNAPSHOT/%s-1.0-20261214.120000-1.pom", name, name)
			path := "/repository/" + app.repo.Name + "/" + rel
			status, body := admissionPutRaw(app, path, snapshotPOMFor(name))
			results <- result{path: path, status: status, body: body}
		}(i)
	}
	wg.Wait()
	close(results)

	failed := 0
	for r := range results {
		if r.status != http.StatusCreated {
			failed++
			t.Errorf("并发 PUT %s 返回 %d：%s", r.path, r.status, r.body)
		}
	}
	if failed > 0 {
		t.Fatalf("%d/%d 个并发 PUT 未发布成功", failed, total)
	}

	// 抽查一个已发布路径确实可读，确认 201 不是空转。
	path := "/repository/" + app.repo.Name + "/com/example/demo0/1.0-SNAPSHOT/demo0-1.0-20261214.120000-1.pom"
	status, _, body := auditTestRequest(t, app.server, http.MethodGet, path, "", "", "")
	if status != http.StatusOK || body != snapshotPOMFor("demo0") {
		t.Fatalf("并发发布后公开读取不符，状态 %d，长度 %d", status, len(body))
	}
}
