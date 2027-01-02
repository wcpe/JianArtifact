//go:build linux && (amd64 || arm64) && !race

package contentscan

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// 独立在非竞态插桩的 Linux 测试进程中执行，避免测试运行库本身要求额外的系统调用。
func TestContainerSandbox(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("需要非 root 的容器用户")
	}
	t.Setenv("JIAN_SCAN_SANDBOX", "seccomp")
	t.Setenv("JIAN_TEST_PRIVATE_SETTING", "fixture")
	checkLinuxSandbox(t)
	buf := fixture(t, "regular.txt", 0600, []byte("ok"))
	got, err := RunIsolated(t.Context(), bytes.NewReader(buf[:len(buf)-4]), int64(len(buf)-4))
	if err != nil || !bytes.HasPrefix(got, []byte("invalid ")) {
		t.Fatalf("损坏归档返回错误的判定 %q %v", got, err)
	}
	var layer bytes.Buffer
	tw := tar.NewWriter(&layer)
	if err := tw.WriteHeader(&tar.Header{Name: "readme", Mode: 0600}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	got, err = RunLayerIsolated(t.Context(), &layer, int64(layer.Len()))
	if err != nil || !bytes.Contains(got, []byte(`"entries":1`)) {
		t.Fatalf("镜像扫描失败 %q %v", got, err)
	}
}

func TestContainerNoFallback(t *testing.T) {
	t.Setenv("JIAN_SCAN_SANDBOX", "unknown")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	got, err := RunIsolated(ctx, strings.NewReader(""), 0)
	if !errors.Is(err, ErrBlocked) || got != nil {
		t.Fatal("未知隔离选项必须拒绝扫描")
	}
}
