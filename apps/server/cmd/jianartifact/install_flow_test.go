package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/api"
)

// cmdInstallAdmin 走无票自举直签：空库首个管理员创建即签发完整会话（MFA 自助可选，
// 安装认领票机制已移除）。返回已认证会话令牌。
func cmdInstallAdmin(t *testing.T, _ *httptest.Server, _ *appServices, username, password string,
	request func(method, path, token string, body, out any) int) string {
	t.Helper()
	var boot api.LoginResponse
	if code := request(http.MethodPost, "/api/v1/auth/bootstrap", "",
		api.BootstrapRequest{Username: username, Password: password}, &boot); code != http.StatusCreated {
		t.Fatalf("首管理员自举状态码 = %d，期望 201", code)
	}
	if boot.Token == "" {
		t.Fatalf("首管理员自举未直签会话（next=%q）", boot.Next)
	}
	return boot.Token
}
