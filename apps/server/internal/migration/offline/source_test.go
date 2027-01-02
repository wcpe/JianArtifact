package offline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

func TestOfflineRootAndRelativeNames(t *testing.T) {
	parent := t.TempDir()
	base := filepath.Join(parent, "import")
	dir := filepath.Join(base, "样例 一")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvRoot, base)
	for _, request := range []string{"样例 一", dir} {
		src, err := Open(request)
		if err != nil {
			t.Fatal(err)
		}
		if src.Key != dir {
			t.Fatal("来源键不一致")
		}
		if _, err := src.Relative(filepath.Join(parent, "import-extra", "payload")); err == nil {
			t.Fatal("接受同前缀的其他目录")
		}
		if _, err := src.Relative(filepath.Join(base, "other", "payload")); err == nil {
			t.Fatal("索引不可引用任务来源外的文件")
		}
		src.Close()
	}
	for _, request := range []string{"", "..", "a/../样例 一", parent, filepath.Join(parent, "import-extra"), "x:y"} {
		if src, err := Open(request); err == nil {
			src.Close()
			t.Errorf("接受未授权来源 %q", request)
		}
	}
	for _, bad := range []string{"", "relative", filepath.VolumeName(parent) + string(filepath.Separator)} {
		t.Setenv(EnvRoot, bad)
		if _, err := Open(dir); !errors.Is(err, ErrRoot) {
			t.Fatal("不应允许未配置或过宽的根目录")
		}
	}
}

func TestOfflineCancellation(t *testing.T) {
	base := t.TempDir()
	t.Setenv(EnvRoot, base)
	src, err := Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = src.Walk(ctx, ".", func(string) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal("未传递取消")
	}
}

func TestOfflineLinks(t *testing.T) {
	base := t.TempDir()
	t.Setenv(EnvRoot, base)
	src, err := Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	outside := t.TempDir()
	if err = os.WriteFile(filepath.Join(outside, "sample"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(outside, filepath.Join(base, "foreign")); err != nil {
		if runtime.GOOS == "windows" && (os.IsPermission(err) || errors.Is(err, syscall.Errno(1314))) {
			t.Skip("系统未授权创建测试链接")
		}
		t.Fatal(err)
	}
	if dir, err := Open("foreign"); err == nil {
		dir.Close()
		t.Fatal("不应授权目录外的链接")
	}
	if f, err := src.File("foreign/sample"); err == nil {
		_ = f.Close()
		t.Fatal("读取不得越过任务目录")
	}
	if err = src.Walk(t.Context(), ".", func(string) error { return nil }); err == nil {
		t.Fatal("扫描不应接受链接")
	}
}

func TestOfflineBlobPair(t *testing.T) {
	base := t.TempDir()
	t.Setenv(EnvRoot, base)
	src, err := Open(".")
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	const meta = `@Bucket.repo-name=repo
@BlobStore.blob-name=/test/readme.txt
`
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(base, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("one.properties", meta)
	if _, ok, err := src.BlobAt("one.properties"); ok || err != nil {
		t.Fatal("缺少内容应跳过")
	}
	write("one.bytes", "data")
	x, ok, err := src.BlobAt("one.properties")
	if err != nil || !ok || x.Repo != "repo" || x.Asset != "test/readme.txt" || x.Bytes != "one.bytes" {
		t.Fatal("属性与内容配对错误")
	}
	write("one.properties", meta+"deleted=true\n")
	if _, ok, err := src.BlobAt("one.properties"); ok || err != nil {
		t.Fatal("删除条目应跳过")
	}
}
