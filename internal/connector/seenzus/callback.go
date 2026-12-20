package seenzus

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const CallbackPath = "/api/seenzus_bridge/quick_pair/callback"

func sameOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			if n, err := strconv.ParseUint(p, 10, 16); err == nil {
				return strconv.FormatUint(n, 10)
			}
			return p
		}
		switch strings.ToLower(u.Scheme) {
		case "https":
			return "443"
		case "http":
			return "80"
		}
		return ""
	}
	return strings.ToLower(a.Scheme) == strings.ToLower(b.Scheme) &&
		strings.ToLower(a.Hostname()) == strings.ToLower(b.Hostname()) && port(a) == port(b)
}

func environmentFor(base string) string {
	u, _ := url.Parse(base)
	if u != nil {
		for env, raw := range environments {
			b, _ := url.Parse(raw)
			if sameOrigin(b, u) {
				return env
			}
		}
	}
	return "custom"
}

// ValidCallbackOrigin is intentionally separate from the stricter admin origin policy.
func ValidCallbackOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.Opaque != "" || strings.ContainsAny(raw, "?#\\%") || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if u.Port() != "" {
		p, e := strconv.Atoi(u.Port())
		if e != nil || p < 1 || p > 65535 {
			return false
		}
	}
	host := strings.ToLower(u.Hostname())
	ip := net.ParseIP(host)
	return u.Scheme == "https" || u.Scheme == "http" && (config.Loopback(host) || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || ip.To4() != nil && ip.IsPrivate())
}

func (c *Connector) SetPublicURL(raw string) { c.publicURL = raw }

func (c *Connector) relayAddress(p *directPair, scope string) error {
	if scope != "" && scope != "local" && scope != "lan" {
		return invalid()
	}
	if c.publicURL != "" && scope != "local" {
		if !ValidCallbackOrigin(c.publicURL) {
			return invalid()
		}
		u, _ := url.Parse(c.publicURL)
		p.scope = "public"
		if config.Loopback(u.Hostname()) {
			p.scope = "local"
		} else if u.Scheme == "http" {
			p.scope = "lan"
		}
		p.redirect = c.publicURL + CallbackPath
		return nil
	}
	if scope != "local" {
		var ip net.IP
		var err error
		if c.lanAddress != nil {
			ip, err = c.lanAddress()
		} else {
			ip, err = selectIP(true)
		}
		if err == nil && ip.To4() != nil && (ip.IsPrivate() || ip.IsLoopback()) {
			if ln, e := net.Listen("tcp4", net.JoinHostPort(ip.String(), "0")); e == nil {
				p.listener, p.scope, p.redirect = ln, "lan", "http://"+ln.Addr().String()+CallbackPath
				return nil
			}
		}
	}
	cfg, err := config.Load(c.root)
	if err != nil {
		return unavailable()
	}
	_, port, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return unavailable()
	}
	p.scope, p.redirect = "local", "http://127.0.0.1:"+port+CallbackPath
	return nil
}

func (c *Connector) serveRelay(p *directPair) {
	ln := p.listener
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { c.callback(w, r, p) }),
		ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 25 * time.Second, MaxHeaderBytes: 16 << 10, ErrorLog: log.New(io.Discard, "", 0)}
	srv.SetKeepAlivesEnabled(false)
	go func() { _ = srv.Serve(ln) }()
}

func (p *directPair) link(raw string) (url.Values, error) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 16384 || u.RawPath != "" || u.User != nil || strings.ContainsAny(raw, "#\\") || u.Opaque != "" {
		return nil, invalid()
	}
	if !(u.Scheme == v2Namespace && u.Host == "pair" && u.Path == "/callback") && (u.Path != CallbackPath || u.Scheme+"://"+u.Host+u.Path != p.redirect) {
		return nil, invalid()
	}
	return parseCallback(u.RawQuery)
}
func parseCallback(raw string) (url.Values, error) {
	q, e := url.ParseQuery(raw)
	if e != nil || len(raw) > 16384 || strings.Contains(raw, "#") {
		return nil, invalid()
	}
	for k, vs := range q {
		if len(vs) != 1 || strings.TrimSpace(vs[0]) == "" {
			return nil, invalid()
		}
		switch k {
		case "state", "environment", "session_id", "code", "error":
		case "app":
			if vs[0] != "1" {
				return nil, invalid()
			}
		default:
			return nil, invalid()
		}
	}
	if (q.Has("error") == q.Has("code")) || len(q.Get("code")) > 4096 {
		return nil, invalid()
	}
	return q, nil
}
func (p *directPair) matches(q url.Values) bool {
	// A retry must have confirmed V2 before the invitation was published.
	legacy := !p.cloud.V2 && !q.Has("environment")
	return !p.consumed && time.Now().Before(p.expires) && p.cloud.State != "" && subtle.ConstantTimeCompare([]byte(p.cloud.State), []byte(q.Get("state"))) == 1 &&
		(!q.Has("session_id") || q.Get("session_id") == p.cloud.ID) && p.wireEnvironment != "" && (legacy || q.Get("environment") == p.wireEnvironment)
}

