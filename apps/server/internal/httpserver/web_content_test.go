package httpserver_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/api"
)

func TestWebContentChannelAndACL(t *testing.T) {
	t.Parallel()
	e := newProtocolEnv(t)
	admin, _, _ := installAdmin(t, e, "admin", "admin-pass-123")
	e.createRawRepo(t, admin, "web-files", "private")
	const path = "dir/子目录/1 + 2/a #?.html"
	endpoint := "/api/v1/repositories/web-files/content?path=" + url.QueryEscape(path)
	var user api.User
	if status := e.jsonReq(t, http.MethodPost, "/api/v1/users", admin, api.CreateUserRequest{Username: "reader", Password: "reader-pass-123"}, &user); status != 201 {
		t.Fatal(status)
	}
	var reader api.LoginResponse
	if status := e.jsonReq(t, http.MethodPost, "/api/v1/auth/login", "", api.LoginRequest{Username: "reader", Password: "reader-pass-123"}, &reader); status != 200 {
		t.Fatal(status)
	}
	acl := func(actions ...api.AclEntryAction) {
		t.Helper()
		items := []api.AclEntry{}
		for _, action := range actions {
			items = append(items, api.AclEntry{SubjectId: &user.Id, Action: action})
		}
		if status := e.jsonReq(t, http.MethodPut, "/api/v1/repositories/web-files/acl", admin, api.PutAclRequest{Items: items}, nil); status != 200 {
			t.Fatal(status)
		}
	}
	auth := "Bearer " + admin
	session := "Bearer " + reader.Token
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		for _, header := range []string{"", "Bearer invalid"} {
			r := e.rawReq(method, endpoint, header, "", nil)
			if r.Code != 401 || r.Header().Get("WWW-Authenticate") != "" {
				t.Fatalf("管理入口必须要求有效会话，%s %d", method, r.Code)
			}
		}
		if r := e.rawReq(method, "/repository/web-files/sample.txt", auth, "", nil); r.Code != 401 {
			t.Fatalf("协议不能接受管理会话：%s %d", method, r.Code)
		}
	}
	var machine api.TokenCreated
	if status := e.jsonReq(t, http.MethodPost, "/api/v1/tokens", admin, api.CreateTokenRequest{Name: "artifact-cli"}, &machine); status != 201 {
		t.Fatal(status)
	}
	if r := e.rawReq(http.MethodPut, endpoint, "Bearer "+machine.Token, "", []byte("forbidden")); r.Code != 403 {
		t.Fatalf("机器凭据进入网页上传：%d", r.Code)
	}
	if r := e.rawReq(http.MethodPut, endpoint, session, "", []byte("forbidden")); r.Code != 403 {
		t.Fatalf("无授权上传：%d", r.Code)
	}
	if r := e.rawReq(http.MethodGet, endpoint, auth, "", nil); r.Code != 404 {
		t.Fatalf("失败写入可见：%d", r.Code)
	}
	acl(api.AclEntryActionPublish)
	data := bytes.Repeat([]byte("<html>safe</html>"), 512*1024)
	sum := sha256.Sum256(data)
	rec := e.rawReq(http.MethodPut, endpoint, session, "text/html", data)
	if rec.Code != 201 || !strings.Contains(rec.Body.String(), hex.EncodeToString(sum[:])) {
		t.Fatalf("发布失败 %d %s", rec.Code, rec.Body.String())
	}
	if r := e.rawReq(http.MethodGet, endpoint, session, "", nil); r.Code != 403 {
		t.Fatalf("只发布不能读：%d", r.Code)
	}
	acl(api.AclEntryActionRead)
	if r := e.rawReq(http.MethodPut, endpoint, session, "", []byte("forbidden")); r.Code != 403 {
		t.Fatalf("只读用户可覆盖：%d", r.Code)
	}
	for _, credential := range []string{auth, session} {
		r := e.rawReq(http.MethodGet, endpoint, credential, "", nil)
		if r.Code != 200 || !bytes.Equal(r.Body.Bytes(), data) {
			t.Fatalf("下载错误 %d，长度 %d", r.Code, r.Body.Len())
		}
		if r.Header().Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(r.Header().Get("Content-Disposition"), "attachment") || r.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(r.Header().Get("Cache-Control"), "no-store") {
			t.Fatalf("不安全下载响应头 %v", r.Header())
		}
	}
	req := httptest.NewRequest(http.MethodGet, endpoint, nil)
	req.Host = "127.0.0.1"
	req.Header.Set("Range", "bytes=3-41")
	req.Header.Set("Authorization", session)
	rr := httptest.NewRecorder()
	e.h.ServeHTTP(rr, req)
	if rr.Code != 206 || !bytes.Equal(rr.Body.Bytes(), data[3:42]) {
		t.Fatalf("Range 错误 %d", rr.Code)
	}
	acl()
	if r := e.rawReq(http.MethodGet, endpoint, session, "", nil); r.Code != 403 {
		t.Fatalf("撤权仍可读取 %d", r.Code)
	}
	if code := e.jsonReq(t, http.MethodPost, "/api/v1/auth/logout", admin, nil, nil); code != 204 {
		t.Fatalf("退出 %d", code)
	}
	if r := e.rawReq(http.MethodGet, endpoint, auth, "", nil); r.Code != 401 {
		t.Fatalf("退出仍可读取 %d", r.Code)
	}
}

func TestWebContentScopeAndPath(t *testing.T) {
	t.Parallel()
	e := newProtocolEnv(t)
	admin, _, _ := installAdmin(t, e, "admin", "admin-pass-123")
	e.createRawRepo(t, admin, "web-files", "public")
	e.createMavenRepo(t, admin, "web-libs", "hosted", "", nil)
	const endpoint = "/api/v1/repositories/web-files/content?path="
	for _, bad := range []string{"", "/a", "../a", "a/./b", "a/../b", "a//b", "a/", "a\\b", "a\nb"} {
		if r := e.rawReq(http.MethodPut, endpoint+url.QueryEscape(bad), "Bearer "+admin, "", []byte("bad")); r.Code != 400 {
			t.Fatalf("不合法路径 %q：%d", bad, r.Code)
		}
	}
	if r := e.rawReq(http.MethodGet, endpoint+"a&path=b", "Bearer "+admin, "", nil); r.Code != 400 {
		t.Fatalf("重复路径 %d", r.Code)
	}
	if r := e.rawReq(http.MethodGet, endpoint+"a", "", "", nil); r.Code != 401 {
		t.Fatalf("公开仓管理接口匿名读取 %d", r.Code)
	}
	if r := e.rawReq(http.MethodPut, "/api/v1/repositories/web-libs/content?path=lib.jar", "Bearer "+admin, "", []byte("bad")); r.Code != 409 {
		t.Fatalf("非 Raw 网页上传 %d", r.Code)
	}
}
