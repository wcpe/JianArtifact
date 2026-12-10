package upstream

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestTailBufferKeepsOnlyTail 验证 stderr 缓冲不会无限增长。
// 用 bytes.Buffer 承接子进程 stderr 时，一个反复告警的进程能让它涨到 OOM，
// 因此必须限长并只保留尾部（启动失败的诊断信息总在最后几行）。
func TestTailBufferKeepsOnlyTail(t *testing.T) {
	buf := newTailBuffer(64)
	for i := 0; i < 200; i++ {
		if _, err := buf.Write([]byte("0123456789")); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}
	got := buf.String()
	if len(got) != 64 {
		t.Fatalf("缓冲应被限制为 64 字节，实际 %d", len(got))
	}
	// 尾部内容应是最新写入的数据。
	if !strings.HasSuffix(got, "89") {
		t.Fatalf("应保留最新写入的尾部数据，得 %q", got)
	}
}

// TestTailBufferConcurrentAccess 覆盖「拷贝 goroutine 写入 vs 读取」的并发场景：
// 原实现用无锁 bytes.Buffer，在 stopInstance 等待超时后读 stderr 会与之竞态。
func TestTailBufferConcurrentAccess(t *testing.T) {
	buf := newTailBuffer(128)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 500; i++ {
			_, _ = buf.Write([]byte("line\n"))
		}
	}()
	// 并发读取：不加锁的缓冲会在这里被 -race 检出。
	for i := 0; i < 100; i++ {
		_ = buf.String()
	}
	<-done
	if buf.String() == "" {
		t.Fatal("并发写入后不应为空")
	}
}

// TestSanitizeMihomoStderrFlattensLines 验证子进程 stderr 被压成单行且裁短：
// 该文本会进入 API 响应，必须去掉换行（防日志注入）并限制长度。
func TestSanitizeMihomoStderrFlattensLines(t *testing.T) {
	raw := "level=error msg=\"parse config failed\"\r\n  proxies[0].password: hunter2\nnext-line\n"
	got := sanitizeMihomoStderr(raw)
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("结果不应含换行，得 %q", got)
	}
	if strings.Contains(got, "  ") {
		t.Fatalf("连续空白应被压缩，得 %q", got)
	}
	long := strings.Repeat("x", 2000)
	if len(sanitizeMihomoStderr(long)) > 240 {
		t.Fatal("超长 stderr 应被裁短到 240 字节以内")
	}
	if sanitizeMihomoStderr("   \n  ") != "" {
		t.Fatal("纯空白应归为空串")
	}
}

// TestMinimalMihomoEnvDoesNotLeakSecrets 是 M-4 回归测试：
// 默认继承 os.Environ() 会把本进程密钥交给第三方（GPL）子进程。
func TestMinimalMihomoEnvDoesNotLeakSecrets(t *testing.T) {
	t.Setenv("JIAN_JWT_SECRET", "super-secret-jwt")
	t.Setenv("JIAN_OUTBOUND_PROXY_KEY", strings.Repeat("a", 64))
	t.Setenv("JIAN_UPSTREAM_CREDENTIAL_MAVEN", "user:pass")

	workDir := t.TempDir()
	env := minimalMihomoEnv(workDir)
	for _, entry := range env {
		for _, secret := range []string{"super-secret-jwt", strings.Repeat("a", 64), "user:pass"} {
			if strings.Contains(entry, secret) {
				t.Fatalf("mihomo 环境变量泄露了本进程密钥：%s", entry)
			}
		}
	}
	// 必须带上工作目录相关的两项，否则 mihomo 会把缓存写到数据目录之外。
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "HOME="+workDir) || !strings.Contains(joined, "TMPDIR="+workDir) {
		t.Fatalf("应把 HOME/TMPDIR 指向工作目录，得 %v", env)
	}
}

