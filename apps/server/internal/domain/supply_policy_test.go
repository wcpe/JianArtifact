package domain_test

import (
	"context"
	"crypto/sha256"
	"errors"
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
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSupplyAliasAndRenamedRepo(t *testing.T) {
	svc, repos := newAssetService(t)
	id, e := repos.Create("mirror", "raw", "hosted", "private", "")
	if e != nil {
		t.Fatal(e)
	}
	if e = repos.SetAliases(id, []string{"alias"}); e != nil {
		t.Fatal(e)
	}
	if _, e = svc.Put("mirror", "a/file", strings.NewReader("one"), "text/plain"); e != nil {
		t.Fatal(e)
	}
	if _, e = repos.Create("outer", "raw", "group", "private", groupConfigJSON(t, "alias")); e != nil {
		t.Fatal(e)
	}
	p := guard.Policy{Curation: []guard.Curation{{Repository: "mirror", Mode: "enforce", Deny: []string{"a"}}}}
	if err := svc.SetSupplyPolicy(p, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	deny := func(name string) {
		_, rc, e := svc.Resolve(context.Background(), name, "a/file")
		if rc != nil {
			rc.Close()
		}
		if e == nil {
			t.Errorf("治理失效 %s", name)
		}
	}
	deny("mirror")
	deny("alias")
	deny("outer")
	if e = repos.Rename("mirror", "renamed"); e != nil {
		t.Fatal(e)
	}
	deny("renamed")
	deny("mirror")
	deny("alias")
	deny("outer")
}
func TestSupplyProxyPinRace(t *testing.T) {
	var hits atomic.Int32
	upstreamServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(50 * time.Millisecond)
		_, _ = w.Write([]byte("signed"))
	}))
	defer upstreamServer.Close()
	db := newTestDB(t)
	d := t.TempDir()
	repos := repository.NewRepoRepo(db)
	assets := repository.NewAssetRepo(db)
	svc := domain.NewAssetService(repos, assets, blobstore.NewStore(d), upstream.NewTestClient(5*time.Second))
	id, e := repos.Create("mirror", "raw", "proxy", "private", proxyConfigJSON(t, upstreamServer.URL))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = repos.Create("group", "raw", "group", "private", groupConfigJSON(t, "mirror")); e != nil {
		t.Fatal(e)
	}
	if err := svc.SetSupplyPolicy(guard.Policy{Pins: []string{"mirror"}}, d); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, rc, e := svc.Resolve(context.Background(), "mirror", "pkg")
			if rc != nil {
				rc.Close()
			}
			if !errors.Is(e, domain.ErrSupplyDenied) {
				t.Errorf("期望首见隔离 %v", e)
			}
		}()
	}
	wg.Wait()
	pins := repository.NewPins(db)
	pending, e := pins.Pending()
	if e != nil || len(pending) != 1 {
		t.Fatal(pending, e)
	}
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("signed")))
	if e = pins.Approve(id, "pkg", hash); e != nil {
		t.Fatal(e)
	}
	_, rc, e := svc.Resolve(context.Background(), "group", "pkg")
	if e != nil {
		t.Fatal(e)
	}
	if string(readClose(t, rc)) != "signed" {
		t.Fatal()
	}
	if e = os.WriteFile(filepath.Join(d, hash[:2], hash[2:4], hash), []byte("broken"), 0600); e != nil {
		t.Fatal(e)
	}
	if _, rc, e = svc.Resolve(context.Background(), "group", "pkg"); e == nil || rc != nil {
		t.Fatal("组路径忽略了摘要变化")
	}
	if hits.Load() < 2 {
		t.Fatal("批准后应再次回源")
	}
}
