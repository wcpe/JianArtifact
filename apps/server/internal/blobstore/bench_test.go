package blobstore

import (
	"bytes"
	"fmt"
	"io"
	"testing"
)

// 本文件是核心路径基准（FR-149）的 blob 流式部分：`Put`（临时文件 + 三路哈希 + 内容寻址落盘）
// 与 `Open`（可寻址读流）。两组都取 1MiB 与 64MiB，用来对照「内存占用是否与文件大小解耦」：
// 若实现整体入内存，64MiB 的 B/op 会随体积线性放大，而不是与 1MiB 基本持平。
//
// 测量纪律：存储初始化、内容生成、落盘播种一律在 b.ResetTimer() 之前；
// 读路径必须完整消费内容（io.Copy(io.Discard, ...)）并关闭后再结束计时。
//
// 配套 runbook 见 docs/CONTRIBUTING.md「性能基准（bench）」。

// benchContent 生成 size 字节的确定性内容：内容固定使基准可复现，且不会随轮次累积磁盘占用。
func benchContent(size int) []byte {
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i*31 + 7)
	}
	return content
}

// benchSizeName 把字节数渲染为 MiB 标签（用于子基准命名）。
func benchSizeName(size int) string {
	return fmt.Sprintf("%dMiB", size>>20)
}

// BenchmarkStorePut 测流式写入：写临时文件 + 边写边算 sha256/sha1/md5 + 内容去重判定。
//
// 口径说明：同一份内容重复 Put 时，首轮之后走的是**去重路径**——仍然完整写一遍临时文件并算完三路哈希，
// 只是在落盘前判定内容已存在、删掉临时文件返回；与首次落盘只差一次 rename。这样既覆盖了
// 「重复上传同一制品」的真实路径，又避免每轮留下 64MiB 的常驻副本。
func BenchmarkStorePut(b *testing.B) {
	for _, size := range []int{1 << 20, 64 << 20} {
		b.Run(benchSizeName(size), func(b *testing.B) {
			store := NewStore(b.TempDir())
			content := benchContent(size)

			b.SetBytes(int64(size))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				hash, _, _, written, err := store.Put(bytes.NewReader(content))
				if err != nil {
					b.Fatalf("Put：%v", err)
				}
				if written != int64(size) || !hashPattern.MatchString(hash) {
					b.Fatalf("Put 返回不符：size=%d hash=%q", written, hash)
				}
			}
		})
	}
}

// BenchmarkStoreOpen 测可寻址读取：打开 blob 并完整消费内容（模拟协议层把内容流回客户端）。
func BenchmarkStoreOpen(b *testing.B) {
	for _, size := range []int{1 << 20, 64 << 20} {
		b.Run(benchSizeName(size), func(b *testing.B) {
			store := NewStore(b.TempDir())
			content := benchContent(size)
			// 准备：只落盘一次，计时区间内不含写入。
			hash, _, _, _, err := store.Put(bytes.NewReader(content))
			if err != nil {
				b.Fatalf("播种 blob：%v", err)
			}

			b.SetBytes(int64(size))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rc, opened, err := store.Open(hash)
				if err != nil {
					b.Fatalf("Open：%v", err)
				}
				if opened != int64(size) {
					b.Fatalf("Open 返回大小不符：got %d want %d", opened, size)
				}
				if _, err := io.Copy(io.Discard, rc); err != nil {
					b.Fatalf("读取内容：%v", err)
				}
				if err := rc.Close(); err != nil {
					b.Fatalf("关闭内容流：%v", err)
				}
			}
		})
	}
}