// TestValidMihomoServerHostRejectsControlChars 验证 server 字段不接受控制字符：
// 该字段会进入 config.yaml 并出现在审计日志里的 endpointPreview 中。
func TestValidMihomoServerHostRejectsControlChars(t *testing.T) {
	good := []string{"hk.example.com", "1.2.3.4", "2001:db8::1", "[2001:db8::1]", "node-01_a.example"}
	for _, s := range good {
		if !validMihomoServerHost(s) {
			t.Fatalf("合法 server 被拒绝：%q", s)
		}
	}
	bad := []string{"", "host with space", "host\x00evil", "host\x1b[31m", "host/path", "user@host", strings.Repeat("a", 256)}
	for _, s := range bad {
		if validMihomoServerHost(s) {
			t.Fatalf("非法 server 应被拒绝：%q", s)
		}
	}
}

// TestValidateAndNormalizeMihomoNodeDropsUnknownKeys 是 m-3 回归测试：
// proxies[0] 会原样进入 mihomo 运行配置，未知键（dialer-proxy / interface-name 等）
// 能改变子进程的网络行为，必须按白名单丢弃。
func TestValidateAndNormalizeMihomoNodeDropsUnknownKeys(t *testing.T) {
	node, preview, err := validateAndNormalizeMihomoNode(map[string]any{
		"type":           "vless",
		"server":         "hk.example.com",
		"port":           443,
		"uuid":           "11111111-1111-1111-1111-111111111111",
		"dialer-proxy":   "another-group",
		"interface-name": "eth9",
		"routing-mark":   99,
		"tun":            map[string]any{"enable": true},
	})
	if err != nil {
		t.Fatalf("合法节点构造失败：%v", err)
	}
	for _, forbidden := range []string{"dialer-proxy", "interface-name", "routing-mark", "tun"} {
		if _, exists := node[forbidden]; exists {
			t.Fatalf("未知键 %q 不应进入节点配置", forbidden)
		}
	}
	if node["uuid"] != "11111111-1111-1111-1111-111111111111" {
		t.Fatal("白名单内的字段应保留")
	}
	if strings.Contains(preview, "11111111") {
		t.Fatalf("预览不得泄露 uuid：%q", preview)
	}
}

// TestMihomoManagerCleanupStaleWorkDirs 验证启动期清扫残留的明文配置目录。
func TestMihomoManagerCleanupStaleWorkDirs(t *testing.T) {
	dataDir := t.TempDir()
	base := filepath.Join(dataDir, "tmp", "mihomo")
	stale := filepath.Join(base, "proxy-1")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatalf("准备残留目录失败：%v", err)
	}
	if err := os.WriteFile(filepath.Join(stale, "config.yaml"), []byte("password: leaked"), 0o600); err != nil {
		t.Fatalf("写入残留配置失败：%v", err)
	}
	// 非 proxy-* 目录不应被误删。
	keep := filepath.Join(base, "keepme")
	if err := os.MkdirAll(keep, 0o700); err != nil {
		t.Fatalf("准备保留目录失败：%v", err)
	}

	mgr := NewMihomoManager("", dataDir)
	if removed := mgr.CleanupStaleWorkDirs(); removed != 1 {
		t.Fatalf("应清理 1 个遗留目录，实际 %d", removed)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("残留的 proxy-* 目录应被删除")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("非 proxy-* 目录不应被删除")
	}
}

// TestMihomoManagerBackoffPreventsCrashLoop 是 M-3 回归测试：
// 坏节点配置会让 mihomo 秒退；没有退避时**每个回源请求**都会 fork 一次进程。
func TestMihomoManagerBackoffPreventsCrashLoop(t *testing.T) {
	mgr := NewMihomoManager("", t.TempDir())
	// 模拟连续启动失败。
	mgr.recordStartupFailure(1)
	mgr.recordStartupFailure(1)
	mgr.recordStartupFailure(1)

	err := mgr.checkBackoff(1)
	if !errors.Is(err, ErrProxyUnavailable) {
		t.Fatalf("冷却期内应快速失败并返回 ErrProxyUnavailable，得 %v", err)
	}
	// 未失败的代理不受影响。
	if err := mgr.checkBackoff(2); err != nil {
		t.Fatalf("未失败的代理不应被冷却，得 %v", err)
	}
	// 成功后清除退避。
	mgr.clearBackoff(1)
	if err := mgr.checkBackoff(1); err != nil {
		t.Fatalf("清除退避后应可重试，得 %v", err)
	}
}

