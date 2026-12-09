package api

import (
	"runtime"
	"strings"
	"testing"
)

// TestValidateMihomoBinPath 钉住 mihomo 二进制路径的形状校验。
//
// 为什么只校验形状、不校验存在性：见 validateMihomoBinPath 的注释——
// 在请求路径上对用户输入做文件系统探测既会被静态分析判为「不可控数据用于路径表达式」，
// 也回答不了「能不能用」（那是 `mihomo -v` 能力探测的职责）。
// 这里只钉住「哪些形状必须拒绝」，防止以后有人把存在性判断加回来。
func TestValidateMihomoBinPath(t *testing.T) {
	absPath := "/opt/mihomo/bin/mihomo"
	if runtime.GOOS == "windows" {
		absPath = `C:\tools\mihomo\mihomo.exe`
	}

	cases := []struct {
		name    string
		input   string
		wantErr string // 空串表示应通过
	}{
		{name: "空串表示回自动探测", input: ""},
		{name: "仅空白同样视为未配置", input: "   "},
		{name: "纯命令名交给 PATH", input: "mihomo"},
		{name: "绝对路径合法", input: absPath},
		{name: "相对路径被拒绝", input: "./mihomo", wantErr: "绝对路径"},
		// 用平台自适应的绝对路径构造目录穿越：Windows 上 "/opt/../x" 不是绝对路径，
		// 会先被上一条规则挡住，测不到这里要钉的分支。
		{name: "上级目录引用被拒绝", input: absPath + "/../evil", wantErr: "上级目录引用"},
		{name: "过长被拒绝", input: "/" + strings.Repeat("a", 600), wantErr: "过长"},
		{name: "含 NUL 被拒绝", input: "/opt/mihomo\x00bin", wantErr: "非法字符"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateMihomoBinPath(tc.input)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("期望通过，实际报错：%v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("期望报错（含 %q），实际通过", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("错误信息应包含 %q，实际 %q", tc.wantErr, err.Error())
			}
		})
	}
}
