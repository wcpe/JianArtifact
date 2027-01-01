package mirror

import (
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestOfflineSync(t *testing.T) {
	var gets, puts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer example" {
			t.Error("未发送令牌")
		}
		switch r.Method {
		case "GET":
			gets.Add(1)
			_, _ = io.WriteString(w, "abc")
		case "PUT":
			puts.Add(1)
			b, _ := io.ReadAll(r.Body)
			if string(b) != "abc" || r.ContentLength != 3 {
				t.Error("上传不匹配")
			}
			w.WriteHeader(201)
		default:
			t.Error("未预期请求")
		}
	}))
	defer srv.Close()
	t.Setenv("JIAN_TOKEN", "example")
	dir := t.TempDir()
	h := fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))
	lock := filepath.Join(dir, "input.json")
	manifest := fmt.Sprintf(`{"version":1,"artifacts":[{"path":"a/b.bin","size":3,"sha256":"%s"},{"path":"两个 空格","size":3,"sha256":"%s"}]}`, h, h)
	if err := os.WriteFile(lock, []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	fetch := []string{"fetch", "--base", srv.URL + "/repository/raw", "--dir", dir, "--lock", lock}
	for range 2 {
		if err := Run(fetch); err != nil {
			t.Fatal(err)
		}
	}
	if gets.Load() != 1 {
		t.Fatal("重复下载")
	}
	if err := Run([]string{"verify", "--dir", dir}); err != nil {
		t.Fatal(err)
	}
	sync := []string{"sync", "--base", srv.URL + "/repository/target", "--dir", dir}
	if err := Run(sync); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "objects", h), []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Run(sync); err == nil || puts.Load() != 2 {
		t.Fatal("损坏文件触发同步")
	}
	for _, bad := range []string{"../x", "/x", "a//b", "a/./b", "%2e%2e", "a?key", "a#x", "两个 空格", "x:y"} {
		if err := os.WriteFile(lock, []byte(strings.Replace(manifest, "a/b.bin", bad, 1)), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Run(fetch); err == nil {
			t.Fatal(bad)
		}
	}
	if gets.Load() != 1 {
		t.Fatal("非法清单触发网络请求")
	}
}
func TestMirrorRejectsRedirectAndTruncation(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch calls.Add(1) {
		case 1:
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
		case 2:
			_, _ = io.WriteString(w, "ab")
		default:
			t.Error("不应发起重定向或额外请求")
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	lock := filepath.Join(dir, "input.json")
	h := fmt.Sprintf("%x", sha256.Sum256([]byte("abc")))
	manifest := fmt.Sprintf(`{"version":1,"artifacts":[{"path":"one","size":3,"sha256":"%s"}]}`, h)
	if err := os.WriteFile(lock, []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	for _, addr := range []string{(&url.URL{Scheme: "https", Host: "example.com", User: url.UserPassword("example", "secret")}).String(), "http://example.com", srv.URL, srv.URL} {
		err := Run([]string{"fetch", "--base", addr, "--dir", dir, "--lock", lock})
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatal("不安全地址或无效响应被接受")
		}
	}
	if calls.Load() != 2 {
		t.Fatal("调用次数有误")
	}
	if _, err := os.Stat(filepath.Join(dir, lockName)); !os.IsNotExist(err) {
		t.Fatal("失败时不应发布清单")
	}
}