// TestStopAllInstancesStopsRunningButKeepsBackoff 钉住路径变更的实例收敛语义。
//
// 设置里换 mihomo 路径的语义是「下一次拉起按新路径」——在跑实例不退出就永远
// 没有下一次拉起，于是路径修改静默不生效（审查回归）。StopAllInstances 必须把
// 在跑实例全部停掉，同时**保留退避计数**：路径错误导致的连续失败不该被
// 「换了个路径」这个动作洗白，冷却还要继续保护回源链路。
func TestStopAllInstancesStopsRunningButKeepsBackoff(t *testing.T) {
	mgr := NewMihomoManager("", t.TempDir())

	cmd := exec.Command(os.Args[0], "-test.run=TestHelperProcessStaysAlive", "--")
	cmd.Env = append(os.Environ(), "GO_WANT_MIHOMO_TEST_HELPER=1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动陪跑进程：%v", err)
	}
	inst := &managedMihomo{
		cmd:     cmd,
		done:    make(chan struct{}),
		workDir: t.TempDir(),
	}
	go func() {
		_ = cmd.Wait()
		close(inst.done)
	}()
	mgr.instances[7] = inst
	mgr.recordStartupFailure(7)

	mgr.StopAllInstances()

	mgr.mu.Lock()
	remaining := len(mgr.instances)
	backoffKept := mgr.backoff[7] != nil
	mgr.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("StopAllInstances 后不应残留实例，实际 %d 个", remaining)
	}
	if !backoffKept {
		t.Fatalf("退避计数应保留（路径错误导致的连续失败不该被换路径洗白）")
	}
	select {
	case <-inst.done:
	case <-time.After(3 * time.Second):
		t.Fatalf("陪跑进程应被终止")
	}
}

// TestHelperProcessStaysAlive 不是测试：是给 StopAllInstances 测试当「在跑实例」
// 的陪跑进程，收到环境变量标记后阻塞直至被杀。
func TestHelperProcessStaysAlive(t *testing.T) {
	if os.Getenv("GO_WANT_MIHOMO_TEST_HELPER") != "1" {
		return
	}
	select {}
}

// TestMihomoManagerStartSemRespectsContext 验证等启动锁可被 ctx 取消。
//
// 冷启动含进程派生与最长 5s 端口等待。原先用 sync.Mutex，排队的请求无法在自身
// 超时/取消时退出，客户端已放弃后仍继续占着 goroutine 与连接；且全局一把锁会让
// N 个代理首次回源串行等待 5N 秒。
func TestMihomoManagerStartSemRespectsContext(t *testing.T) {
	t.Parallel()
	mgr := NewMihomoManager("", t.TempDir())

	// 先占住代理 1 的启动权，模拟一次正在进行的冷启动。
	release, err := mgr.acquireStartSem(context.Background(), 1)
	if err != nil {
		t.Fatalf("首次获取启动权失败：%v", err)
	}

	// 同代理的第二个请求在 50ms 后超时，必须返回 ctx 的错误而不是无限等待。
	cancelled, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := mgr.acquireStartSem(cancelled, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("等锁期间 ctx 超时应返回 DeadlineExceeded，得 %v", err)
	}

	// 不同代理互不阻塞：代理 2 在代理 1 仍被占用时也应立即拿到启动权。
	otherRelease, err := mgr.acquireStartSem(context.Background(), 2)
	if err != nil {
		t.Fatalf("不同代理不应互相阻塞，得 %v", err)
	}
	otherRelease()

	// 释放后同代理可再次获取。
	release()
	again, err := mgr.acquireStartSem(context.Background(), 1)
	if err != nil {
		t.Fatalf("释放后应可重新获取启动权，得 %v", err)
	}
	again()
}

