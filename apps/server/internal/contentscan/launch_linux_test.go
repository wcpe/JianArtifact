package contentscan

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 3 && strings.HasPrefix(os.Args[1], "container-") {
		if os.Getenv("JIAN_TEST_PRIVATE_SETTING") != "" {
			os.Exit(11)
		}
		if RestrictContainerWorker() != nil {
			os.Exit(9)
		}
		os.Args[1] = strings.TrimPrefix(os.Args[1], "container-")
		if os.Args[1] == "layer-worker" {
			n, err := strconv.ParseInt(os.Args[2], 10, 64)
			if err != nil || LayerWorker(os.Stdin, os.Stdout, n) != nil {
				os.Exit(10)
			}
			os.Exit(0)
		}
	}
	if len(os.Args) != 3 || os.Args[1] != "scan-worker" {
		os.Exit(m.Run())
	}
	n, err := strconv.ParseInt(os.Args[2], 10, 64)
	if err != nil {
		os.Exit(2)
	}
	switch n {
	case 0:
		time.Sleep(40 * time.Second)
		os.Exit(3)
	case 4095:
		raw, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
		if err != nil {
			os.Exit(4)
		}
		addr, file, ok := strings.Cut(string(raw), "|")
		if !ok {
			os.Exit(5)
		}
		if _, e := os.ReadFile(file); e == nil {
			os.Exit(6)
		}
		if c, e := net.DialTimeout("tcp", addr, time.Second); e == nil {
			_ = c.Close()
			os.Exit(7)
		}
		_, _ = os.Stdout.WriteString("denied")
	default:
		if err = Worker(os.Stdin, os.Stdout, n); err != nil {
			os.Exit(8)
		}
	}
	os.Exit(0)
}

// 只能由显式指定的 Linux 部署验收环境启用，不能把普通 CI 的跳过记为实机通过。
func TestLinuxSandbox(t *testing.T) {
	if os.Getenv("JIAN_TEST_SYSTEMD") != "1" {
		t.Skip("本用例需要非 root systemd 用户服务")
	}
	checkLinuxSandbox(t)
}

func checkLinuxSandbox(t *testing.T) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	private := filepath.Join(t.TempDir(), "private")
	if err = os.WriteFile(private, []byte("mock"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := RunIsolated(t.Context(), strings.NewReader(l.Addr().String()+"|"+private), 4095)
	if err != nil || string(got) != "denied" {
		t.Fatal("无法验证网络和文件隔离", err)
	}
	buf := fixture(t, "data.txt", 0600, []byte("payload"))
	got, err = RunIsolated(t.Context(), bytes.NewReader(buf), int64(len(buf)))
	if err != nil || !bytes.HasPrefix(got, []byte("ok ")) {
		t.Fatal("正常归档检测失败", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	start := time.Now()
	if _, err = RunIsolated(ctx, bytes.NewReader(nil), 0); err == nil || ctx.Err() == nil || time.Since(start) > 8*time.Second {
		t.Fatal("超时未停止", err)
	}
}
