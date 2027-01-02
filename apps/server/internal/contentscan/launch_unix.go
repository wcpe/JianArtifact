//go:build !windows

package contentscan

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// RunIsolated 生产执行器。无隔离能力时拒绝扫描。
func runWorker(ctx context.Context, r io.Reader, size int64, mode string) ([]byte, error) {
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		return nil, ErrBlocked
	}
	exe, err := os.Executable()
	if err != nil || strings.ContainsAny(exe, " \t\n\r:%\\") {
		return nil, ErrBlocked
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	switch os.Getenv("JIAN_SCAN_SANDBOX") {
	case "seccomp":
		return runContainer(ctx, exe, mode, size, r)
	case "", "systemd":
	default:
		return nil, ErrBlocked
	}
	// 只读根上仅绑定本二进制。私有用户与网络命名空间、整个 cgroup 的资源和生存期由服务管理器强制。
	unit := "jianartifact-scan-" + rand.Text() + ".service"
	args := []string{"--user", "--quiet", "--wait", "--pipe", "--collect", "--unit=" + unit}
	for _, p := range []string{
		"PrivateNetwork=yes",
		"PrivateUsers=yes",
		"NoNewPrivileges=yes",
		"ProtectSystem=strict",
		"ProtectHome=tmpfs",
		"PrivateDevices=yes",
		"PrivateTmp=yes",
		"ProtectProc=invisible",
		"RestrictAddressFamilies=AF_UNIX",
		"MemoryMax=224M",
		"MemorySwapMax=0",
		"TasksMax=16",
		"CPUQuota=80%",
		"RuntimeMaxSec=20s",
		"KillMode=control-group",
		"TimeoutStopSec=1s",
		"UMask=0077",
		"TemporaryFileSystem=/:ro",
		"BindReadOnlyPaths=" + exe, "ProtectKernelTunables=yes",
		"ProtectControlGroups=yes",
		"RestrictNamespaces=yes",
		"SystemCallArchitectures=native",
	} {
		args = append(args, "-p", p)
	}
	//nolint:gosec // G204：固定系统二进制和当前进程镜像，无 shell。仅传递十进制长度，候选内容只走标准输入。
	cmd := exec.CommandContext(ctx, "/usr/bin/systemd-run", append(args, exe, mode, strconv.FormatInt(size, 10))...)
	// 请求取消必须停止单元，单独结束 systemd-run 会留下服务进程。
	cmd.Cancel = func() error {
		cleanup, cancelStop := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancelStop()
		return exec.CommandContext(cleanup, "/usr/bin/systemctl", "--user", "stop", unit).Run()
	}
	cmd.Stdin = r
	cmd.WaitDelay = 4 * time.Second
	var out limitedOutput
	cmd.Stdout = &out
	if err = cmd.Run(); err != nil {
		return nil, ErrBlocked
	}
	return out.data.Bytes(), nil
}

// 不允许子进程输出撑大父进程的缓冲区。
type limitedOutput struct{ data bytes.Buffer }

func (o *limitedOutput) Write(b []byte) (int, error) {
	if o.data.Len()+len(b) > 2048 {
		return 0, ErrBlocked
	}
	return o.data.Write(b)
}
