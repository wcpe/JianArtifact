package contentscan

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	securityCapabilities = 0x00020009
	jobList              = 0x0002000d
	tokenIsAppContainer  = 29
)

type containerCaps struct {
	sid             *windows.SID
	capabilities    *windows.SIDAndAttributes
	count, reserved uint32
}

// 仅创建本次子进程专用的无能力配置，进程退出后销毁，不修改系统或数据目录权限。
func containerSID() (*windows.SID, func() error, error) {
	dll := windows.NewLazySystemDLL("userenv.dll")
	create := dll.NewProc("CreateAppContainerProfile")
	remove := dll.NewProc("DeleteAppContainerProfile")
	if err := create.Find(); err != nil {
		return nil, nil, err
	}
	if err := remove.Find(); err != nil {
		return nil, nil, err
	}
	name, err := windows.UTF16PtrFromString("JianArtifact.Scan." + rand.Text())
	if err != nil {
		return nil, nil, err
	}
	var sid *windows.SID
	n := uintptr(unsafe.Pointer(name))
	hr, _, _ := create.Call(n, n, n, 0, 0, uintptr(unsafe.Pointer(&sid)))
	if hr != 0 || sid == nil {
		return nil, nil, fmt.Errorf("生成受限身份失败 %#x", hr)
	}
	return sid, func() error {
		hr, _, _ := remove.Call(uintptr(unsafe.Pointer(name)))
		e := windows.FreeSid(sid)
		if hr != 0 {
			return fmt.Errorf("清理扫描身份失败 %#x", hr)
		}
		return e
	}, nil
}

func configureJob(job windows.Handle) error {
	var lim windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	lim.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_ACTIVE_PROCESS | windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_JOB_MEMORY | windows.JOB_OBJECT_LIMIT_DIE_ON_UNHANDLED_EXCEPTION
	lim.BasicLimitInformation.ActiveProcessLimit = 1
	lim.JobMemoryLimit = 224 << 20
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&lim)), uint32(unsafe.Sizeof(lim))); err != nil {
		return err
	}
	// ENABLE | HARD_CAP，按全机可用 CPU 的百分之一为单位。
	cpu := [2]uint32{1 | 4, 2000}
	_, err := windows.SetInformationJobObject(job, windows.JobObjectCpuRateControlInformation, uintptr(unsafe.Pointer(&cpu)), uint32(unsafe.Sizeof(cpu)))
	return err
}

func createWorker(job windows.Handle, sid *windows.SID, in, out *os.File, size int64, mode string) (windows.ProcessInformation, error) {
	var pi windows.ProcessInformation
	exe, err := os.Executable()
	if err != nil {
		return pi, err
	}
	image, err := windows.UTF16PtrFromString(exe)
	if err != nil {
		return pi, err
	}
	line, err := windows.UTF16PtrFromString(windows.ComposeCommandLine([]string{exe, mode, strconv.FormatInt(size, 10)}))
	if err != nil {
		return pi, err
	}
	caps := containerCaps{sid: sid}
	// 与 Unix 执行器保持一致，stdout 专供协议。运行时诊断可能含路径，
	// 不允许混入回执或向外转发；执行失败仍经进程退出码返回。
	diagnostics, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return pi, err
	}
	defer diagnostics.Close()
	handles := [3]windows.Handle{windows.Handle(in.Fd()), windows.Handle(out.Fd()), windows.Handle(diagnostics.Fd())}
	for _, h := range handles {
		if err = windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
			return pi, err
		}
	}
	attrs, err := windows.NewProcThreadAttributeList(3)
	if err != nil {
		return pi, err
	}
	defer attrs.Delete()
	if err = attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles[0]), unsafe.Sizeof(handles)); err != nil {
		return pi, err
	}
	if err = attrs.Update(securityCapabilities, unsafe.Pointer(&caps), unsafe.Sizeof(caps)); err != nil {
		return pi, err
	}
	if err = attrs.Update(jobList, unsafe.Pointer(&job), unsafe.Sizeof(job)); err != nil {
		return pi, err
	}
	var si windows.StartupInfoEx
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Flags = windows.STARTF_USESTDHANDLES
	si.StdInput = handles[0]
	si.StdOutput = handles[1]
	si.StdErr = handles[2]
	si.ProcThreadAttributeList = attrs.List()
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return pi, err
	}
	wd, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return pi, err
	}
	// 只传运行时所需的系统目录。创建时即加入作业对象，先核实令牌，再允许读取任何候选字节。
	env := windows.StringToUTF16("GOMAXPROCS=2")
	for _, key := range []string{"LOCALAPPDATA", "SystemDrive", "SystemRoot", "TEMP", "TMP", "USERPROFILE", "WINDIR"} {
		if v := os.Getenv(key); v != "" {
			env = append(env, windows.StringToUTF16(key+"="+v)...)
		}
	}
	env = append(env, 0)
	flags := uint32(windows.CREATE_SUSPENDED | windows.CREATE_NO_WINDOW | windows.CREATE_UNICODE_ENVIRONMENT | windows.EXTENDED_STARTUPINFO_PRESENT)
	err = windows.CreateProcess(image, line, nil, nil, true, flags, &env[0], wd, &si.StartupInfo, &pi)
	runtime.KeepAlive(caps)
	runtime.KeepAlive(handles)
	return pi, err
}

