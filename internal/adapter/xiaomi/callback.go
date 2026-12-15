// Package xiaomi handles the fixed local callback assigned by Xiaomi's OAuth
// client. It has no authority to create a flow or select a forwarding target.
package xiaomi

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"errors"
	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const callbackHost = "homeassistant.local:8123"

var webhookPath = regexp.MustCompile("^/api/webhook/[A-Za-z0-9_-]{1,128}$")
var errCallback = errors.New("callback did not match the active authorization")

//go:embed success.html
var successHTML string

var successEnglish = strings.NewReplacer(
	"zh-Hans", "en",
	"已收到小米登录结果", "Xiaomi sign-in result received",
	"网关正在核验登录并读取家庭列表，请回到原授权页或 Agent 查看最终结果。", "The gateway is verifying sign-in and loading your homes. Return to the original authorization page or your agent for the final result.",
).Replace(successHTML)

type CallbackStatus struct{ Mode, Reason string }

type Window struct {
	// Leaf lock: never perform I/O or call the session authority while held.
	statusMu              sync.Mutex
	status                CallbackStatus
	conflict              func(context.Context) bool
	ExternalEngine        bool
	ctx                   context.Context
	cancel                context.CancelFunc
	path, state, endpoint string
	receipt               string
	mu                    sync.Mutex
	used                  bool
	closed                bool
	conn                  *callbackConn
	authority             func(func() error) error
	delivered             chan struct{}
	consumed              chan struct{}
	address               func() net.IP
	publish               aliasPublisher
	beforeWrite           func() // test barrier at the request write boundary
}

func callbackURL(raw string) (*url.URL, error) {
	if len(raw) > 8192 {
		return nil, errCallback
	}
	u, e := url.Parse(raw)
	if e != nil || u.Scheme != "http" || u.Host != callbackHost || u.User != nil || u.RawPath != "" || u.Fragment != "" || !webhookPath.MatchString(u.Path) {
		return nil, errCallback
	}
	return u, nil
}

// FixedRedirect identifies the special callback shape without treating other
// legitimate OAuth flows as Xiaomi callback windows.
func FixedRedirect(authorizationURL string) bool {
	u, err := url.Parse(authorizationURL)
	if err != nil || len(authorizationURL) > 8192 {
		return false
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(q["redirect_uri"]) != 1 {
		return false
	}
	dst, err := callbackURL(q.Get("redirect_uri"))
	return err == nil && !dst.ForceQuery && dst.RawQuery == ""
}
func New(ctx context.Context, authorizationURL string, enginePort int, language ...string) (*Window, error) {
	u, e := url.Parse(authorizationURL)
	if len(authorizationURL) > 8192 || e != nil || u.Scheme != "https" || u.Host != "account.xiaomi.com" || u.User != nil || u.Path != "/oauth2/authorize" || u.RawPath != "" || u.Fragment != "" || enginePort < 1 || enginePort > 65535 {
		return nil, errCallback
	}
	q, e := url.ParseQuery(u.RawQuery)
	if e != nil || len(q["redirect_uri"]) != 1 || len(q["state"]) != 1 || len(q["response_type"]) != 1 || q.Get("response_type") != "code" {
		return nil, errCallback
	}
	redirect, e := callbackURL(q.Get("redirect_uri"))
	if e != nil || redirect.RawQuery != "" || redirect.ForceQuery {
		return nil, errCallback
	}
	state := q.Get("state")
	if len(state) < 16 || len(state) > 512 {
		return nil, errCallback
	}
	life, cancel := context.WithCancel(ctx)
	receipt := successHTML
	if len(language) > 0 && language[0] == "en" {
		receipt = successEnglish
	}
	w := &Window{
		ctx: life, cancel: cancel, path: redirect.Path, state: state,
		endpoint:  "http://127.0.0.1:" + strconv.Itoa(enginePort) + redirect.Path,
		status:    CallbackStatus{Mode: "probing"},
		conflict:  callbackConflict,
		address:   func() net.IP { return callbackAddress(life) },
		publish:   publishAlias,
		delivered: make(chan struct{}), consumed: make(chan struct{}), receipt: receipt,
	}
	access.RegisterBindingBarrier(life, w.Close)
	return w, nil
}

// Delivered is signaled only after this window's LAN or pasted callback was accepted by
// the engine. The signal carries no callback parameters.
func (w *Window) Delivered() <-chan struct{} { return w.delivered }

// Consumed closes after the single accepted submission has finished, including
// a failed exchange. Delivered is closed first on success.
func (w *Window) Consumed() <-chan struct{} { return w.consumed }
func (w *Window) Done() <-chan struct{}     { return w.ctx.Done() }
func (w *Window) Close() {
	w.mu.Lock()
	w.closed = true
	conn := w.conn
	w.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	w.cancel()
}

// SetAuthority installs the issuing principal's current write guard before
// publishing the window. The guard encloses the actual upstream exchange.
func (w *Window) SetAuthority(commit func(func() error) error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.used && w.authority == nil {
		w.authority = commit
	}
}

func (w *Window) Paste(ctx context.Context, raw string) error {
	query, ok := w.claim(raw)
	if !ok {
		return errCallback
	}
	return w.pasteClaimed(ctx, query)
}

// PasteAsync reserves the same one-shot window as ServeHTTP before returning.
// The caller can publish a waiting step without holding its gate over HTTP.
func (w *Window) PasteAsync(raw string) bool {
	query, ok := w.claim(raw)
	if ok {
		go w.pasteClaimed(w.ctx, query)
	}
	return ok
}

func (w *Window) pasteClaimed(ctx context.Context, query string) error {
	defer close(w.consumed)
	err := w.forward(ctx, query)
	if err == nil {
		close(w.delivered)
	}
	return err
}

func (w *Window) claim(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if len(raw) == 0 || len(raw) > 8192 || strings.ContainsAny(raw, "#\r\n\x00") {
		return "", false
	}
	query := strings.TrimPrefix(raw, "?")
	if strings.HasPrefix(raw, "http://") {
		u, err := callbackURL(raw)
		if err != nil || u.Path != w.path {
			return "", false
		}
		query = u.RawQuery
	} else if !strings.HasPrefix(query, "code=") && !strings.HasPrefix(query, "state=") {
		return "", false
	}
	q, e := url.ParseQuery(query)
	if e != nil || len(q) != 2 || len(q["state"]) != 1 || len(q["code"]) != 1 {
		return "", false
	}
	code := q.Get("code")
	if code == "" || len(code) > 4096 || strings.ContainsAny(code, "\x00\r\n") || subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(w.state)) != 1 {
		return "", false
	}
	w.mu.Lock()
	if w.used || w.closed || w.ctx.Err() != nil {
		w.mu.Unlock()
		return "", false
	}
	// A matching callback consumes this window even if authorization was
	// revoked or the engine's response is lost. Invalid requests never claim it.
	w.used = true
	w.mu.Unlock()
	return q.Encode(), true
}

