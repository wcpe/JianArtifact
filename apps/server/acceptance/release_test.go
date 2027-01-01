package acceptance

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var checksums = flag.String("checksums", "", "发布资产 SHA256SUMS 路径，指定时须与 -binary 配合")

// verifyReleaseAsset 仅接受清单中唯一同名项，校验失败必须先于首次执行。
func verifyReleaseAsset(exe, list string) error {
	f, err := os.Open(list)
	if err != nil {
		return err
	}
	defer f.Close()
	var expected string
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		if len(fields) != 2 || len(fields[0]) != 64 {
			return fmt.Errorf("发布校验清单格式错误")
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			return err
		}
		if fields[1] != filepath.Base(exe) {
			continue
		}
		if expected != "" {
			return fmt.Errorf("发布校验清单存在重名项")
		}
		expected = fields[0]
	}
	if err := scan.Err(); err != nil {
		return err
	}
	if expected == "" {
		return fmt.Errorf("清单中找不到 %s", filepath.Base(exe))
	}
	bin, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer bin.Close()
	sum := sha256.New()
	if _, err = io.Copy(sum, bin); err != nil {
		return err
	}
	if !strings.EqualFold(expected, hex.EncodeToString(sum.Sum(nil))) {
		return fmt.Errorf("发布资产 SHA-256 校验失败")
	}
	return nil
}

func TestReleaseAssetVerification(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "jianartifact-ci-windows-amd64.exe")
	list := filepath.Join(dir, "SHA256SUMS")
	good := fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte("sample")), filepath.Base(exe))
	if err := os.WriteFile(exe, []byte("sample"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		line string
		ok   bool
	}{{good, true}, {good + good, false}, {"", false}, {"bad  " + filepath.Base(exe), false}, {good + "x", false}} {
		if err := os.WriteFile(list, []byte(tc.line), 0600); err != nil {
			t.Fatal(err)
		}
		if err := verifyReleaseAsset(exe, list); (err == nil) != tc.ok {
			t.Fatalf("校验结果不符 %v", err)
		}
	}
	if err := os.WriteFile(list, []byte(good), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("unexpected"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := verifyReleaseAsset(exe, list); err == nil {
		t.Fatal("不得执行校验失败的发布资产")
	}
}
