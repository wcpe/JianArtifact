package guard

import (
	"context"
	"github.com/wcpe/jianartifact/apps/server/internal/auditctx"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestProtection(t *testing.T) {
	p, e := Parse([]byte(`{"version":1,"protection":{"allow":["192.0.2.0/24","2001:db8::/32"],"deny":["192.0.2.9"],"denyMethods":["TRACE"],"pathBytes":24,"queryBytes":5,"bodyBytes":4,"threshold":2,"windowSeconds":20,"cooldownSeconds":30}}`))
	if e != nil {
		t.Fatal(e)
	}
	g := New(p)
	now := time.Unix(100, 0)
	g.now = func() time.Time { return now }
	events := 0
	g.Alert = func(ctx context.Context, status int) { events++ }
	next := g.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	check := func(addr, m, path, data string, want int) {
		r := httptest.NewRequest(m, path, strings.NewReader(data))
		r.Header.Set("X-Forwarded-For", "192.0.2.1")
		r = r.WithContext(auditctx.WithSource(r.Context(), auditctx.Source{ClientIP: netip.MustParseAddr(addr), ProxyTrust: auditctx.ProxyTrustDirect}))
		if data != "" {
			r.ContentLength = -1
		}
		w := httptest.NewRecorder()
		next.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %d want %d", addr, w.Code, want)
		}
	}
	check("192.0.2.9", "GET", "/", "", 403)
	check("192.0.2.9", "GET", "/", "", 403)
	check("192.0.2.9", "GET", "/", "", 403)
	if events != 1 {
		t.Fatal(events)
	}
	now = now.Add(40 * time.Second)
	check("192.0.2.9", "GET", "/", "", 403)
	check("192.0.2.9", "GET", "/", "", 403)
	if events != 2 {
		t.Fatal(events)
	}
	check("203.0.113.6", "GET", "/", "", 403)
	check("2001:db8::9", "GET", "/", "", 204)
	check("192.0.2.3", "TRACE", "/", "", 403)
	check("192.0.2.3", "GET", "/?a=1234", "", 414)
	check("192.0.2.3", "POST", "/", "abcd", 204)
	check("192.0.2.3", "POST", "/", "abcde", 413)
	check("192.0.2.3", "GET", "/", "", 204)
}
func TestInvalidProtection(t *testing.T) {
	for _, bad := range []string{`{"deny":["bogus"]}`, `{"threshold":2}`, `{"bodyBytes":-3}`} {
		if _, err := Parse([]byte(`{"version":1,"protection":` + bad + "}")); err == nil {
			t.Fatal(bad)
		}
	}
}