// TestSocks5HandshakeProbeRejectsImpostor 是 CU-3 回归测试。
//
// pickFreeLoopbackPort 拿到端口后立即 Close，到 mihomo 真正 bind 之间存在 TOCTOU
// 窗口。若端口被别的本地进程抢占，裸 TCP 探测同样会「拨通」并判定就绪，之后经该代理
// 的回源（目标 URL + 随机认证口令）会发给那个陌生进程。真实握手探测必须拒绝它。
func TestSocks5HandshakeProbeRejectsImpostor(t *testing.T) {
	t.Parallel()

	impostors := []struct {
		name string
		// serve 模拟抢占端口的不同形态；返回后连接关闭。
		serve func(net.Conn)
	}{
		{
			// 最朴素：只接受 TCP 连接，什么都不回 —— 裸探测会当成「就绪」。
			name:  "接受连接但静默",
			serve: func(net.Conn) {},
		},
		{
			// 假冒 SOCKS5 但声明「无需认证」，想让我们跳过口令校验。
			name: "声称无需认证",
			serve: func(c net.Conn) {
				_, _ = io.ReadFull(c, make([]byte, 3))
				_, _ = c.Write([]byte{0x05, 0x00})
			},
		},
		{
			// 假冒 SOCKS5 且声称支持口令认证，但口令必然不匹配。
			name: "认证返回失败",
			serve: func(c net.Conn) {
				_, _ = io.ReadFull(c, make([]byte, 3))
				_, _ = c.Write([]byte{0x05, 0x02})
				_, _ = io.ReadFull(c, make([]byte, 2))
				_, _ = c.Write([]byte{0x01, 0x01})
			},
		},
	}

	for _, tc := range impostors {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("监听失败：%v", err)
			}
			defer func() { _ = srv.Close() }()
			go func() {
				for {
					conn, acceptErr := srv.Accept()
					if acceptErr != nil {
						return
					}
					go func(c net.Conn) {
						defer func() { _ = c.Close() }()
						tc.serve(c)
					}(conn)
				}
			}()

			port := srv.Addr().(*net.TCPAddr).Port
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := socks5HandshakeProbe(ctx, port, "jian", "unknown-secret"); err == nil {
				t.Fatal("抢占端口的陌生进程必须被握手探测拒绝，否则回源流量会发给它")
			}
		})
	}
}

// TestSocks5HandshakeProbeAcceptsMatchingAuth 确认探测本身不会误杀真正的 mihomo：
// 一个按 RFC 1929 校验口令的 SOCKS5 服务端应通过，而口令不匹配必须被拒绝。
func TestSocks5HandshakeProbeAcceptsMatchingAuth(t *testing.T) {
	t.Parallel()
	const wantUser, wantPass = "jian", "correct-horse"

	srv, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败：%v", err)
	}
	defer func() { _ = srv.Close() }()
	go func() {
		for {
			conn, acceptErr := srv.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				if _, err := io.ReadFull(c, make([]byte, 3)); err != nil {
					return
				}
				if _, err := c.Write([]byte{0x05, 0x02}); err != nil {
					return
				}
				head := make([]byte, 2)
				if _, err := io.ReadFull(c, head); err != nil {
					return
				}
				user := make([]byte, int(head[1]))
				if _, err := io.ReadFull(c, user); err != nil {
					return
				}
				plen := make([]byte, 1)
				if _, err := io.ReadFull(c, plen); err != nil {
					return
				}
				pass := make([]byte, int(plen[0]))
				if _, err := io.ReadFull(c, pass); err != nil {
					return
				}
				if string(user) == wantUser && string(pass) == wantPass {
					_, _ = c.Write([]byte{0x01, 0x00})
					return
				}
				_, _ = c.Write([]byte{0x01, 0x01})
			}(conn)
		}
	}()

	port := srv.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := socks5HandshakeProbe(ctx, port, wantUser, wantPass); err != nil {
		t.Fatalf("口令正确的 SOCKS5 服务端不应被拒绝，得 %v", err)
	}
	// 口令不匹配必须拒绝：证明我们确实校验了口令，而不是只看方法协商。
	if err := socks5HandshakeProbe(ctx, port, wantUser, "wrong"); err == nil {
		t.Fatal("口令不匹配时必须拒绝")
	}
}

