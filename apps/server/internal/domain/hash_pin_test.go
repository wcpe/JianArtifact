package domain_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/wcpe/jianartifact/apps/server/internal/blobstore"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/guard"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
	"github.com/wcpe/jianartifact/apps/server/internal/upstream"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHashGate(t *testing.T) {
	db := newTestDB(t)
	d := t.TempDir()
	repos := repository.NewRepoRepo(db)
	assets := repository.NewAssetRepo(db)
	blobs := blobstore.NewStore(d)
	svc := domain.NewAssetService(repos, assets, blobs, upstream.NewTestClient(0))
	_, err := repos.Create("owned", "raw", "hosted", "private", "")
	if err != nil {
		t.Fatal(err)
	}
	p := guard.Policy{Pins: []string{"*"}}
	if err := svc.SetSupplyPolicy(p, d); err != nil {
		t.Fatal(err)
	}
	a, err := svc.Put("owned", "data.bin", strings.NewReader("test"), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	_, f, err := svc.Get("owned", "data.bin")
	if err != nil {
		t.Fatal(err)
	}
	h := a.BlobHash
	name := filepath.Join(d, h[:2], h[2:4], h)
	if err = os.WriteFile(name, []byte("evil"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := string(readClose(t, f)); got != "test" {
		t.Fatal("不应再次打开原件")
	}
	if _, rc, e := svc.Get("owned", "data.bin"); e == nil || rc != nil {
		t.Fatal("返回已损坏内容")
	}
	if _, e := svc.Put("owned", "same.bin", strings.NewReader("test"), "text/plain"); e == nil {
		t.Fatal("同摘要去重不能为已损坏的内容增加引用")
	}
	if _, e := svc.Put("owned", "data.bin", strings.NewReader("changed"), "text/plain"); e == nil {
		t.Fatal("覆盖钉住的引用")
	}
}
func TestProxyPin(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("verified")) }))
	defer server.Close()
	db := newTestDB(t)
	d := t.TempDir()
	repos := repository.NewRepoRepo(db)
	assets := repository.NewAssetRepo(db)
	svc := domain.NewAssetService(repos, assets, blobstore.NewStore(d), upstream.NewTestClient(0))
	if err := svc.SetSupplyPolicy(guard.Policy{Pins: []string{"source"}}, d); err != nil {
		t.Fatal(err)
	}
	id, err := repos.Create("source", "raw", "proxy", "private", proxyConfigJSON(t, server.URL))
	if err != nil {
		t.Fatal(err)
	}
	_, rc, err := svc.Resolve(context.Background(), "source", "pkg")
	if err == nil || rc != nil {
		t.Fatal("首见未隔离")
	}
	if _, err = assets.GetByPath(id, "pkg"); err == nil {
		t.Fatal("产生公开引用")
	}
	pins := repository.NewPins(db)
	if e := pins.Approve(id, "pkg", strings.Repeat("0", 64)); e == nil {
		t.Fatal("接受了错误摘要")
	}
	if e := pins.Approve(id, "pkg", fmt.Sprintf("%x", sha256.Sum256([]byte("verified")))); e != nil {
		t.Fatal(e)
	}
	_, rc, err = svc.Resolve(context.Background(), "source", "pkg")
	if err != nil {
		t.Fatal(err)
	}
	if string(readClose(t, rc)) != "verified" {
		t.Fatal()
	}
}
