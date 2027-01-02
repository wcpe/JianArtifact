//go:build linux && (amd64 || arm64)

package contentscan

import (
	"context"
	"io"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// runContainer 只运行当前二进制，并强制通过管道传递内容，避免把原文件描述符交给子进程。
func runContainer(ctx context.Context, exe, mode string, size int64, r io.Reader) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	//nolint:gosec // G204: 固定当前程序和内部模式，参数仅为十进制长度。
	cmd := exec.CommandContext(ctx, exe, "container-"+mode, strconv.FormatInt(size, 10))
	cmd.Env = []string{"GOMAXPROCS=1", "GOMEMLIMIT=176MiB"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	cmd.Stdin = struct{ io.Reader }{r}
	cmd.WaitDelay = time.Second
	var out limitedOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, ErrBlocked
	}
	return out.data.Bytes(), nil
}

// RestrictContainerWorker 仅用于一次性子进程。在第一次读取输入前对所有运行时线程安装限制。
// 不允许打开路径、访问网络、执行程序或创建进程和线程。任何一步失败立即退出。
func RestrictContainerWorker() error {
	runtime.LockOSThread()
	if os.Geteuid() == 0 || runtime.GOMAXPROCS(0) != 1 {
		return ErrBlocked
	}
	debug.SetMaxThreads(16)
	// 在限制文件描述符创建前初始化 Go 定时器和轮询器。
	time.Sleep(time.Millisecond)
	for resource, n := range map[int]uint64{
		unix.RLIMIT_CORE: 0, unix.RLIMIT_FSIZE: 0, unix.RLIMIT_CPU: 16, unix.RLIMIT_DATA: 224 << 20,
	} {
		if err := unix.Setrlimit(resource, &unix.Rlimit{Cur: n, Max: n}); err != nil {
			return ErrBlocked
		}
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return ErrBlocked
	}
	filter := workerFilter()
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	// TSYNC 的正数返回值是未能同步的线程号，也必须视为失败。
	n, _, errno := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER,
		unix.SECCOMP_FILTER_FLAG_TSYNC, uintptr(unsafe.Pointer(&prog)))
	runtime.KeepAlive(filter)
	if n != 0 || errno != 0 {
		return ErrBlocked
	}
	return nil
}

func workerFilter() []unix.SockFilter {
	arch := uint32(unix.AUDIT_ARCH_X86_64)
	if runtime.GOARCH == "arm64" {
		arch = unix.AUDIT_ARCH_AARCH64
	}
	const (
		load  = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		match = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		ret   = unix.BPF_RET | unix.BPF_K
		deny  = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	)
	// struct seccomp_data: nr、arch、指令指针、参数数组。仅支持上述两个小端 ABI。
	filter := []unix.SockFilter{
		{Code: load, K: 4},
		{Code: match, K: arch, Jt: 1},
		{Code: ret, K: unix.SECCOMP_RET_KILL_PROCESS},
		{Code: load, K: 0},
	}
	// 限定读写方向和 Go 运行时的线程信号目标。
	for _, rule := range []struct{ nr, arg uint32 }{
		{unix.SYS_READ, 0}, {unix.SYS_WRITE, 1}, {unix.SYS_TGKILL, uint32(os.Getpid())},
	} {
		filter = append(filter,
			unix.SockFilter{Code: match, K: rule.nr, Jf: 4},
			unix.SockFilter{Code: load, K: 16},
			unix.SockFilter{Code: match, K: rule.arg, Jf: 1},
			unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW},
			unix.SockFilter{Code: ret, K: deny})
	}
	for _, nr := range []uint32{
		unix.SYS_EXIT, unix.SYS_EXIT_GROUP, unix.SYS_CLOSE, unix.SYS_FUTEX,
		unix.SYS_MMAP, unix.SYS_MUNMAP, unix.SYS_MADVISE, unix.SYS_MPROTECT,
		unix.SYS_RT_SIGACTION, unix.SYS_RT_SIGPROCMASK, unix.SYS_RT_SIGRETURN,
		unix.SYS_SIGALTSTACK, unix.SYS_GETPID, unix.SYS_GETTID, unix.SYS_SCHED_YIELD,
		unix.SYS_NANOSLEEP, unix.SYS_CLOCK_GETTIME, unix.SYS_GETRANDOM,
		unix.SYS_EPOLL_PWAIT, unix.SYS_EPOLL_CTL, unix.SYS_RESTART_SYSCALL,
	} {
		filter = append(filter, unix.SockFilter{Code: match, K: nr, Jf: 1},
			unix.SockFilter{Code: ret, K: unix.SECCOMP_RET_ALLOW})
	}
	return append(filter, unix.SockFilter{Code: ret, K: deny})
}