// TestMihomoManagerBackoffGrowsExponentially 验证退避时长按失败次数递增且有上限。
// TestMihomoManagerBackoffGrowsExponentially 验证退避时长按失败次数递增且有上限。
func TestMihomoManagerBackoffGrowsExponentially(t *testing.T) {
	mgr := NewMihomoManager("", t.TempDir())
	var waits []time.Duration
	for i := 0; i < 10; i++ {
		mgr.recordStartupFailure(1)
		mgr.mu.Lock()
		waits = append(waits, time.Until(mgr.backoff[1].until))
		mgr.mu.Unlock()
	}
	if waits[0] >= waits[2] {
		t.Fatalf("退避应递增：%v", waits[:3])
	}
	last := waits[len(waits)-1]
	if last > mihomoStartupBackoffMax+time.Second {
		t.Fatalf("退避不应超过上限 %v，实际 %v", mihomoStartupBackoffMax, last)
	}
}

// TestMihomoManagerCapabilitiesReportsUnavailableForBrokenBinary 是 m-2 回归测试：
// 找到文件不等于能执行（架构不符、缺动态库），此时不能报 Available=true。
func TestMihomoManagerCapabilitiesReportsUnavailableForBrokenBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("用 shell 脚本模拟不可执行的二进制，仅适用于类 Unix")
	}
	dir := t.TempDir()
	broken := filepath.Join(dir, "mihomo")
	// 无执行位的普通文件：Stat 成功但无法 exec。
	if err := os.WriteFile(broken, []byte("not a binary"), 0o600); err != nil {
		t.Fatalf("准备假二进制失败：%v", err)
	}
	mgr := NewMihomoManager(broken, dir)
	caps := mgr.Capabilities(context.Background())
	if caps.Available {
		t.Fatal("不可执行的二进制不应报 Available=true")
	}
}

// TestMihomoManagerInvalidateCapabilitiesPicksUpNewProvider 钉住「设置里改了路径，
// 下一次能力探测立即反映新值」这条语义。
//
// 回归背景：路径读取器本身是动态的，但 Capabilities 有 30s TTL 缓存。
// 保存设置时若不显式失效，界面在这段时间里仍显示旧路径的探测结果，
// 运维会以为保存没生效（真机验证时就复现了这个现象）。
func TestMihomoManagerInvalidateCapabilitiesPicksUpNewProvider(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("用 shell 脚本模拟二进制，仅适用于类 Unix")
	}
	dir := t.TempDir()
	good := filepath.Join(dir, "mihomo")
	// 一个能成功执行并打印版本的脚本：只需通过 -v 探测。
	if err := os.WriteFile(good, []byte("#!/bin/sh\necho 'Mihomo Meta v9.9.9 test'\n"), 0o700); err != nil {
		t.Fatalf("准备假二进制失败：%v", err)
	}

	mgr := NewMihomoManager("", dir)
	var current string
	mgr.SetBinProvider(func() string { return current })

	// 先探测一次：此时 provider 返回空，且 configuredBin 也为空，应不可用。
	if caps := mgr.Capabilities(context.Background()); caps.Available {
		t.Fatal("尚未配置路径时不应可用")
	}

	// 改成可用路径：不失效的话缓存仍返回上一次的不可用结果。
	current = good
	mgr.InvalidateCapabilities()
	caps := mgr.Capabilities(context.Background())
	if !caps.Available {
		t.Fatal("失效缓存后应按新 provider 路径探测到可用")
	}
	if caps.BinaryPath != good {
		t.Fatalf("应报告新路径 %q，实际 %q", good, caps.BinaryPath)
	}
	if !strings.Contains(caps.Version, "v9.9.9") {
		t.Fatalf("应解析出版本号，实际 %q", caps.Version)
	}
}
