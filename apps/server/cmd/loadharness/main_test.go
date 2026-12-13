package main

import "testing"

func TestLoopbackListenAddress(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{input: "127.0.0.1:0", want: "127.0.0.1:0"},
		{input: "[::1]:0", want: "[::1]:0"},
		{input: "localhost:0", want: "127.0.0.1:0"},
		{input: ":0"},
		{input: "0.0.0.0:0"},
		{input: "[::]:0"},
		{input: "example.com:0"},
	}
	for _, tc := range tests {
		got, err := loopbackListenAddress(tc.input)
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("监听地址 %q：得到 %q（错误 %v），预期 %q", tc.input, got, err, tc.want)
		}
	}
}
