package blobstore

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestOfflineTransfer(t *testing.T) {
	src, dst := NewStore(t.TempDir()), NewStore(t.TempDir())
	h, _, _, size, err := src.Put(strings.NewReader("content"))
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]int64{h: size}
	result, err := Inspect(src, dst, refs, false)
	if err != nil || result.Pending != 1 || dst.Exists(h) {
		t.Fatal(result, err)
	}
	result, err = Inspect(src, dst, refs, true)
	if err != nil || result.Copied != 1 || !src.Exists(h) {
		t.Fatal(result, err)
	}
	result, err = Inspect(src, dst, refs, true)
	if err != nil || result.Matched != 1 || result.Copied != 0 {
		t.Fatal(result, err)
	}
	if err = os.WriteFile(dst.pathFor(h), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err = Inspect(src, dst, refs, true)
	if err == nil || result.Conflicts != 1 {
		t.Fatal(result, err)
	}
	result, err = Inspect(dst, nil, refs, false)
	if err == nil || result.Corrupt != 1 {
		t.Fatal(result, err)
	}
	if err = dst.Remove(h); err != nil {
		t.Fatal(err)
	}
	result, err = Inspect(dst, nil, refs, false)
	if err == nil || result.Missing != 1 {
		t.Fatal(result, err)
	}
	result, err = Inspect(src, nil, nil, false)
	if result.Orphans != 1 {
		t.Fatal(result, err)
	}
	if _, err = os.Stat(dst.pathFor(h)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err = os.WriteFile(src.pathFor(h), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err = Inspect(src, dst, refs, true)
	if err == nil || result.Corrupt != 1 || dst.Exists(h) {
		t.Fatal(result, err)
	}
}
