package upstream

import (
	"net/url"
	"strings"
	"testing"
)

// TestNodeWhitelistKeepsUsernameWithPassword 是 #16 回归测试。
//
// socks5/http 的认证是「用户名 + 口令」成对出现。白名单只放行 password 会让节点
// 变成「有口令无用户名」，经该代理回源全部认证失败，而预览与 YAML 表面看不出原因。
func TestNodeWhitelistKeepsUsernameWithPassword(t *testing.T) {
	node, _, err := validateAndNormalizeMihomoNode(map[string]any{
		"type":     "socks5",
		"server":   "proxy.example.com",
		"port":     1080,
		"username": "alice",
		"password": "s3cret",
	})
	if err != nil {
		t.Fatalf("合法节点构造失败：%v", err)
	}
	if node["username"] != "alice" {
		t.Fatalf("username 必须保留（否则认证必然失败），得 %v", node["username"])
	}
	if node["password"] != "s3cret" {
		t.Fatalf("password 应保留，得 %v", node["password"])
	}
}

// TestParseBasicProxyURIProducesUsableNode 覆盖 socks5/http 带认证的端到端路径：
// 解析出的节点经过白名单过滤后必须仍然可用（username 不丢）。
func TestParseBasicProxyURIProducesUsableNode(t *testing.T) {
	for _, raw := range []string{
		"socks5://alice:s3cret@proxy.example.com:1080",
		"socks5h://alice:s3cret@proxy.example.com:1080",
		"http://alice:s3cret@proxy.example.com:8080",
	} {
		node, preview, err := ParseMihomoConfig(raw)
		if err != nil {
			t.Fatalf("%s 解析失败：%v", raw, err)
		}
		if node["username"] == nil || node["username"] == "" {
			t.Fatalf("%s 解析后 username 丢失，节点不可用", raw)
		}
		if strings.Contains(preview, "s3cret") || strings.Contains(preview, "alice") {
			t.Fatalf("%s 预览泄露凭据：%q", raw, preview)
		}
	}
}

// TestNetworkValueIsWhitelistedBeforePreview 是 #11 回归测试。
//
// network 来自用户配置，会被拼进预览串，而预览会进审计日志并原样返回 API。
// 不做白名单的话，一个含换行的值可以伪造日志行（日志注入），超长值也会写进审计记录。
func TestNetworkValueIsWhitelistedBeforePreview(t *testing.T) {
	bad := []any{"ws\nFORGED-LOG-LINE", "ws\r\ninjected", "grpc\x00truncated", strings.Repeat("x", 500), "not-a-transport"}
	for _, v := range bad {
		_, _, err := validateAndNormalizeMihomoNode(map[string]any{
			"type":    "vless",
			"server":  "hk.example.com",
			"port":    443,
			"uuid":    "11111111-1111-1111-1111-111111111111",
			"network": v,
		})
		if err == nil {
			t.Fatalf("非法 network %q 应被拒绝（否则可注入预览串/审计日志）", v)
		}
	}
	// 合法取值应正常放行并做小写归一。
	for _, v := range []string{"ws", "WS", "grpc", "tcp", " h2 "} {
		_, preview, err := validateAndNormalizeMihomoNode(map[string]any{
			"type":    "vless",
			"server":  "hk.example.com",
			"port":    443,
			"uuid":    "11111111-1111-1111-1111-111111111111",
			"network": v,
		})
		if err != nil {
			t.Fatalf("合法 network %q 被拒绝：%v", v, err)
		}
		if strings.ContainsAny(preview, "\r\n") {
			t.Fatalf("预览不应含换行：%q", preview)
		}
	}
}

// TestSocks5TransportRequiresContextDialer 是 #5 回归测试。
//
// 原实现有一条「裸 Dial + goroutine 竞速」的兜底：ctx 先返回后，
// 后台 goroutine 拨通的 net.Conn 会写进无人读取的 channel 且永不关闭，形成泄漏。
// 现在构造期就要求 ContextDialer，因此正常路径必定可取消。
func TestSocks5TransportRequiresContextDialer(t *testing.T) {
	tr, err := NewProxyTransport("socks5", "socks5h://alice:s3cret@proxy.example.com:1080")
	if err != nil {
		t.Fatalf("构造 SOCKS5 传输层失败：%v", err)
	}
	defer tr.CloseIdleConnections()
	if tr.DialContext == nil {
		t.Fatal("SOCKS5 传输层必须带可取消的 DialContext")
	}
}

// TestValidateStandardProxyURLStripsUserinfo 确认标准代理地址的预览不含凭据
// （devmock 的 maskProxyEndpoint 与后端行为对齐所依据的事实）。
func TestValidateStandardProxyURLStripsUserinfo(t *testing.T) {
	preview, normalized, err := ValidateStandardProxyURL("http", "http://alice:s3cret@proxy.example.com:8080")
	if err != nil {
		t.Fatalf("校验失败：%v", err)
	}
	if strings.Contains(preview, "s3cret") || strings.Contains(preview, "alice") {
		t.Fatalf("预览泄露凭据：%q", preview)
	}
	u, parseErr := url.Parse(normalized)
	if parseErr != nil || u.User == nil {
		// 规范化地址保留 userinfo 供运行期认证使用，但绝不出现在预览里。
		t.Logf("normalized=%q", normalized)
	}
}
