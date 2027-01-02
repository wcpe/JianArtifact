package contentscan

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/klauspost/compress/zstd"
	"io"
	"testing"
)

func TestLayerLinkBoundary(t *testing.T) {
	for _, tc := range []struct {
		target string
		kind   byte
		bad    bool
	}{
		{"../lib/a", tar.TypeSymlink, false}, {"../../lib", tar.TypeSymlink, true}, {"../lib/a", tar.TypeLink, true}, {"./local", tar.TypeLink, false}, {"/abs", tar.TypeLink, true},
	} {
		if linkEscapes(&tar.Header{Name: "./bin/demo", Linkname: tc.target, Typeflag: tc.kind}) != tc.bad {
			t.Fatal(tc.target)
		}
	}
}
func TestLayerScan(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "app/.env", Mode: 0600, Size: 2}); err != nil {
		t.Fatal(err)
	}
	_, _ = tw.Write([]byte("ok"))
	_ = tw.Close()
	raw := buf.Bytes()
	var zipped bytes.Buffer
	gz := gzip.NewWriter(&zipped)
	_, _ = gz.Write(raw)
	_ = gz.Close()
	enc, _ := zstd.NewWriter(nil)
	defer enc.Close()
	for mode, data := range map[string][]byte{"": raw, "+gzip": zipped.Bytes(), "+zstd": enc.EncodeAll(raw, nil)} {
		hash := fmt.Sprintf("sha256:%x", sha256.Sum256(data))
		desc := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","layers":[{"digest":"%s","size":%d,"mediaType":"application/vnd.oci.image.layer.v1.tar%s"}]}`, hash, len(data), mode)
		open := func(key string) (io.ReadCloser, int64, error) {
			return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
		}
		runner := func(ctx context.Context, r io.Reader, size int64) ([]byte, error) {
			var out bytes.Buffer
			err := LayerWorker(r, &out, size)
			return out.Bytes(), err
		}
		report, err := ScanImage(context.Background(), []byte(desc), open, runner)
		if err == nil || len(report) != 1 || !report[0].Review {
			t.Fatal(mode, report, err)
		}
		if _, e := ScanImage(context.Background(), []byte(desc), open, nil); e == nil {
			t.Fatal("未隔离")
		}
		if !json.Valid([]byte(desc)) {
			t.Fatal(desc)
		}
	}
}
