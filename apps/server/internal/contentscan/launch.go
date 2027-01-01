package contentscan

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
)

// Runner 为扫描器的受限执行边界，只接收字节和长度。
type Runner func(context.Context, io.Reader, int64) ([]byte, error)

// Check 只在父进程识别固定魔数。归档结构一律交给无主机目录、无外网的受限子进程。
func Check(ctx context.Context, r io.Reader, size int64, digest string, run Runner) error {
	_, err := Analyze(ctx, r, size, digest, run)
	return err
}

// Analyze 对普通字节流仅做有界特征匹配。归档和格式清单解析由隔离进程执行。
func Analyze(ctx context.Context, r io.Reader, size int64, digest string, run Runner) (Evidence, error) {
	var evidence Evidence
	var header [512]byte
	n, err := io.ReadFull(r, header[:])
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return evidence, ErrBlocked
	}
	if archiveKind(header[:n]) == "" {
		all := io.MultiReader(bytes.NewReader(header[:n]), r)
		count, e := io.Copy(io.Discard, &sensitiveReader{r: io.LimitReader(all, size+1), e: &evidence})
		if e != nil || count != size {
			return evidence, ErrBlocked
		}
		if evidence.Review {
			return evidence, ErrReview
		}
		return evidence, nil
	}
	if run == nil {
		return evidence, ErrBlocked
	}
	out, e := run(ctx, io.MultiReader(bytes.NewReader(header[:n]), r), size)
	if e != nil {
		return evidence, ErrBlocked
	}
	if len(out) > 2048 {
		return evidence, ErrBlocked
	}
	status, extra, has := strings.Cut(string(out), "\n")
	if has {
		var rules []string
		if json.Unmarshal([]byte(extra), &rules) != nil {
			return evidence, ErrBlocked
		}
		for _, code := range rules {
			if !slices.Contains(allowed, code) {
				return evidence, ErrBlocked
			}
			evidence.mark(code)
		}
	}
	switch status {
	case "ok " + digest:
		if !evidence.Review {
			return evidence, nil
		}
	case "invalid " + digest:
		return evidence, ErrInvalid
	case "review " + digest:
		if evidence.Review {
			return evidence, ErrReview
		}
	}
	return evidence, ErrBlocked
}
