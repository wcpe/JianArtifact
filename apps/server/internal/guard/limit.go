package guard

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/auditctx"
	"github.com/wcpe/jianartifact/apps/server/internal/formats"
)

type Budget struct {
	Rate     int `json:"rate"`
	Burst    int `json:"burst"`
	Parallel int `json:"parallel"`
}
type Limits struct {
	Connections int    `json:"connections"`
	HeaderMS    int    `json:"headerMs"`
	IdleMS      int    `json:"idleMs"`
	BodyIdleMS  int    `json:"bodyIdleMs"`
	Global      Budget `json:"global"`
	Source      Budget `json:"source"`
	Repository  Budget `json:"repository"`
}

func (l Limits) validate() error {
	for _, v := range []int{l.Connections, l.HeaderMS, l.IdleMS, l.BodyIdleMS} {
		if v < 0 || v > 3600000 {
			return errors.New("连接或超时超出范围")
		}
	}
	for _, b := range []Budget{l.Global, l.Source, l.Repository} {
		if b.Rate < 0 || b.Rate > 1000000 || b.Burst < 0 || b.Burst > 1000000 || b.Parallel < 0 || b.Parallel > 1000000 || (b.Rate == 0) != (b.Burst == 0) {
			return errors.New("速率与突发须成对配置，预算仅允许 0 到 1000000")
		}
	}
	return nil
}

type bucket struct {
	at     time.Time
	tokens float64
	busy   int
	budget Budget
}
type Guard struct {
	Alert       func(context.Context, int)
	windows     map[string]window
	pruneAt     time.Time
	policy      Policy
	now         func() time.Time
	mu          sync.Mutex
	buckets     map[string]*bucket
	nextGC      time.Time
	connections atomic.Int64
	Repository  func(string) string
	denied      atomic.Uint64
}

func New(p Policy) *Guard { return &Guard{policy: p, now: time.Now, buckets: map[string]*bucket{}} }

const maxKeys = 16384

func (g *Guard) reserve(ip, repo string) (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	if !now.Before(g.nextGC) {
		for k, b := range g.buckets {
			age := now.Sub(b.at)
			if b.busy == 0 && age >= time.Minute && (b.budget.Rate == 0 || age.Seconds()*float64(b.budget.Rate) >= float64(b.budget.Burst)) {
				delete(g.buckets, k)
			}
		}
		g.nextGC = now.Add(30 * time.Second)
	}
	l := g.policy.Requests
	var used []*bucket
	get := func(key string, limit Budget) bool {
		if limit == (Budget{}) {
			return true
		}
		b := g.buckets[key]
		if b == nil {
			if len(g.buckets) >= maxKeys {
				return false
			}
			b = &bucket{tokens: float64(limit.Burst), at: now, budget: limit}
			g.buckets[key] = b
		}
		if now.After(b.at) {
			b.tokens = min(float64(limit.Burst), b.tokens+now.Sub(b.at).Seconds()*float64(limit.Rate))
			b.at = now
		}
		if limit.Parallel > 0 && b.busy >= limit.Parallel || limit.Rate > 0 && b.tokens < 1 {
			return false
		}
		used = append(used, b)
		return true
	}
	if !get("all", l.Global) || !get("ip:"+ip, l.Source) || repo != "" && !get("repo:"+repo, l.Repository) {
		g.denied.Add(1)
		return nil, false
	}
	for _, b := range used {
		b.busy++
		if b.budget.Rate > 0 {
			b.tokens--
		}
	}
	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		for _, b := range used {
			b.busy--
		}
	}), true
}
func (g *Guard) Denied() uint64 { return g.denied.Load() }

func (g *Guard) repositoryKey(p string) string {
	if g.policy.Requests.Repository == (Budget{}) {
		return ""
	}
	for _, prefix := range formats.AllPrefixes() {
		if strings.HasPrefix(p, prefix+"/") {
			name, _, _ := strings.Cut(strings.TrimPrefix(p, prefix+"/"), "/")
			if name != "" && g.Repository != nil {
				return g.Repository(name)
			}
			return name
		}
	}
	return ""
}
func (g *Guard) Wrap(next http.Handler) http.Handler {
	if g == nil || g.policy.Version == 0 && g.policy.Requests == (Limits{}) {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status := g.policy.Protection.check(r); status != 0 {
			g.Observe(r.Context(), status)
			http.Error(w, http.StatusText(status), status)
			return
		}
		release, ok := g.reserve(auditctx.ClientIP(r.Context()), g.repositoryKey(r.URL.Path))
		if !ok {
			g.Observe(r.Context(), 429)
			w.Header().Set("Retry-After", "1")
			http.Error(w, "请求预算不足", http.StatusTooManyRequests)
			return
		}
		defer release()
		if idle := g.policy.Requests.BodyIdleMS; idle > 0 && r.Body != nil && r.Body != http.NoBody {
			r.Body = &idleBody{r.Body, http.NewResponseController(w), time.Duration(idle) * time.Millisecond}
		}
		body, status := boundBody(r, g.policy.Protection.BodyBytes)
		if status != 0 {
			g.Observe(r.Context(), status)
			http.Error(w, http.StatusText(status), status)
			return
		}
		if body != nil {
			defer body.Close()
		}
		next.ServeHTTP(w, r)
	})
}

type idleBody struct {
	io.ReadCloser
	ctl  *http.ResponseController
	idle time.Duration
}

func (b *idleBody) Read(buf []byte) (int, error) {
	if err := b.ctl.SetReadDeadline(time.Now().Add(b.idle)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err
	}
	defer func() { _ = b.ctl.SetReadDeadline(time.Time{}) }()
	return b.ReadCloser.Read(buf)
}
func (g *Guard) Configure(s *http.Server) {
	if g == nil {
		return
	}
	l := g.policy.Requests
	if l.HeaderMS > 0 {
		s.ReadHeaderTimeout = time.Duration(l.HeaderMS) * time.Millisecond
	}
	if l.IdleMS > 0 {
		s.IdleTimeout = time.Duration(l.IdleMS) * time.Millisecond
	}
}
func (g *Guard) Listen(l net.Listener) net.Listener {
	if g == nil || g.policy.Requests.Connections == 0 {
		return l
	}
	return &listener{l, g}
}

type listener struct {
	net.Listener
	g *Guard
}
type conn struct {
	net.Conn
	once sync.Once
	g    *Guard
}

func (c *conn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { c.g.connections.Add(-1) })
	return err
}
func (l *listener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if l.g.connections.Add(1) <= int64(l.g.policy.Requests.Connections) {
			return &conn{Conn: c, g: l.g}, nil
		}
		l.g.connections.Add(-1)
		l.g.denied.Add(1)
		_ = c.Close()
	}
}
