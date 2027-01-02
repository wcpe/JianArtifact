package contentscan

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
)

const maxLayer = 512 << 20

var validLayer = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

type LayerResult struct {
	Digest    string   `json:"digest"`
	Encoding  string   `json:"encoding"`
	Entries   int      `json:"entries"`
	Whiteouts int      `json:"whiteouts"`
	Review    bool     `json:"review"`
	Rules     []string `json:"rules"`
}

// linkEscapes 仅对归档路径分段计数，不在宿主文件系统解析或创建链接。
func linkEscapes(h *tar.Header) bool {
	if h.Linkname == "" || path.IsAbs(h.Linkname) || strings.ContainsAny(h.Linkname, "\\:") {
		return true
	}
	depth := 0
	if h.Typeflag == tar.TypeSymlink {
		depth = strings.Count(strings.TrimPrefix(h.Name, "./"), "/")
	}
	for _, seg := range strings.Split(h.Linkname, "/") {
		switch seg {
		case ".", "":
			continue
		case "..":
			depth--
			if depth < 0 {
				return true
			}
		default:
			depth++
		}
	}
	return false
}

// LayerWorker 在受限子进程流式遍历单层，禁止落盘或执行。
func LayerWorker(src io.Reader, w io.Writer, size int64) error {
	if size <= 0 || size > maxLayer {
		return ErrInvalid
	}
	sum := sha256.New()
	raw := &io.LimitedReader{R: io.TeeReader(src, sum), N: size + 1}
	reader := bufio.NewReader(raw)
	var stream io.Reader = reader
	result := LayerResult{Encoding: "tar"}
	sig, err := reader.Peek(4)
	if err != nil {
		return ErrInvalid
	}
	switch {
	case sig[0] == 31 && sig[1] == 139:
		gz, e := gzip.NewReader(reader)
		if e != nil {
			return ErrInvalid
		}
		defer gz.Close()
		result.Encoding = "gzip"
		stream = gz
	case string(sig) == "\x28\xb5\x2f\xfd":
		z, e := zstd.NewReader(reader, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(64<<20))
		if e != nil {
			return ErrInvalid
		}
		defer z.Close()
		result.Encoding = "zstd"
		stream = z
	}
	limited := &io.LimitedReader{R: stream, N: maxExpanded + 1}
	archive := tar.NewReader(limited)
	seen := map[string]bool{}
	b := budget{}
	for {
		h, e := archive.Next()
		if e == io.EOF {
			break
		}
		if e != nil || b.entry(h.Name, seen) != nil {
			return ErrInvalid
		}
		if strings.HasPrefix(path.Base(h.Name), ".wh.") {
			result.Whiteouts++
		}
		if h.Mode&06000 != 0 {
			b.mark("privileged_mode")
			b.Review = true
		}
		switch h.Typeflag {
		case tar.TypeDir:
		case tar.TypeReg:
			b.inspectName(h.Name)
			if _, e = io.Copy(io.Discard, &sensitiveReader{r: archive, e: &b.Evidence}); e != nil {
				return ErrInvalid
			}
		case tar.TypeSymlink, tar.TypeLink:
			if linkEscapes(h) {
				b.mark("external_link")
				b.Review = true
			}
		default:
			return ErrInvalid
		}
	}
	// 读取压缩流尾部以验证校验和，拒绝归档尾部隐藏的第二段非零数据。
	var tail [4096]byte
	for {
		n, e := limited.Read(tail[:])
		for _, v := range tail[:n] {
			if v != 0 {
				return ErrInvalid
			}
		}
		if e == io.EOF {
			break
		}
		if e != nil {
			return ErrInvalid
		}
	}
	if limited.N == 0 || raw.N != 1 || maxExpanded+1-limited.N < 1024 {
		return ErrInvalid
	}
	result.Digest = "sha256:" + hex.EncodeToString(sum.Sum(nil))
	result.Review = b.Review
	result.Rules = b.Rules
	result.Entries = b.entries
	return json.NewEncoder(w).Encode(result)
}

// OpenLayer 必须以给定 SHA-256 打开对应仓库的内容。未知长度用 -1。
type OpenLayer func(string) (io.ReadCloser, int64, error)

func ScanImage(ctx context.Context, manifest []byte, open OpenLayer, run Runner) ([]LayerResult, error) {
	var doc struct {
		MediaType     string
		SchemaVersion int
		Layers        []struct {
			MediaType, Digest string
			Size              int64
			URLs              []string
		}
	}
	if run == nil {
		return nil, ErrBlocked
	}
	if len(manifest) > 32<<20 || json.Unmarshal(manifest, &doc) != nil || doc.SchemaVersion != 2 || doc.Layers == nil || len(doc.Layers) > 128 {
		return nil, ErrInvalid
	}
	if doc.MediaType != "application/vnd.oci.image.manifest.v1+json" && doc.MediaType != "application/vnd.docker.distribution.manifest.v2+json" {
		return nil, ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	result := make([]LayerResult, 0, len(doc.Layers))
	review := false
	var total int64
	for _, layer := range doc.Layers {
		if !validLayer.MatchString(layer.Digest) || layer.Size <= 0 || layer.Size > maxLayer || len(layer.URLs) > 0 {
			return result, ErrInvalid
		}
		total += layer.Size
		if total > 2<<30 {
			return result, ErrBlocked
		}
		var enc string
		switch layer.MediaType {
		case "application/vnd.oci.image.layer.v1.tar", "application/vnd.docker.image.rootfs.diff.tar":
			enc = "tar"
		case "application/vnd.oci.image.layer.v1.tar+gzip", "application/vnd.docker.image.rootfs.diff.tar.gzip":
			enc = "gzip"
		case "application/vnd.oci.image.layer.v1.tar+zstd":
			enc = "zstd"
		default:
			return result, ErrBlocked
		}
		if ctx.Err() != nil {
			return result, ErrBlocked
		}
		f, n, err := open(strings.TrimPrefix(layer.Digest, "sha256:"))
		if err != nil {
			return result, ErrBlocked
		}
		if n >= 0 && n != layer.Size {
			_ = f.Close()
			return result, ErrInvalid
		}
		sum := sha256.New()
		r := &io.LimitedReader{R: io.TeeReader(f, sum), N: layer.Size + 1}
		out, err := run(ctx, r, layer.Size)
		_ = f.Close()
		if err != nil || len(out) > 2048 {
			return result, ErrBlocked
		}
		var rep LayerResult
		if r.N != 1 || json.Unmarshal(out, &rep) != nil || rep.Encoding != enc || rep.Digest != layer.Digest || rep.Digest != "sha256:"+hex.EncodeToString(sum.Sum(nil)) {
			return result, ErrInvalid
		}
		result = append(result, rep)
		review = review || rep.Review
	}
	if review {
		return result, ErrReview
	}
	return result, nil
}

func RunIsolated(ctx context.Context, r io.Reader, size int64) ([]byte, error) {
	return runWorker(ctx, r, size, "scan-worker")
}
func RunLayerIsolated(ctx context.Context, r io.Reader, size int64) ([]byte, error) {
	return runWorker(ctx, r, size, "layer-worker")
}
