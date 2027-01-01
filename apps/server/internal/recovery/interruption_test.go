package recovery

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// 在离线操作的持久化边界重开目录，模拟进程中断后下一次启动所见的状态。
func TestRecoveryInterruptionBoundaries(t *testing.T) {
	for _, step := range []string{"armed", "active", "consumed", "finished", "damaged-proof", "wrong-target", "stale-source", "damaged-marker"} {
		t.Run(step, func(t *testing.T) {
			srcDir, dstDir := t.TempDir(), t.TempDir()
			src, dst := New(srcDir), New(dstDir)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			copyFile := func(from Store, key string, to Store, target string) {
				b, e := from.read(key)
				must(e)
				must(to.create(target, b))
			}
			must(src.InitSource())
			copyFile(src, "source.pub", dst, "trusted.pub")
			ticket, e := dst.NewTicket(Ticket{PackageID: "backup", RestoreID: "restore", DatabaseSHA256: Hash([]byte("db")), StateSHA256: Hash([]byte("state")), Watermark: 3, Epoch: 2})
			must(e)
			copyFile(dst, "challenge.json", src, "challenge.json")
			verify := func(Ticket) error { return nil }
			if step == "stale-source" {
				if !errors.Is(src.Seal(ticket.StateSHA256, 2, 4, verify), ErrProof) {
					t.Fatal("过时源状态不能签发")
				}
				must(src.CheckSource())
				return
			}
			must(src.Seal(ticket.StateSHA256, 2, 3, verify))
			copyFile(src, "sealed.json", dst, "transfer.json")
			must(dst.Arm(ticket))
			if step == "armed" || step == "damaged-marker" {
				if step == "damaged-marker" {
					must(os.WriteFile(filepath.Join(dst.Dir, "applying.json"), []byte("{"), 0600))
				}
				if New(dstDir).CheckBoot() == nil {
					t.Fatal("替库未核对完成不能启动")
				}
				return
			}
			must(dst.Activated(ticket))
			if step == "active" {
				must(New(dstDir).CheckBoot())
				if New(dstDir).CheckBinding(nil, "normal") == nil {
					t.Fatal("库内外状态不一致仍放行")
				}
				must(New(dstDir).CheckBinding(&ticket.RestoreID, "isolated"))
				return
			}
			if step == "damaged-proof" || step == "wrong-target" {
				file := "transfer.json"
				if step == "wrong-target" {
					file = "target.id"
				}
				must(os.WriteFile(filepath.Join(dst.Dir, file), []byte(randomID()), 0600))
				if New(dstDir).CheckBoot() == nil {
					t.Fatal("无效目标或证明仍放行")
				}
				return
			}
			must(dst.Consume(ticket))
			if step == "consumed" {
				if New(dstDir).CheckBoot() == nil || New(dstDir).Consume(ticket) == nil {
					t.Fatal("确认中断后不得重复消费或启动")
				}
				return
			}
			must(dst.Finish(ticket))
			must(New(dstDir).CheckBoot())
			if New(dstDir).CheckEpoch(ticket.Epoch) == nil {
				t.Fatal("回退库被接受")
			}
			must(New(dstDir).CheckEpoch(ticket.Epoch + 1))
		})
	}
}
