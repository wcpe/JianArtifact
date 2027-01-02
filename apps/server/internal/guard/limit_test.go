package guard

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBudget(t *testing.T) {
	g := New(Policy{Requests: Limits{Source: Budget{Rate: 1, Burst: 2}, Repository: Budget{Parallel: 1}, Global: Budget{Parallel: 2}}})
	now := time.Unix(1000, 0)
	g.now = func() time.Time { return now }
	done, ok := g.reserve("a", "r")
	if !ok {
		t.Fatal()
	}
	if _, ok = g.reserve("b", "r"); ok {
		t.Fatal("仓库并发未限制")
	}
	f, ok := g.reserve("b", "other")
	if !ok {
		t.Fatal()
	}
	if _, ok = g.reserve("c", "x"); ok {
		t.Fatal("全局限额")
	}
	done()
	f()
	done, ok = g.reserve("a", "r")
	if !ok {
		t.Fatal()
	}
	done()
	if _, ok = g.reserve("a", "r"); ok {
		t.Fatal("来源速率未限制")
	}
	now = now.Add(time.Second)
	done, ok = g.reserve("a", "r")
	if !ok {
		t.Fatal()
	}
	done()
	now = now.Add(2 * time.Hour)
	done, ok = g.reserve("d", "r")
	if !ok {
		t.Fatal()
	}
	done()
	if len(g.buckets) > 3 {
		t.Fatal("未回收空闲桶")
	}
}
func TestRequestDenial(t *testing.T) {
	g := New(Policy{Requests: Limits{Global: Budget{Rate: 1, Burst: 1}}})
	g.now = func() time.Time { return time.Unix(1, 0) }
	h := g.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for _, want := range []int{204, 429} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		if w.Code != want || want == 429 && w.Header().Get("Retry-After") != "1" {
			t.Fatal(w.Code)
		}
	}
	if g.Denied() != 1 {
		t.Fatal("未记录拒绝")
	}
}

func TestPanicRelease(t *testing.T) {
	g := New(Policy{Requests: Limits{Global: Budget{Parallel: 1}}})
	h := g.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { panic("test") }))
	for range 2 {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("期望进入业务")
				}
			}()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
		}()
	}
}
func TestTransportLimits(t *testing.T) {
	g := New(Policy{Requests: Limits{Connections: 1, BodyIdleMS: 220}})
	srv := httptest.NewUnstartedServer(g.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, e := io.ReadAll(r.Body); e != nil {
			w.WriteHeader(408)
		}
	})))
	srv.Listener = g.Listen(srv.Listener)
	srv.Start()
	defer srv.Close()
	addr := srv.Listener.Addr().String()
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(4 * time.Second))
	_, _ = io.WriteString(c, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 4\r\nConnection: close\r\n\r\na")
	c2, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = c2.SetDeadline(time.Now().Add(time.Second))
	_, _ = io.WriteString(c2, "GET / HTTP/1.0\r\n\r\n")
	buf := make([]byte, 300)
	if n, _ := c2.Read(buf); n > 0 {
		t.Fatal("超额连接获得响应")
	}
	_ = c2.Close()
	n, _ := c.Read(buf)
	if !strings.Contains(string(buf[:n]), "408") {
		t.Fatal(string(buf[:n]))
	}
	_ = c.Close()
	req, err := http.NewRequestWithContext(context.Background(), "GET", srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}
func TestPolicyParse(t *testing.T) {
	for _, s := range []string{`{"version":1,"requests":{"global":{"rate":-1}}}`, `{"version":1,"requests":{"bad":1}}`, `{"version":2}`, `{"version":1}{}`, `{"version":1,"version":1}`} {
		if _, err := Parse([]byte(s)); err == nil {
			t.Fatal(s)
		}
	}
}