// One socket per single-use window. The transport can detach its dial from
// request cancellation, so arm the socket itself before handing it to HTTP.
type callbackConn struct {
	net.Conn
	request     context.Context
	deadline    time.Time
	closed      atomic.Bool
	writeMu     sync.Mutex
	closeOnce   sync.Once
	beforeWrite func()
}

func (w *Window) attach(ctx context.Context, conn net.Conn) (net.Conn, error) {
	deadline, ok := ctx.Deadline() // earlier of session TTL and exchange timeout
	if !ok || conn.SetWriteDeadline(deadline) != nil {
		_ = conn.Close()
		return nil, errCallback
	}
	c := &callbackConn{Conn: conn, request: ctx, deadline: deadline, beforeWrite: w.beforeWrite}
	w.mu.Lock()
	if w.closed || w.conn != nil || ctx.Err() != nil {
		w.mu.Unlock()
		_ = c.Close()
		return nil, errCallback
	}
	w.conn = c
	w.mu.Unlock()
	context.AfterFunc(ctx, func() { _ = c.Close() })
	return c, nil
}

func (c *callbackConn) Close() error {
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		// Interrupt even a writer already inside the socket before joining
		// it. Neither the window lock nor the write lock is needed to close.
		_ = c.Conn.SetDeadline(time.Unix(1, 0))
		_ = c.Conn.Close()
		c.writeMu.Lock()
		c.writeMu.Unlock()
	})
	return nil
}

