package protocol

import "testing"

// TestClientRequestsRevalidationParsesDirectives 是 B4a-1 回归测试。
//
// 原先用子串匹配 `max-age=0`，会把 `max-age=060`（RFC 9111 的 delta-seconds 允许前导 0，
// 实际是 60 秒）、`s-maxage=0`、`max-age=00` 都误判成强刷信号，让这些客户端每次读
// 都跳过负缓存回源。现在按逗号拆分后逐条比较。
func TestClientRequestsRevalidationParsesDirectives(t *testing.T) {
	cases := []struct {
		name         string
		cacheControl string
		pragma       string
		want         bool
	}{
		{"no-cache 直接命中", "no-cache", "", true},
		{"no-cache 混合其它指令", "max-age=300, no-cache", "", true},
		{"max-age=0 命中", "max-age=0", "", true},
		{"max-age=0 带引号", `max-age="0"`, "", true},
		{"Pragma 命中", "", "no-cache", true},
		{"大小写不敏感", "No-Cache", "", true},

		// 以下都不该被当成强刷：子串匹配会把它们全部误判。
		{"max-age=060 是 60 秒", "max-age=060", "", false},
		{"max-age=00 不是 0 秒语义", "max-age=00", "", false},
		{"s-maxage=0 只约束共享缓存", "s-maxage=0", "", false},
		{"max-age=300 正常缓存", "max-age=300", "", false},
		{"空头", "", "", false},
		{"无关指令", "no-store, private", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := clientRequestsRevalidation(tc.cacheControl, tc.pragma); got != tc.want {
				t.Fatalf("Cache-Control=%q Pragma=%q：期望 %v，实际 %v",
					tc.cacheControl, tc.pragma, tc.want, got)
			}
		})
	}
}
