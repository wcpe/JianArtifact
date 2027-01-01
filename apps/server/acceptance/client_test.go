// Package acceptance 仅通过公开 HTTP 契约验证已部署站点和独立二进制。
package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	deployment = flag.Bool("deployment", false, "对 BASE 指向的部署执行抽查")
	binary     = flag.String("binary", "", "启动指定可执行文件完成空库冒烟")
	external   = flag.Bool("external", false, "对 SMOKE_BASE 指向的可丢弃空实例执行写入冒烟")
	proxy      = flag.Bool("include-proxy", false, "额外验证 npm 公网代理")
)

const api = "/api/v1"

type object = map[string]any
type payload struct{ data, kind string }
type client struct {
	base string
	http *http.Client
}

func newClient(t *testing.T, base string) client {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		t.Fatal("请使用不含凭据、参数或片段的 HTTP(S) 实例地址")
	}
	return client{strings.TrimRight(base, "/"), &http.Client{Timeout: 90 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// 不把响应正文、口令、会话或请求头写入测试日志。
func (c client) call(t *testing.T, method, path, token string, body any, want ...int) []byte {
	t.Helper()
	var buf bytes.Buffer
	kind := "application/json"
	switch v := body.(type) {
	case nil:
	case payload:
		buf.WriteString(v.data)
		kind = v.kind
	default:
		if err := json.NewEncoder(&buf).Encode(v); err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), method, c.base+path, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "application/json")
	if path == "/" {
		req.Header.Set("Accept", "text/html")
	}
	if body != nil {
		req.Header.Set("Content-Type", kind)
	}
	if token != "" {
		if !strings.HasPrefix(token, "Basic ") {
			token = "Bearer " + token
		}
		req.Header.Set("Authorization", token)
	}
	start := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("%s %s 调用失败：%v", method, path, err)
	}
	defer resp.Body.Close()
	const maxBody = 8 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		t.Fatalf("%s %s 响应读取失败或超出上限", method, path)
	}
	if !slices.Contains(want, resp.StatusCode) {
		t.Fatalf("%s %s 返回 %d，期望 %v", method, path, resp.StatusCode, want)
	}
	t.Logf("%s %s 返回 %d，%d B，耗时 %v", method, path, resp.StatusCode, len(raw), time.Since(start).Round(time.Millisecond))
	return raw
}

func decode[T any](t *testing.T, b []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("无效 JSON 或响应类型不符：%v", err)
	}
	return v
}

func (c client) get(t *testing.T, path, token string) []byte {
	t.Helper()
	return c.call(t, "GET", path, token, nil, http.StatusOK)
}

type loginResult struct {
	Token, Next, ChallengeToken string
	User                        struct {
		ID   int64
		Role string
	}
}

func (c client) login(t *testing.T, user, password, otp string) string {
	t.Helper()
	result := decode[loginResult](t, c.call(t, "POST", api+"/auth/login", "", object{"username": user, "password": password}, 200))
	if result.Next == "mfa_required" {
		if otp == "" || result.ChallengeToken == "" {
			t.Fatal("该管理员启用了 MFA，请提供当前 TEST_ADMIN_OTP")
		}
		result = decode[loginResult](t, c.call(t, "POST", api+"/auth/mfa/verify", "", object{"challengeToken": result.ChallengeToken, "otp": otp}, 200))
	}
	if result.Token == "" || result.Next != "authenticated" {
		t.Fatal("登录未签发完整会话")
	}
	return result.Token
}

// 在独立数据目录和动态回环端口上启动服务，不继承部署、邮件或机器人配置。
func start(t *testing.T, path string) client {
	t.Helper()
	exe, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "run")
	cmd.Dir = dir
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(strings.ToUpper(entry), "=")
		if !strings.HasPrefix(key, "JIAN_") && !strings.HasPrefix(key, "TEST_ADMIN_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "JIAN_DATA_DIR="+dir, "JIAN_HTTP_ADDR="+addr, "JIAN_ENABLED_FORMATS=raw,maven,npm")
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-done })
	c := newClient(t, "http://"+addr)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	for {
		req, e := http.NewRequestWithContext(ctx, "GET", c.base+"/readyz", nil)
		if e != nil {
			t.Fatal(e)
		}
		resp, e := c.http.Do(req)
		if e == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == 200 {
				return c
			}
		}
		select {
		case e := <-done:
			done <- e
			t.Fatalf("冒烟实例提前退出：%v", e)
		case <-ctx.Done():
			t.Fatal("等待冒烟实例就绪超时")
		case <-time.After(150 * time.Millisecond):
		}
	}
}
