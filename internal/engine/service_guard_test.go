package engine

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

type probeListener struct {
	net.Listener
	peers chan *probeConn
}

type probeConn struct {
	net.Conn
	received atomic.Int64
	closed   chan struct{}
}

func (l probeListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	p := &probeConn{Conn: conn, closed: make(chan struct{}, 1)}
	l.peers <- p
	return p, nil
}

func (p *probeConn) Read(buf []byte) (int, error) {
	n, err := p.Conn.Read(buf)
	p.received.Add(int64(n))
	return n, err
}

func (p *probeConn) Close() error {
	err := p.Conn.Close()
	select {
	case p.closed <- struct{}{}:
	default:
	}
	return err
}

func TestServiceGuardAfterDial(t *testing.T) {
	for _, mode := range []string{"deadline", "generation", "valid"} {
		t.Run(mode, func(t *testing.T) {
			var posts, dials atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			peers := make(chan *probeConn, 4)
			server.Listener = probeListener{server.Listener, peers}
			server.Start()
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			transport := server.Client().Transport.(*http.Transport)
			dial := (&net.Dialer{}).DialContext
			resume := make(chan struct{})
			transport.DialContext = func(dialCtx context.Context, network, addr string) (net.Conn, error) {
				n := dials.Add(1)
				conn, err := dial(dialCtx, network, addr)
				if err == nil && n == 2 {
					// TCP connected, but the transport cannot start writing yet.
					select {
					case <-resume:
					case <-ctx.Done():
						conn.Close()
						return nil, ctx.Err()
					}
				}
				return conn, err
			}
			c := &Client{base: server.URL, http: server.Client()}
			ordinary := func() {
				t.Helper()
				if _, err := c.request(ctx, "GET", "/api/states", nil, ""); err != nil {
					t.Fatal(err)
				}
			}
			ordinary()
			normal := <-peers
			var elapsed atomic.Int64
			var replaced atomic.Bool
			guard := WithServiceGuard(ctx, func() bool { return elapsed.Load() < 120000 && !replaced.Load() })
			done := make(chan error, 1)
			go func() {
				_, err := c.request(guard, "POST", "/api/services/switch/turn_on", map[string]any{}, "")
				done <- err
			}()
			var peer *probeConn
			select {
			case peer = <-peers:
			case <-done:
				t.Fatal("guarded request reused the ordinary connection")
			case <-ctx.Done():
				t.Fatal("missing guarded connection")
			}
			switch mode {
			case "deadline":
				elapsed.Store(120000)
			case "generation":
				replaced.Store(true)
			}
			close(resume)
			err := <-done
			select {
			case <-peer.closed:
			case <-ctx.Done():
				t.Fatal("dedicated connection was not closed")
			}
			if mode == "valid" {
				if err != nil || posts.Load() != 1 || peer.received.Load() == 0 {
					t.Fatal("valid service request not delivered")
				}
			} else if err == nil || posts.Load() != 0 || peer.received.Load() != 0 || ctx.Err() != nil {
				t.Fatal("invalid grant wrote HTTP bytes", posts.Load(), peer.received.Load())
			}
			ordinary()
			if dials.Load() != 2 || len(normal.closed) != 0 {
				t.Fatal("ordinary connection pool was disturbed")
			}
		})
	}
}

type expiringBody struct{ expire func() }

func (b expiringBody) MarshalJSON() ([]byte, error) {
	b.expire()
	return []byte("{}"), nil
}

func TestServiceGuardAtHTTPBoundary(t *testing.T) {
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	c := &Client{base: server.URL, http: server.Client()}
	live := true
	ctx := WithServiceGuard(t.Context(), func() bool { return live })
	if _, err := c.request(ctx, http.MethodPost, "/api/services/switch/turn_on", expiringBody{func() { live = false }}, ""); err != context.Canceled || posts.Load() != 0 {
		t.Fatal("sent after expiry during request encoding")
	}
	live = true
	if _, err := c.request(ctx, http.MethodPost, "/api/services/switch/turn_on", nil, ""); err != nil || posts.Load() != 1 {
		t.Fatal("valid request did not reach local HTTP server")
	}
}
