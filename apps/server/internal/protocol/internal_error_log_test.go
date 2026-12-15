package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/domain"
)

// 本文件覆盖「未映射错误折叠成 5xx」时的可观测性契约：响应码与文案不变，
// 但必须同时在服务端日志里留下错误值与请求定位信息（本次修复的缺口）。

// newProtocolErrContext 构造带请求的 gin 测试上下文，供直测错误映射出口使用。
func newProtocolErrContext(method, target string) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(method, target, nil)
	return c, rec
}

// captureProtocolLog 把标准库日志桥接到缓冲区，返回缓冲区供断言，用例结束后恢复原输出。
func captureProtocolLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	previous := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(previous) })
	return buf
}

// TestLogInternalErrorRedactsDiagnosticFields 确认原生协议的诊断与管理 API
// 同样脱敏，且多行错误不会切断当前日志记录。
func TestLogInternalErrorRedactsDiagnosticFields(t *testing.T) {
	logs := captureProtocolLog(t)
	c, rec := newProtocolErrContext(http.MethodGet, "/repository/raw/demo/a.bin")
	writeAssetErr(c, errors.New("读取失败\npassword: placeholder-value"))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("脱敏不应改变响应码，实际为 %d", rec.Code)
	}
	got := strings.TrimSpace(logs.String())
	if !strings.Contains(got, "读取失败") || strings.Contains(got, "placeholder-value") || strings.Contains(got, "\n") {
		t.Fatalf("诊断应保留场景并保持单行，实际为 %q", got)
	}
}

// TestWriteAssetErrLogsUnmappedError 未映射的领域错误是 protocol 层 500 的唯一出口：
// 对外仍是 500 + internal + "内部错误"（零变化），对内必须记下错误值、方法、路径；
// 已映射错误（404/502 等）属正常拒绝，不产生内部错误日志。
func TestWriteAssetErrLogsUnmappedError(t *testing.T) {
	unmapped := errors.New("回源响应体解析失败：unexpected EOF")
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantLogged bool
	}{
		{name: "未映射错误记日志", err: unmapped, wantStatus: http.StatusInternalServerError, wantCode: "internal", wantLogged: true},
		{name: "不存在不记日志", err: domain.ErrNotFound, wantStatus: http.StatusNotFound, wantCode: "not_found"},
		{name: "回源失败不记日志", err: domain.ErrUpstream, wantStatus: http.StatusBadGateway, wantCode: "upstream_error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureProtocolLog(t)
			c, rec := newProtocolErrContext(http.MethodGet, "/repository/raw/demo/a.bin")
			writeAssetErr(c, tc.err)

			if rec.Code != tc.wantStatus {
				t.Fatalf("状态码应为 %d，得 %d", tc.wantStatus, rec.Code)
			}
			var body struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("解析响应体失败：%v（原始内容 %q）", err, rec.Body.String())
			}
			if body.Error.Code != tc.wantCode {
				t.Fatalf("错误码应为 %q，得 %q", tc.wantCode, body.Error.Code)
			}

			logged := logs.String()
			if !tc.wantLogged {
				if strings.Contains(logged, "协议层内部错误") {
					t.Fatalf("已映射错误不应产生内部错误日志，得 %q", logged)
				}
				return
			}
			if !strings.Contains(logged, "协议层内部错误") {
				t.Fatalf("未映射错误必须记内部错误日志，得 %q", logged)
			}
			for _, want := range []string{unmapped.Error(), http.MethodGet, "/repository/raw/demo/a.bin"} {
				if !strings.Contains(logged, want) {
					t.Fatalf("日志应包含 %q，得 %q", want, logged)
				}
			}
		})
	}
}

// TestWriteRawDeleteErrorLogsUnmappedError 删除路径的 500 兜底与 writeAssetErr 同口径：
// 记错误值，且响应仍带 operationId（排障追踪标识不因本次改动丢失）。
func TestWriteRawDeleteErrorLogsUnmappedError(t *testing.T) {
	logs := captureProtocolLog(t)
	c, rec := newProtocolErrContext(http.MethodDelete, "/repository/raw/demo/a.bin")
	writeRawDeleteError(c, errors.New("删除事务提交失败"), "op-123")

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码应为 500，得 %d", rec.Code)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
		OperationID string `json:"operationId"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应体失败：%v（原始内容 %q）", err, rec.Body.String())
	}
	if body.Error.Code != "internal" || body.OperationID != "op-123" {
		t.Fatalf("响应应为 internal + operationId，得 code=%q operationId=%q", body.Error.Code, body.OperationID)
	}
	logged := logs.String()
	for _, want := range []string{"删除事务提交失败", http.MethodDelete, "/repository/raw/demo/a.bin"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("日志应包含 %q，得 %q", want, logged)
		}
	}
}

// TestWriteOCIErrLogsOnlyServerErrors OCI 的映射出口只在落到 5xx 时记日志：
// 未映射错误（500）留痕，正常的 404 拒绝保持安静。
func TestWriteOCIErrLogsOnlyServerErrors(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantLogged bool
	}{
		{name: "未映射错误记日志", err: errors.New("blob 暂存写入失败"), wantStatus: http.StatusInternalServerError, wantLogged: true},
		{name: "不存在不记日志", err: domain.ErrNotFound, wantStatus: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureProtocolLog(t)
			c, rec := newProtocolErrContext(http.MethodGet, "/v2/demo/app/manifests/latest")
			writeOCIErr(c, tc.err, "manifest 不存在")

			if rec.Code != tc.wantStatus {
				t.Fatalf("状态码应为 %d，得 %d", tc.wantStatus, rec.Code)
			}
			logged := logs.String()
			if tc.wantLogged && !strings.Contains(logged, "OCI 错误兜底") {
				t.Fatalf("未映射错误必须记日志，得 %q", logged)
			}
			if !tc.wantLogged && strings.TrimSpace(logged) != "" {
				t.Fatalf("4xx 拒绝不应记内部错误日志，得 %q", logged)
			}
		})
	}
}
