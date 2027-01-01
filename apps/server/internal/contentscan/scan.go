// Package contentscan 在受限子进程读取候选。归档只流式遍历，绝不执行或释放到宿主目录。
package contentscan

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path"
	"strings"
)

const (
	maxInput    = 64 << 20
	maxExpanded = 192 << 20
	maxEntries  = 10000
	maxDepth    = 3
)

var (
	ErrInvalid = errors.New("归档结构或完整性不合规")
	ErrBlocked = errors.New("scan_environment_blocked")
)

func archiveKind(buf []byte) string {
	switch {
	case bytes.HasPrefix(buf, []byte("PK\x03\x04")), bytes.HasPrefix(buf, []byte("PK\x05\x06")), bytes.HasPrefix(buf, []byte("PK\x07\x08")):
		return "zip"
	case bytes.HasPrefix(buf, []byte{31, 139}):
		return "gzip"
	case len(buf) > 262 && string(buf[257:262]) == "ustar":
		return "tar"
	}
	return ""
}

type budget struct {
	entries, remaining int
	Evidence
}

func (b *budget) entry(name string, seen map[string]bool) error {
	b.entries++
	name = strings.TrimSuffix(name, "/")
	name = strings.TrimPrefix(name, "./")
	if b.entries > maxEntries || len(name) > 4096 || name == "" || name == "." || name == ".." || path.IsAbs(name) || strings.ContainsAny(name, "\\:\x00") || strings.HasPrefix(name, "../") || path.Clean(name) != name || seen[name] {
		return ErrInvalid
	}
	seen[name] = true
	return nil
}

func (b *budget) member(name string, r io.Reader, depth int) error {
	b.inspectName(name)
	limited := &io.LimitedReader{R: r, N: int64(b.remaining) + 1}
	before := limited.N
	src := bufio.NewReader(&sensitiveReader{r: limited, e: &b.Evidence})
	sample, err := src.Peek(512)
	if err != nil && err != io.EOF {
		return ErrInvalid
	}
	k := archiveKind(sample)
	kind := manifestKind(name)
	if kind != "" && k != "" {
		return ErrInvalid
	}
	if bytes.HasPrefix(sample, []byte{0x7f, 'E', 'L', 'F'}) || bytes.HasPrefix(sample, []byte("MZ")) {
		b.mark("executable")
	}
	var data []byte
	switch {
	case kind != "":
		data, err = io.ReadAll(io.LimitReader(src, (2<<20)+1))
		if err != nil || b.manifest(kind, data) != nil {
			return ErrInvalid
		}
	case k != "":
		data, err = io.ReadAll(io.LimitReader(src, maxInput+1))
		if len(data) > maxInput {
			return ErrInvalid
		}
	default:
		_, err = io.Copy(io.Discard, src)
	}
	if err != nil || limited.N == 0 {
		return ErrInvalid
	}
	b.remaining -= int(before - limited.N)
	if k != "" {
		return b.inspect(data, depth+1)
	}
	return nil
}
func (b *budget) inspect(data []byte, depth int) error {
	k := archiveKind(data)
	if k == "" {
		return nil
	}
	if depth >= maxDepth {
		return ErrInvalid
	}
	seen := make(map[string]bool)
	switch k {
	case "zip":
		z, e := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if e != nil {
			return ErrInvalid
		}
		for _, f := range z.File {
			if (!f.Mode().IsRegular() && !f.Mode().IsDir()) || f.Flags&1 != 0 || b.entry(f.Name, seen) != nil {
				return ErrInvalid
			}
			if f.Mode().IsDir() {
				if f.UncompressedSize64 != 0 {
					return ErrInvalid
				}
				continue
			}
			if f.UncompressedSize64 > uint64(b.remaining) {
				return ErrInvalid
			}
			r, err := f.Open()
			if err != nil {
				return ErrInvalid
			}
			err = b.member(f.Name, r, depth)
			if r.Close() != nil || err != nil {
				return ErrInvalid
			}
		}
	case "gzip":
		r, e := gzip.NewReader(bytes.NewReader(data))
		if e != nil {
			return ErrInvalid
		}
		e = b.member("", r, depth)
		if r.Close() != nil || e != nil {
			return ErrInvalid
		}
	case "tar":
		r := tar.NewReader(bytes.NewReader(data))
		for {
			h, e := r.Next()
			if e == io.EOF {
				break
			}
			if e != nil || b.entry(h.Name, seen) != nil {
				return ErrInvalid
			}
			if h.Typeflag == tar.TypeDir {
				continue
			}
			if h.Typeflag != tar.TypeReg || h.Size > int64(b.remaining) || b.member(h.Name, r, depth) != nil {
				return ErrInvalid
			}
		}
	}
	return nil
}

// Worker 只从标准输入读取一次，结果固定为判定和实际字节摘要。
func Worker(r io.Reader, w io.Writer, size int64) error {
	if size < 0 || size > maxInput {
		return ErrInvalid
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return err
	}
	var extra [1]byte
	if n, err := r.Read(extra[:]); n != 0 || err != io.EOF {
		return ErrInvalid
	}
	digest := sha256.Sum256(data)
	b := budget{remaining: maxExpanded}
	status := "ok "
	if archiveKind(data) == "" || b.inspect(data, 0) != nil {
		status = "invalid "
	}
	if status == "ok " && b.Review {
		status = "review "
	}
	response := status + hex.EncodeToString(digest[:])
	if len(b.Rules) > 0 {
		rules, _ := json.Marshal(b.Rules)
		response += "\n" + string(rules)
	}
	_, err := io.WriteString(w, response)
	return err
}
