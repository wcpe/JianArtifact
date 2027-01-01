package contentscan

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

func fixture(t *testing.T, name string, mode os.FileMode, content []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	h := zip.FileHeader{Name: name}
	h.SetMode(mode)
	f, err := z.CreateHeader(&h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write(content); err != nil {
		t.Fatal(err)
	}
	if err = z.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestArchiveIsolationBoundary(t *testing.T) {
	run := func(_ context.Context, r io.Reader, n int64) ([]byte, error) {
		var out bytes.Buffer
		err := Worker(r, &out, n)
		return out.Bytes(), err
	}
	check := func(b []byte, runner Runner) error {
		sum := sha256.Sum256(b)
		return Check(t.Context(), bytes.NewReader(b), int64(len(b)), hex.EncodeToString(sum[:]), runner)
	}
	good := fixture(t, "pkg/data", 0600, []byte("contents"))
	if err := check(good, run); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(check(good, nil), ErrBlocked) {
		t.Fatal("缺少隔离必须阻塞")
	}
	wrong := func(context.Context, io.Reader, int64) ([]byte, error) {
		return []byte("ok " + strings.Repeat("0", 64)), nil
	}
	if !errors.Is(check(good, wrong), ErrBlocked) {
		t.Fatal("错误摘要不得放行")
	}
	bad := fixture(t, "../invalid", 0600, nil)
	for _, b := range [][]byte{good[:8], bad, fixture(t, "nested.zip", 0600, bad), fixture(t, "ref", os.ModeSymlink|0777, []byte("data")), fixture(t, "a\\b", 0600, nil)} {
		if !errors.Is(check(b, run), ErrInvalid) {
			t.Fatal("不安全归档未拒绝")
		}
	}
	small := budget{remaining: 2}
	if small.inspect(good, 0) == nil {
		t.Fatal("展开字节超限未拒绝")
	}
}

func TestArchiveManifestAndSecretEvidence(t *testing.T) {
	cases := []struct{ name, body, expected string }{
		{"package/package.json", `{"name":"demo","version":"1.2.3","scripts":{"install":"unused-command"}}`, "npm_install_declared"},
		{"META-INF/MANIFEST.MF", "Manifest-Version: 1.0\nMain-Class: demo.Main\n", "jar_main_class"},
		{"package/package.json", "{bad", "invalid"},
		{"pkg/.env", "SECRET=mock-private-config", "review"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := fixture(t, tc.name, 0600, []byte(tc.body))
			var out bytes.Buffer
			if err := Worker(bytes.NewReader(data), &out, int64(len(data))); err != nil || !strings.Contains(out.String(), tc.expected) || strings.Contains(out.String(), tc.body) {
				t.Fatalf("检测结果不符或回显了原内容：%s", tc.name)
			}
		})
	}
}
