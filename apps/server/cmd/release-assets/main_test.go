package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseTargetsIncludeArm64AndStableNames(t *testing.T) {
	seen := map[string]bool{}
	for _, target := range releaseTargets {
		name := "jianartifact-0.8.0-" + target.goos + "-" + target.goarch
		if target.goos == "windows" {
			name += ".exe"
		}
		if seen[name] {
			t.Fatalf("重复发布目标：%s", name)
		}
		seen[name] = true
	}
	if !seen["jianartifact-0.8.0-linux-arm64"] {
		t.Fatal("发布目标缺少 linux arm64")
	}
}

func TestWriteChecksumsCoversOnlyManifestAssets(t *testing.T) {
	dir := t.TempDir()
	names := []string{"jianartifact-0.8.0-linux-arm64", "jianartifact-0.8.0-windows-amd64.exe"}
	for i, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Repeat("x", i+1)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeChecksums(dir, names); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	for _, name := range names {
		if !strings.Contains(text, "  "+name+"\n") {
			t.Errorf("校验和缺少 %s：%q", name, text)
		}
	}
}

func TestSyncWeb(t *testing.T) {
	root := filepath.Join(t.TempDir(), "带 空格")
	web := filepath.Join(root, "apps", "web", "dist")
	dst := filepath.Join(root, "apps", "server", "web", "dist")
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	check := func(path, content string) {
		t.Helper()
		if b, err := os.ReadFile(path); err != nil || string(b) != content {
			t.Fatalf("文件内容不符：%s %v", path, err)
		}
	}
	if syncWeb(root, true) == nil {
		t.Fatal("空制品不能通过")
	}
	write(filepath.Join(dst, "dist", "index.html"), "CI")
	write(filepath.Join(dst, "dist", ".well-known", "data"), "metadata")
	if err := syncWeb(root, true); err != nil {
		t.Fatal(err)
	}
	check(filepath.Join(dst, "index.html"), "CI")
	check(filepath.Join(dst, ".well-known", "data"), "metadata")
	if syncWeb(root, false) == nil {
		t.Fatal("前端未构建不能使用旧产物冒充成功")
	}
	check(filepath.Join(dst, "index.html"), "CI")
	write(filepath.Join(web, "index.html"), "web")
	write(filepath.Join(web, "assets", "app.js"), "new")
	if err := syncWeb(root, true); err != nil {
		t.Fatal(err)
	}
	check(filepath.Join(dst, "index.html"), "CI")
	if err := syncWeb(root, false); err != nil {
		t.Fatal(err)
	}
	check(filepath.Join(dst, "index.html"), "web")
	check(filepath.Join(dst, "assets", "app.js"), "new")
	if err := os.Rename(dst, filepath.Join(root, "previous")); err != nil {
		t.Fatal(err)
	}
	if err := syncWeb(root, true); err != nil {
		t.Fatal(err)
	}
	check(filepath.Join(dst, "assets", "app.js"), "new")
	if _, err := os.Stat(filepath.Join(dst, ".well-known", "data")); !os.IsNotExist(err) {
		t.Fatal("同步残留旧制品")
	}
}