func startRestrictedWorker(pi windows.ProcessInformation) error {
	var token windows.Token
	if err := windows.OpenProcessToken(pi.Process, windows.TOKEN_QUERY, &token); err != nil {
		return err
	}
	defer token.Close()
	var isolated, length uint32
	if err := windows.GetTokenInformation(token, tokenIsAppContainer, (*byte)(unsafe.Pointer(&isolated)), 4, &length); err != nil {
		return err
	}
	if isolated != 1 {
		return ErrBlocked
	}
	_, err := windows.ResumeThread(pi.Thread)
	return err
}

// RunIsolated 把候选流送入无网络能力的 AppContainer，关闭作业即终止全部成员。
func runWorker(ctx context.Context, r io.Reader, size int64, mode string) (outcome []byte, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sid, release, err := containerSID()
	if err != nil {
		return nil, err
	}
	defer func() { resultErr = errors.Join(resultErr, release()) }()
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = windows.CloseHandle(job) }()
	if err = configureJob(job); err != nil {
		return nil, err
	}
	in, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer w.Close()
	rr, out, err := os.Pipe()
	if err != nil {
		_ = in.Close()
		return nil, err
	}
	defer rr.Close()
	pi, err := createWorker(job, sid, in, out, size, mode)
	_ = in.Close()
	_ = out.Close()
	if err != nil {
		return nil, fmt.Errorf("创建隔离进程：%w", err)
	}
	defer func() { _ = windows.CloseHandle(pi.Process) }()
	defer func() { _ = windows.CloseHandle(pi.Thread) }()
	if err = startRestrictedWorker(pi); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	sent := make(chan error, 1)
	go func() {
		_, e := io.Copy(w, io.LimitReader(r, size+1))
		_ = w.Close()
		sent <- e
	}()
	done := make(chan error, 1)
	go func() {
		_, e := windows.WaitForSingleObject(pi.Process, windows.INFINITE)
		done <- e
	}()
	select {
	case <-ctx.Done():
		_ = windows.TerminateJobObject(job, 1)
		<-done
		return nil, ctx.Err()
	case err = <-done:
		if err != nil {
			return nil, err
		}
	}
	var code uint32
	if err = windows.GetExitCodeProcess(pi.Process, &code); err != nil || code != 0 {
		return nil, fmt.Errorf("扫描进程退出 %#x：%v", code, err)
	}
	if err = <-sent; err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(rr, 2049))
}
