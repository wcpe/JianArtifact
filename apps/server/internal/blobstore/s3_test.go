package blobstore

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
)

func TestS3StorageLifecycle(t *testing.T) {
	body := "制品"
	digest := sha256.Sum256([]byte(body))
	h := hex.EncodeToString(digest[:])
	key := "/artifacts/dev/objects/" + h[:2] + "/" + h[2:4] + "/" + h
	var mu sync.Mutex
	var content string
	var writes int
	var offline bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if offline {
			w.WriteHeader(403)
			return
		}
		if r.URL.Query().Get("list-type") == "2" {
			fmt.Fprintf(w, "<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>%s</Key></Contents><Contents><Key>other/%s</Key></Contents></ListBucketResult>", strings.TrimPrefix(key, "/artifacts/"), h)
			return
		}
		if r.URL.Path != key || r.Header.Get("Authorization") == "" {
			t.Errorf("异常对象请求 %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
			return
		}
		switch r.Method {
		case "PUT":
			writes++
			content = body
			w.Header().Set("ETag", "\"abc\"")
		case "DELETE":
			content = ""
			w.WriteHeader(204)
		default:
			if content == "" {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprint(len(content)))
			w.Header().Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
			if r.Method == "GET" {
				_, _ = io.WriteString(w, content)
			}
		}
	}))
	defer srv.Close()
	root := t.TempDir()
	opts := S3Options{Endpoint: srv.URL, Bucket: "artifacts", Prefix: "dev/objects", Region: "us-east-1", AccessKey: "example", SecretKey: "example-only"}
	open := func() *Store {
		s, e := NewS3Store(root, opts)
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	s := open()
	for range 2 {
		hash, _, _, _, err := s.Put(strings.NewReader(body))
		if err != nil || hash != h {
			t.Fatal(hash, err)
		}
	}
	mu.Lock()
	n := writes
	mu.Unlock()
	if n != 1 || NewStore(root).Exists(h) {
		t.Fatal("未去重或活动内容写入本地")
	}
	reader, _, err := s.Open(h)
	if err != nil {
		t.Fatal(err)
	}
	_, canReadAt := reader.(io.ReaderAt)
	_, canSeek := reader.(io.ReadSeeker)
	_ = reader.Close()
	if !canReadAt || !canSeek {
		t.Fatal("需要归档随机读取和 HTTP Range 支持")
	}
	var keys []string
	if err := s.WalkActive(func(hash string) error { keys = append(keys, hash); return nil }); err != nil || len(keys) != 1 || keys[0] != h {
		t.Fatal(keys, err)
	}
	mu.Lock()
	content = "bad"
	mu.Unlock()
	if _, e := s.Stage(h, "bad"); e == nil {
		t.Fatal("损坏内容不可进入隔离")
	}
	mu.Lock()
	content = body
	mu.Unlock()
	entry, err := s.Stage(h, "rollback")
	if err != nil {
		t.Fatal(err)
	}
	if !open().Exists(h) {
		t.Fatal("登记前不能删除远端内容")
	}
	snap, err := s.CreateRollbackSnapshot([]QuarantineEntry{entry})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Finalize(entry); err != nil {
		t.Fatal(err)
	}
	if _, _, e := s.Open(h); !errors.Is(e, os.ErrNotExist) {
		t.Fatalf("回收后仍可读 %v", e)
	}
	if err = open().RestoreRollbackSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Checksums(h); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	offline = true
	mu.Unlock()
	if _, _, err = s.Open(h); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("访问异常被忽略 %v", err)
	}
	if _, _, _, _, err = s.Put(strings.NewReader(body)); err == nil {
		t.Fatal("禁止故障回退")
	}
}

func TestS3OptionsRejectUnsafe(t *testing.T) {
	opts := S3Options{Endpoint: "https://example.org", Bucket: "artifacts", Prefix: "dev", Region: "us-east-1", AccessKey: "example", SecretKey: "secret-example"}
	for _, bad := range []string{"http://example.org", (&url.URL{Scheme: "https", Host: "example.org", User: url.UserPassword("example", "secret")}).String(), "https://example.org/path", "https://example.org?token=something"} {
		o := opts
		o.Endpoint = bad
		if _, err := NewS3Store(t.TempDir(), o); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("端点校验 %v", err)
		}
	}
	for _, bad := range []string{"", "../bad", "dev/..", "a//b", "/root", "dev%2fpath"} {
		o := opts
		o.Prefix = bad
		if _, err := NewS3Store(t.TempDir(), o); err == nil {
			t.Fatal(bad)
		}
	}
}

// TestS3ExternalRollback 仅对授权的回环测试桶运行，在随机独占前缀内执行。
func TestS3ExternalRollback(t *testing.T) {
	if os.Getenv("TEST_S3_LOOPBACK") != "1" {
		t.Skip("需要独立的本地 S3 测试服务")
	}
	endpoint := os.Getenv("JIAN_S3_ENDPOINT")
	if !strings.HasPrefix(endpoint, "http://127.0.0.1:") {
		t.Fatal("仅限回环测试服务")
	}
	root := t.TempDir()
	opts := S3Options{Endpoint: endpoint, Region: os.Getenv("JIAN_S3_REGION"), Bucket: os.Getenv("JIAN_S3_BUCKET"), Prefix: "test-" + rand.Text(), AccessKey: os.Getenv("JIAN_S3_ACCESS_KEY"), SecretKey: os.Getenv("JIAN_S3_SECRET_KEY")}
	open := func() *Store {
		s, e := NewS3Store(root, opts)
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	s := open()
	h, _, _, _, err := s.Put(strings.NewReader("sample-" + rand.Text()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Remove(h); err != nil {
			t.Error(err)
		}
	}()
	e, err := s.Stage(h, "restart")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Finalize(e); err == nil || !open().Exists(h) {
		t.Fatal("快照未完成时不可删除")
	}
	snap, err := s.CreateRollbackSnapshot([]QuarantineEntry{e})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Finalize(e); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Has(h); ok || err != nil {
		t.Fatal(ok, err)
	}
	if err = open().RestoreRollbackSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	if _, _, err = open().Checksums(h); err != nil {
		t.Fatal(err)
	}
	reader, _, err := s.Open(h)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	data := make([]byte, 3)
	if _, err = reader.(io.ReaderAt).ReadAt(data, 2); err != nil || string(data) != "mpl" {
		t.Fatal("随机读取失败", err, string(data))
	}
	if err = s.FinalizeRollbackSnapshot(snap); err != nil {
		t.Fatal(err)
	}
}
