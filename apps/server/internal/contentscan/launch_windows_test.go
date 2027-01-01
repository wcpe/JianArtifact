package contentscan

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 在测试可执行文件里提供与正式二进制相同的子命令，不使用外部服务。
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "scan-worker" {
		n, err := strconv.ParseInt(os.Args[2], 10, 64)
		if err != nil {
			os.Exit(20)
		}
		if n == 0 {
			time.Sleep(45 * time.Second)
			os.Exit(21)
		}
		if os.Getenv("JIAN_SMTP_PASSWORD") != "" {
			os.Exit(22)
		}
		if n == 4095 {
			diagnostic, _ := io.ReadAll(io.LimitReader(os.Stdin, 4096))
			addr, path, ok := strings.Cut(string(diagnostic), "|")
			if !ok {
				os.Exit(23)
			}
			if _, e := os.ReadFile(path); e == nil {
				os.Exit(25)
			}
			if conn, e := net.DialTimeout("tcp", addr, time.Second); e == nil {
				_ = conn.Close()
				os.Exit(26)
			}
			if e := exec.Command(os.Args[0], "-test.run=^$").Start(); e == nil {
				os.Exit(27)
			}
			_, _ = os.Stdout.WriteString("denied")
			os.Exit(0)
		}
		// 即使运行时往标准错误输出诊断，标准输出也只能承载扫描回执。
		if _, err = os.Stderr.WriteString("worker diagnostic\n"); err != nil {
			os.Exit(28)
		}
		if Worker(os.Stdin, os.Stdout, n) != nil {
			os.Exit(24)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestWindowsSandbox(t *testing.T) {
	t.Setenv("JIAN_SMTP_PASSWORD", "mock")
	data := fixture(t, "file", 0600, []byte("sample"))
	var want bytes.Buffer
	if err := Worker(bytes.NewReader(data), &want, int64(len(data))); err != nil {
		t.Fatal(err)
	}
	result, err := RunIsolated(t.Context(), bytes.NewReader(data), int64(len(data)))
	if err != nil || !bytes.Equal(result, want.Bytes()) {
		t.Fatalf("受限扫描进程失败 %v (%d 字节)", err, len(result))
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	path := t.TempDir() + "/sensitive"
	if err = os.WriteFile(path, []byte("local"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err = RunIsolated(t.Context(), strings.NewReader(l.Addr().String()+"|"+path), 4095)
	if err != nil || string(result) != "denied" {
		t.Fatalf("隔离探测失败：%v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if _, err = RunIsolated(ctx, io.LimitReader(bytes.NewReader(nil), 0), 0); err == nil || ctx.Err() == nil {
		t.Fatalf("超时未终止 %v", err)
	}
}
