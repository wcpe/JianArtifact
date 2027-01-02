package guard

import (
	"context"
	"errors"
	"github.com/wcpe/jianartifact/apps/server/internal/auditctx"
	"io"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"
)

type Protection struct {
	Allow       []string `json:"allow"`
	Deny        []string `json:"deny"`
	DenyMethods []string `json:"denyMethods"`
	PathBytes   int      `json:"pathBytes"`
	QueryBytes  int      `json:"queryBytes"`
	BodyBytes   int64    `json:"bodyBytes"`
	Threshold   int      `json:"threshold"`
	Window      int      `json:"windowSeconds"`
	Cooldown    int      `json:"cooldownSeconds"`
	allow, deny []netip.Prefix
}

func ranges(values []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, raw := range values {
		if a, err := netip.ParseAddr(raw); err == nil && a.Zone() == "" {
			a = a.Unmap()
			out = append(out, netip.PrefixFrom(a, a.BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(raw)
		if err != nil || p.Addr().Is4In6() || p != p.Masked() {
			return nil, errors.New("IP 名单须使用规范地址或网段")
		}
		out = append(out, p)
	}
	return out, nil
}
func (p *Protection) validate() error {
	if p.PathBytes < 0 || p.QueryBytes < 0 || p.BodyBytes < 0 || p.BodyBytes > 1<<40 || p.Threshold < 0 || p.Window < 0 || p.Window > 86400 || p.Cooldown < 0 || p.Cooldown > 86400 || (p.Threshold > 0) != (p.Window > 0) || (p.Threshold > 0) != (p.Cooldown > 0) {
		return errors.New("应用防护参数无效，异常阈值、窗口和冷却须同时设置")
	}
	for _, m := range p.DenyMethods {
		if m == "" || strings.Trim(m, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
			return errors.New("拒绝方法须使用大写字母")
		}
	}
	var err error
	p.allow, err = ranges(p.Allow)
	if err != nil {
		return err
	}
	p.deny, err = ranges(p.Deny)
	return err
}
func in(prefixes []netip.Prefix, a netip.Addr) bool {
	for _, p := range prefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

type window struct {
	start, until time.Time
	hits         int
}

// Observe 只采集明确异常的响应，不会改变请求身份或自动封禁地址。
func (g *Guard) Observe(ctx context.Context, status int) {
	if g == nil || g.Alert == nil || g.policy.Protection.Threshold == 0 {
		return
	}
	switch status {
	case 400, 401, 403, 404, 413, 414, 429:
	default:
		return
	}
	p := g.policy.Protection
	ip := auditctx.ClientIP(ctx)
	g.mu.Lock()
	if g.windows == nil {
		g.windows = make(map[string]window)
	}
	now := g.now()
	duration := time.Duration(p.Window) * time.Second
	if !now.Before(g.pruneAt) {
		for k, v := range g.windows {
			if !now.Before(v.until) && now.Sub(v.start) >= duration {
				delete(g.windows, k)
			}
		}
		g.pruneAt = now.Add(15 * time.Second)
	}
	v, exists := g.windows[ip]
	if !exists && len(g.windows) >= maxKeys {
		g.mu.Unlock()
		return
	}
	if !exists || now.Sub(v.start) >= duration {
		v.start = now
		v.hits = 0
	}
	v.hits++
	alert := v.hits >= p.Threshold && !now.Before(v.until)
	if alert {
		v.until = now.Add(time.Duration(p.Cooldown) * time.Second)
		v.hits = 0
		v.start = now
	}
	g.windows[ip] = v
	g.mu.Unlock()
	if alert {
		g.Alert(ctx, status)
	}
}
func (p Protection) check(r *http.Request) int {
	if len(p.allow)+len(p.deny) > 0 {
		a, e := netip.ParseAddr(auditctx.ClientIP(r.Context()))
		if e != nil || in(p.deny, a) || len(p.allow) > 0 && !in(p.allow, a) {
			return 403
		}
	}
	for _, m := range p.DenyMethods {
		if strings.EqualFold(m, r.Method) {
			return 403
		}
	}
	if p.PathBytes > 0 && len(r.URL.EscapedPath()) > p.PathBytes || p.QueryBytes > 0 && len(r.URL.RawQuery) > p.QueryBytes {
		return 414
	}
	if p.BodyBytes > 0 && r.ContentLength > p.BodyBytes {
		return 413
	}
	return 0
}

type stagedBody struct{ *os.File }

func (b stagedBody) Close() error {
	e := b.File.Close()
	_ = os.Remove(b.Name())
	return e
}

// 未知长度的正文先写入私有临时文件，确认预算后才交给有副作用的处理器。
func boundBody(r *http.Request, max int64) (io.Closer, int) {
	if max == 0 || r.Body == nil || r.ContentLength >= 0 {
		return nil, 0
	}
	f, e := os.CreateTemp("", "request-*")
	if e != nil {
		return nil, 503
	}
	b := stagedBody{f}
	n, e := io.Copy(f, io.LimitReader(r.Body, max+1))
	if n > max {
		_ = b.Close()
		return nil, 413
	}
	if e != nil {
		_ = b.Close()
		return nil, 400
	}
	_ = r.Body.Close()
	if _, e = f.Seek(0, io.SeekStart); e != nil {
		_ = b.Close()
		return nil, 503
	}
	r.Body = b
	r.ContentLength = n
	r.TransferEncoding = nil
	return b, 0
}
