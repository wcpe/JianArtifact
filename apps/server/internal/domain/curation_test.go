package domain_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/wcpe/jianartifact/apps/server/internal/guard"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCuration(t *testing.T) {
	svc, repos := newAssetService(t)
	for _, name := range []string{"owned", "other"} {
		if _, e := repos.Create(name, "raw", "hosted", "private", ""); e != nil {
			t.Fatal(e)
		}
	}
	if _, e := repos.Create("group", "raw", "group", "private", groupConfigJSON(t, "other")); e != nil {
		t.Fatal(e)
	}
	if _, err := svc.Put("other", "company/old", strings.NewReader("stored"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	h := fmt.Sprintf("%x", sha256.Sum256([]byte("approved")))
	s := fmt.Sprintf(`{"version":1,"curation":[{"repository":"owned","mode":"enforce","allow":["company"],"deny":["company/blocked"],"namespaces":["company"],"minimumAgeSeconds":3600,"published":{"%s":"%s"}}]}`, h, time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339))
	policy, err := guard.Parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.SetSupplyPolicy(policy, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		repo, path, body string
		ok               bool
	}{{"owned", "company/good", "approved", true}, {"owned", "company/blocked", "approved", false}, {"owned", "company/early", "new", false}, {"owned", "external", "approved", false}, {"other", "company/test", "ok", false}} {
		_, e := svc.Put(c.repo, c.path, strings.NewReader(c.body), "text/plain")
		if (e == nil) != c.ok {
			t.Fatal(c, e)
		}
	}
	if _, body, e := svc.Resolve(context.Background(), "group", "company/old"); e == nil {
		body.Close()
		t.Fatal("组绕过")
	}
	policy.Curation[0].Mode = "audit"
	if err := svc.SetSupplyPolicy(policy, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, e := svc.Put("other", "company/test", strings.NewReader("valid"), "text/plain"); e != nil {
		t.Fatal(e)
	}
}
func TestCurationProxy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("package")) }))
	defer srv.Close()
	svc, repos := newAssetService(t)
	if _, err := repos.Create("cache", "raw", "proxy", "private", proxyConfigJSON(t, srv.URL)); err != nil {
		t.Fatal(err)
	}
	p, e := guard.Parse([]byte(`{"version":1,"curation":[{"repository":"cache","mode":"enforce","deny":["bad"]}]}`))
	if e != nil {
		t.Fatal(e)
	}
	if err := svc.SetSupplyPolicy(p, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, rc, e := svc.Resolve(context.Background(), "cache", "bad/package"); e == nil {
		rc.Close()
		t.Fatal("不应提供拒绝对象")
	}
	if err := svc.SetSupplyPolicy(guard.Policy{}, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, rc, e := svc.Get("cache", "bad/package"); e == nil {
		rc.Close()
		t.Fatal("违规对象被缓存")
	}
}
