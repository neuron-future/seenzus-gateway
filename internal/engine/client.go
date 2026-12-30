// Package engine owns the local engine transport and its Compose project.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

type Client struct {
	Root, Deploy           string
	InstallDockerTarget    string // Installer snapshot and rollback, before settings have been committed.
	EnginePort, BrokerPort int
	base                   string
	http                   *http.Client
	tokenMu                sync.RWMutex
	token                  string
	// Serialize credential transitions even when several requests arrive at boot.
	onboardMu  sync.Mutex
	ServiceMu  sync.Mutex
	Companions *CompanionView // daemon display only, installed before serving
	FlowMu     sync.Mutex
	// Installed by the writable daemon before serving. The returned release
	// belongs to the actual configuration POST, including a detached reader.
	BeforeFlowWrite func(context.Context) (release func(), err error)
}

func New(root, deploy string, enginePort, brokerPort int) *Client {
	if p, err := filepath.Abs(root); err == nil {
		root = p
	}
	if p, err := filepath.Abs(deploy); err == nil {
		deploy = p
	}
	// Requests and bearer credentials stay on the loopback connection.
	transport := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext, IdleConnTimeout: 30 * time.Second, MaxIdleConnsPerHost: 8}
	if config.ExternalEngine(root) {
		transport.DialContext = config.SocketDial
	}
	return &Client{Root: root, Deploy: deploy, EnginePort: enginePort, BrokerPort: brokerPort, base: "http://127.0.0.1:" + strconv.Itoa(enginePort), http: &http.Client{Transport: transport, Timeout: 3 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

type HTTPError struct{ Status int }

func (e *HTTPError) Error() string { return fmt.Sprintf("engine HTTP %d", e.Status) }
func StatusIs(err error, status int) bool {
	var h *HTTPError
	return errors.As(err, &h) && h.Status == status
}

func (c *Client) setToken(t string) { c.tokenMu.Lock(); c.token = t; c.tokenMu.Unlock() }
func (c *Client) credentials() (string, error) {
	c.tokenMu.RLock()
	t := c.token
	c.tokenMu.RUnlock()
	if t != "" {
		return t, nil
	}
	var s authState
	if err := config.ReadPrivate(c.Root, "engine.json", &s); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", config.NewError(4, "engine_uninitialized", "Local engine credentials are not ready")
		}
		return "", err
	}
	if s.Token == "" {
		return "", config.NewError(4, "engine_uninitialized", "Local engine initialization is incomplete")
	}
	// Do not cache a disk read over a concurrently refreshed session.
	return s.Token, nil
}

type serviceGuardKey struct{}

// WithServiceGuard attaches a revocable precondition to a single control.
// It may be checked repeatedly, including after blocking preparation work.
func WithServiceGuard(ctx context.Context, live func() bool) context.Context {
	return context.WithValue(ctx, serviceGuardKey{}, live)
}

func CheckServiceGuard(ctx context.Context) error {
	if live, ok := ctx.Value(serviceGuardKey{}).(func() bool); ok && (live == nil || !live()) {
		return context.Canceled
	}
	return ctx.Err()
}

// The transport may finish dialing long after request preparation. Keep
// the original request context here: net/http can detach its dial context
// from request cancellation. A failed guard must not write even a header.
type guardedServiceConn struct {
	net.Conn
	ctx context.Context
}

func (c *guardedServiceConn) Write(p []byte) (int, error) {
	if err := CheckServiceGuard(c.ctx); err != nil {
		_ = c.Conn.Close()
		return 0, err
	}
	return c.Conn.Write(p)
}

func (c *Client) doGuardedService(req *http.Request) (*http.Response, error) {
	base, ok := c.http.Transport.(*http.Transport)
	if !ok || req.URL.Scheme != "http" {
		return nil, context.Canceled
	}
	// The engine uses direct HTTP over loopback or a Unix socket. Preserve
	// its dial policy, but never borrow or return a connection to its pool.
	dial := base.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: 5 * time.Second}).DialContext
	}
	client := *c.http
	client.Transport = &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &guardedServiceConn{Conn: conn, ctx: req.Context()}, nil
		},
	}
	return client.Do(req)
}

func (c *Client) REST(ctx context.Context, method, path string, body any) (any, error) {
	token, err := c.credentials()
	if err != nil {
		return nil, err
	}
	return c.request(ctx, method, path, body, token)
}

func (c *Client) request(ctx context.Context, method, path string, body any, token string) (any, error) {
	return c.requestWithStatus(ctx, method, path, body, token, 0)
}

// DeleteEntry requires the engine's completed removal response. A 202,
// empty body or unrelated 2xx response is not a deletion receipt.
func (c *Client) DeleteEntry(ctx context.Context, id string) error {
	token, err := c.credentials()
	if err != nil {
		return err
	}
	v, err := c.requestWithStatus(ctx, http.MethodDelete, "/api/config/config_entries/entry/"+url.PathEscape(id), nil, token, http.StatusOK)
	if err != nil {
		return err
	}
	result, _ := v.(map[string]any)
	if _, ok := result["require_restart"].(bool); !ok || len(result) != 1 {
		return config.NewError(4, "removal_unconfirmed", "The engine did not confirm integration removal.")
	}
	return ctx.Err()
}

func (c *Client) requestWithStatus(ctx context.Context, method, path string, body any, token string, expected int) (any, error) {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return nil, errors.New("invalid engine request path")
	}
	var reader io.Reader
	var mime string
	switch v := body.(type) {
	case nil:
	case url.Values:
		reader = strings.NewReader(v.Encode())
		mime = "application/x-www-form-urlencoded"
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, errors.New("invalid request data")
		}
		reader = bytes.NewReader(b)
		mime = "application/json"
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return nil, errors.New("invalid engine request")
	}
	if mime != "" {
		req.Header.Set("Content-Type", mime)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// Reading credentials and encoding the service request can outlive
	// a lease even after the pool verified the target and its current state.
	do := c.http.Do
	if method == http.MethodPost && strings.HasPrefix(path, "/api/services/") {
		if err := CheckServiceGuard(ctx); err != nil {
			return nil, err
		}
		if ctx.Value(serviceGuardKey{}) != nil {
			do = c.doGuardedService
		}
	}
	res, err := do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, config.NewError(4, "engine_unavailable", "Local engine API is unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 || expected != 0 && res.StatusCode != expected {
		return nil, &HTTPError{res.StatusCode}
	}
	if res.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	var result any
	decoder := json.NewDecoder(io.LimitReader(res.Body, 64<<20))
	err = decoder.Decode(&result)
	if expected != 0 && err == nil && decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid engine response")
	}
	if errors.Is(err, io.EOF) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("invalid engine response")
	}
	return result, nil
}

func stringField(v any, key string) string {
	obj, _ := v.(map[string]any)
	s, _ := obj[key].(string)
	return s
}
func wait(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