func safeReturn(base, raw string, secrets ...string) string {
	u, err := url.Parse(raw)
	origin, e := url.Parse(base)
	if err != nil || e != nil || u.Scheme != origin.Scheme || !strings.EqualFold(u.Host, origin.Host) || u.Host == "" || u.User != nil || u.Opaque != "" || strings.ContainsAny(raw, "#\\") || u.RawPath != "" || strings.ContainsAny(u.Path, "%\\") || !strings.HasPrefix(u.Path, "/integrations/") || path.Clean(u.Path) != strings.TrimSuffix(u.Path, "/") {
		return ""
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return ""
	}
	for k, v := range q {
		if len(v) != 1 || (k != "justPaired" && k != "pairedSource" && k != "targetSiteId") || !segment.MatchString(v[0]) {
			return ""
		}
	}
	for _, s := range secrets {
		if s != "" && (strings.Contains(u.Path, s) || strings.Contains(u.RawQuery, s) || strings.Contains(q.Encode(), s)) {
			return ""
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

const receiptStyle = `body{margin:0;background:#f6f5f2;color:#242424;font:16px/1.65 system-ui,sans-serif}main{box-sizing:border-box;margin:15vh auto;padding:32px;width:min(92%,460px);border:1px solid #8883;border-radius:22px;background:white}h1{font-size:24px;line-height:1.4}p{font-size:14px;color:#777}p:first-child{color:#997536;font-weight:600}a{display:inline-block;color:#fff;background:#242424;border-radius:12px;padding:10px 18px;text-decoration:none}@media(prefers-color-scheme:dark){body{background:#161616;color:#fafafa}main{background:#222}p{color:#bbb}p:first-child{color:#d9b676}a{background:#fafafa;color:#161616}}`

var receiptDigest = sha256.Sum256([]byte(receiptStyle))

func (c *Connector) Callback(w http.ResponseWriter, r *http.Request) { c.callback(w, r, nil) }
func (c *Connector) callback(w http.ResponseWriter, r *http.Request, expected *directPair) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'; style-src 'sha256-"+base64.StdEncoding.EncodeToString(receiptDigest[:])+"'")
	h.Set("Content-Type", "text/html; charset=utf-8")
	page := func(status int, title, link string) {
		w.WriteHeader(status)
		button := ""
		if link != "" {
			button = `<p><a referrerpolicy="no-referrer" href="` + html.EscapeString(link) + `">返回 seenzus</a></p>`
		}
		_, _ = io.WriteString(w, `<!doctype html><html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><meta name="color-scheme" content="light dark"><title>seenzus · seenzus-gateway</title><style>`+receiptStyle+`</style><main><p>seenzus · seenzus-gateway</p><h1>`+title+"</h1>"+button+"<p>可以关闭此页面，返回 seenzus-gateway 查看连接状态。</p></main></html>")
	}
	if r.URL.Path != CallbackPath || r.URL.RawPath != "" || r.URL.IsAbs() || r.URL.Fragment != "" {
		page(404, "回调地址无效", "")
		return
	}
	if r.Method != http.MethodGet {
		h.Set("Allow", "GET")
		page(405, "请从授权页返回", "")
		return
	}
	if mode := r.Header.Get("Sec-Fetch-Mode"); mode != "" && mode != "navigate" || r.Header.Get("Sec-Fetch-Dest") == "iframe" || r.Header.Get("Authorization") != "" {
		page(403, "请在浏览器中打开授权链接", "")
		return
	}
	q, err := parseCallback(r.URL.RawQuery)
	if err != nil {
		page(400, "回调链接不完整，请重新授权", "")
		return
	}
	c.life.Lock()
	p := c.pairing
	if p == nil || p.mode != "relay" || expected != nil && p != expected || expected == nil && p.listener != nil {
		c.life.Unlock()
		page(410, "配对已结束或链接已使用", "")
		return
	}
	u, _ := url.Parse(p.redirect)
	if !strings.EqualFold(r.Host, u.Host) || !p.matches(q) {
		c.life.Unlock()
		page(400, "回调与当前配对不匹配，请检查授权环境", "")
		return
	}
	result, link, err := c.consume(p, q)
	c.life.Unlock()
	switch {
	case err != nil:
		page(409, "配对未完成，请检查账号和环境后重新配对", "")
	case obj(result)["pending_commit"] == true:
		page(202, "已收到授权，正在等待 seenzus 确认", "")
	default:
		page(200, "已连接到 seenzus", link)
	}
}