func (c *callbackConn) Write(p []byte) (int, error) {
	if c.request.Err() != nil || !time.Now().Before(c.deadline) {
		return 0, errCallback
	}
	if c.beforeWrite != nil {
		c.beforeWrite()
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() || c.request.Err() != nil || !time.Now().Before(c.deadline) {
		return 0, errCallback
	}
	return c.Conn.Write(p)
}

func (w *Window) forward(ctx context.Context, query string) error {
	// SetAuthority cannot change the guard once claim sets used.
	authorize := w.authority
	if authorize == nil {
		return errCallback
	}
	// The window (and thus the remote binding) owns the outbound request.
	// Browser cancellation is only an additional early stop.
	reqCtx, cancel := context.WithTimeout(w.ctx, 8*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	req, e := http.NewRequestWithContext(reqCtx, "GET", w.endpoint+"?"+query, nil)
	if e != nil {
		return errCallback
	}
	sent := false
	e = authorize(func() error {
		if reqCtx.Err() != nil || ctx.Err() != nil {
			return errCallback
		}
		transport := &http.Transport{Proxy: nil, DisableKeepAlives: true}
		transport.DialContext = func(_ context.Context, network, addr string) (net.Conn, error) {
			dial := (&net.Dialer{}).DialContext
			if w.ExternalEngine {
				dial = config.SocketDial
			}
			conn, err := dial(reqCtx, network, addr)
			if err != nil {
				return nil, err
			}
			return w.attach(reqCtx, conn)
		}
		defer transport.CloseIdleConnections()
		client := http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := client.Do(req)
		if err != nil {
			return errCallback
		}
		defer res.Body.Close()
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			return errCallback
		}
		sent = true
		return nil
	})
	if e != nil || !sent {
		return errCallback
	}
	return nil
}
func (w *Window) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	rw.Header().Set("Cache-Control", "no-store")
	rw.Header().Set("Referrer-Policy", "no-referrer")
	rw.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	rw.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != "GET" || r.Host != callbackHost || r.URL.IsAbs() || r.URL.Path != w.path || r.URL.RawPath != "" || len(r.RequestURI) > 8192 {
		http.NotFound(rw, r)
		return
	}
	query, claimed := w.claim("http://" + callbackHost + r.URL.RequestURI())
	if !claimed {
		http.Error(rw, "Invalid or expired callback", 400)
		return
	}
	defer close(w.consumed)
	if w.forward(r.Context(), query) != nil {
		http.Error(rw, "Invalid or expired callback", 400)
		_ = http.NewResponseController(rw).Flush()
		return
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.WriteString(rw, w.receipt)
	// A successful readback can immediately close this temporary listener.
	// Flush the browser's acknowledgement before waking the session worker.
	_ = http.NewResponseController(rw).Flush()
	close(w.delivered)
}

func (w *Window) CallbackStatus() CallbackStatus {
	w.statusMu.Lock()
	defer w.statusMu.Unlock()
	return w.status
}

func (w *Window) setStatus(s CallbackStatus) {
	w.statusMu.Lock()
	w.status = s
	w.statusMu.Unlock()
}

func (w *Window) manual(reason string) bool {
	switch reason {
	case "disabled", "port_busy", "lan_conflict", "no_local_alias":
	default:
		reason = "listener_failed"
	}
	w.setStatus(CallbackStatus{Mode: "manual", Reason: reason})
	return false
}

// StartLAN returns false whenever the address, port or exact unique mDNS name
// cannot be established. Paste remains possible throughout the window.
func (w *Window) StartLAN() bool {
	w.setStatus(CallbackStatus{Mode: "probing"})
	var ip net.IP
	publish := w.publish
	switch os.Getenv("SEENZUS_GATEWAY_XIAOMI_CALLBACK_BIND") {
	case "loopback":
		ip = net.IPv4(127, 0, 0, 1)
		publish = func(ctx context.Context, _ net.IP, _ context.CancelCauseFunc) (<-chan struct{}, bool) {
			return ctx.Done(), true
		}
	case "", "auto":
		probe, cancel := context.WithTimeout(w.ctx, 2*time.Second)
		hit := w.conflict(probe)
		cancel()
		if hit {
			return w.manual("lan_conflict")
		}
		ip = w.address()
	default:
		return w.manual("disabled")
	}
	if w.ctx.Err() != nil {
		return w.manual("listener_failed")
	}
	if ip == nil {
		return w.manual("no_local_alias")
	}
	if ip.Equal(net.IPv4(127, 0, 0, 1)) && strings.HasPrefix(w.endpoint, "http://127.0.0.1:8123/") {
		return w.manual("port_busy")
	}
	return w.startLAN(ip, func() (net.Listener, error) { return net.Listen("tcp4", net.JoinHostPort(ip.String(), "8123")) }, publish)
}
func (w *Window) startLAN(ip net.IP, listen func() (net.Listener, error), publish aliasPublisher) bool {
	if w.ctx.Err() != nil {
		return w.manual("listener_failed")
	}
	ln, e := listen()
	if e != nil {
		// Winsock reports WSAEADDRINUSE, or WSAEACCES for exclusive binds.
		if errors.Is(e, syscall.EADDRINUSE) || runtime.GOOS == "windows" && (errors.Is(e, syscall.Errno(10048)) || errors.Is(e, syscall.Errno(10013))) {
			return w.manual("port_busy")
		}
		return w.manual("listener_failed")
	}
	life, stop := context.WithCancelCause(w.ctx)
	ended, ok := publish(life, ip, stop)
	select {
	case <-ended:
		ok = false
	default:
	}
	if !ok || life.Err() != nil {
		stop(nil)
		ln.Close()
		return w.manual(aliasReason(life))
	}
	srv := &http.Server{Handler: w, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 12 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0)}
	var loop net.Listener
	if ip.IsPrivate() && !strings.HasPrefix(w.endpoint, "http://127.0.0.1:8123/") {
		// A browser on this machine may use an existing loopback mapping.
		// Never displace the engine or another application's listener.
		loop, _ = net.Listen("tcp4", "127.0.0.1:8123")
	}
	w.setStatus(CallbackStatus{Mode: "auto"})
	if loop != nil {
		go func() { defer stop(nil); _ = srv.Serve(loop) }()
	}
	go func() { defer stop(nil); _ = srv.Serve(ln) }()
	go func() {
		select {
		case <-life.Done():
		case <-ended:
		case <-w.consumed:
		}
		select {
		case <-w.consumed:
		default:
			w.manual(aliasReason(life))
		}
		stop(nil)
		_ = ln.Close()
		if loop != nil {
			_ = loop.Close()
		}
		// Allow the final static acknowledgement to finish writing its body
		// and HTTP framing before dropping the browser's socket.
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if srv.Shutdown(shutdown) != nil {
			_ = srv.Close()
		}
	}()
	return true
}
