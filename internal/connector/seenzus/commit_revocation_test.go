package seenzus

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestCommitRevokedBeforeSend(t *testing.T) {
	c := testPairConnector(t)
	agent, _, err := c.agents.Issue("relay", access.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := access.WithPairingAuthority(t.Context(), access.PairingAuthority{
		Owner: "mcp/agent/" + agent.ID, MCP: true, Window: t.Context(),
		Commit: func(fn func() error) error { return c.agents.WhileAdmin(agent.ID, fn) },
	})
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cloud := v2Server(t, c, ln.Addr().(*net.TCPAddr).Port)
	cloud.result.Store("retry")
	if _, err = c.Do(ctx, "bind", object{"mode": "relay", "environment": "custom", "api_base": cloud.server.URL + "/api/seenzus", "callback_scope": "local"}); err != nil {
		t.Fatal(err)
	}
	p := c.pairing
	link := p.redirect + "?code=fixture-return-code&state=" + p.cloud.State + "&environment=custom&session_id=" + p.cloud.ID + "&app=1"
	paused, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	attempts := 0
	c.beforeCommit = func() {
		attempts++
		if attempts == 2 {
			close(paused)
			<-release
		}
	}
	go func() { defer close(done); receive(c, link) }()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
		<-done
	}()
	select {
	case <-paused:
	case <-done:
		t.Fatal("no retry")
	case <-time.After(5 * time.Second):
		t.Fatal("retry did not reach dispatch barrier")
	}
	before := cloud.commits.Load()
	if before != 1 {
		t.Fatalf("initial requests=%d", before)
	}
	// Keep a working server and a warm HTTP connection while revocation wins.
	cloud.result.Store("ok")
	if err = c.agents.Revoke(agent.ID); err != nil {
		t.Fatal(err)
	}
	rows, err := access.New(c.root).List()
	if err != nil || len(rows) != 0 {
		t.Fatal("revocation not durable")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("revoked retry did not finish")
	}
	if n := cloud.commits.Load() - before; n != 0 {
		t.Errorf("POST /callback/commit after Revoke returned: got %d, want 0", n)
	}
	if cloud.cancels.Load() != 1 || attempts != 2 {
		t.Errorf("cancels=%d attempts=%d", cloud.cancels.Load(), attempts)
	}
	b, err := c.load()
	cfg, e := config.Load(c.root)
	if err != nil || e != nil || len(cfg.Connectors) != 0 || b.Pending != nil || b.Broker != "" || b.PairOwner != "" || c.cancel != nil || c.committing {
		t.Error("candidate, worker or transaction retained")
	}
	view, err := c.Do(t.Context(), "bind", object{"mode": "relay", "operation": "poll"})
	if err != nil || obj(view)["status"] != "idle" {
		t.Error("not idle")
	}
	if err = ln.SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if conn, e := ln.AcceptTCP(); e == nil {
		conn.Close()
		t.Fatal("unexpected MQTT connection")
	} else if !e.(net.Error).Timeout() {
		t.Fatal(e)
	}
	t.Logf("post-revocation commits=%d cancel=%d, callback joined", cloud.commits.Load()-before, cloud.cancels.Load())
}

// A pooled delegate might have a ready socket even when Done is also ready.
type readyCommitTransport struct{ called bool }

func (r *readyCommitTransport) RoundTrip(*http.Request) (*http.Response, error) {
	r.called = true
	return nil, errors.New("unexpected dispatch")
}

func TestCommitTransportRejectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1/", nil)
	if err != nil {
		t.Fatal(err)
	}
	ready := &readyCommitTransport{}
	transport := newCommitTransport(ctx)
	cancel()
	if _, err = (commitTransport{next: ready}).RoundTrip(req); err != context.Canceled || ready.called {
		t.Fatal("canceled request reached delegate")
	}
	// A transport dial may have a context detached from the HTTP request.
	tr := transport.next.(*http.Transport)
	if _, err = tr.DialContext(context.WithoutCancel(ctx), "tcp", "invalid"); err != context.Canceled {
		t.Fatal("dial escaped cancellation")
	}
	conn := &commitConn{ctx: ctx}
	if n, err := conn.Write([]byte("post")); n != 0 || err != context.Canceled {
		t.Fatal("write after cancellation")
	}
}

// Observe the first socket below TLS. A later, independent cancel is allowed.
type commitProbeListener struct {
	net.Listener
	first atomic.Bool
	read  chan int
}

func (l *commitProbeListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil && l.first.CompareAndSwap(false, true) {
		return &commitProbeConn{Conn: conn, read: l.read}, nil
	}
	return conn, err
}

type commitProbeConn struct {
	net.Conn
	once sync.Once
	read chan int
}

func (c *commitProbeConn) Read(buf []byte) (int, error) {
	n, err := c.Conn.Read(buf)
	if n > 0 || err != nil {
		c.once.Do(func() { c.read <- n })
	}
	return n, err
}

func TestCommitWriteRevocation(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		t.Run(scheme, func(t *testing.T) {
			c := testPairConnector(t)
			agent, _, err := c.agents.Issue("relay", access.Admin, nil)
			if err != nil {
				t.Fatal(err)
			}
			mqtt, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer mqtt.Close()
			var commits, cancels atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST " + prefixV2 + "callback/commit":
					commits.Add(1)
				case "POST " + prefixV2 + "callback/cancel":
					cancels.Add(1)
				default:
					t.Error("unexpected callback")
				}
				_, _ = w.Write([]byte("{\"ok\":true}"))
			}))
			probe := &commitProbeListener{Listener: server.Listener, read: make(chan int, 1)}
			server.Listener = probe
			if scheme == "https" {
				server.StartTLS()
				// Trust only the loopback fixture for the independent cancel.
				old := http.DefaultTransport
				http.DefaultTransport = server.Client().Transport
				defer func() { http.DefaultTransport = old }()
			} else {
				server.Start()
			}
			defer server.Close()
			b, err := bindingFromPair(object{"mqtt": object{"scheme": "mqtt", "host": "127.0.0.1", "port": mqtt.Addr().(*net.TCPAddr).Port, "bridgeId": "bridge", "topicRoot": "seenzus-gateway-test/" + uuid(), "username": "fixture", "password": "fixture"}}, "wps_test")
			if err != nil {
				t.Fatal(err)
			}
			b.PairOwner = "mcp/agent/" + agent.ID
			b.Environment = "custom"
			b.Pending = &pendingCommit{Owner: b.PairOwner, API: server.URL + "/api/seenzus", Token: proofV2, Expires: time.Now().Add(time.Minute)}
			if err = config.WritePrivate(c.root, bindingFile, b); err != nil {
				t.Fatal(err)
			}
			if b, err = c.load(); err != nil {
				t.Fatal(err)
			}

			paused, release := make(chan *commitConn, 1), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			done := make(chan struct{})
			ctx := context.WithValue(c.parent, commitWriteHook{}, func(conn *commitConn) {
				paused <- conn
				<-release
			})
			go func() {
				defer close(done)
				c.life.Lock()
				defer c.life.Unlock()
				_, _, _ = c.resumeCommit(ctx, b)
			}()
			defer func() { resume(); <-done }()
			var conn *commitConn
			select {
			case conn = <-paused:
			case <-done:
				t.Fatal("commit never reached socket write")
			case <-time.After(4 * time.Second):
				t.Fatal("write not reached")
			}
			revoked := make(chan error, 1)
			go func() { revoked <- c.agents.Revoke(agent.ID) }()
			select {
			case n := <-probe.read:
				if n != 0 {
					t.Fatalf("first socket received %d bytes", n)
				}
			case err := <-revoked:
				t.Fatalf("Revoke returned with writer paused: %v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("socket not closed before writer resumed")
			}
			deadline := time.Now().Add(2 * time.Second)
			for !conn.revoked.Load() && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if conn.writeMu.TryLock() {
				conn.writeMu.Unlock()
				t.Fatal("unlocked while writer paused")
			}
			if !conn.revoked.Load() {
				t.Fatal("missing write barrier")
			}
			select {
			case err := <-revoked:
				t.Fatalf("Revoke did not join writer: %v", err)
			default:
			}
			resume()
			select {
			case err := <-revoked:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Revoke blocked")
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("commit did not finish")
			}
			if commits.Load() != 0 || cancels.Load() != 1 {
				t.Fatalf("commit=%d cancel=%d", commits.Load(), cancels.Load())
			}
			b, err = c.load()
			cfg, e := config.Load(c.root)
			if err != nil || e != nil || len(cfg.Connectors) != 0 || b.Pending != nil || b.Broker != "" || b.PairOwner != "" || c.cancel != nil || c.committing {
				t.Fatal("candidate or transaction retained")
			}
			status, err := c.Do(t.Context(), "bind", object{"mode": "relay", "operation": "poll"})
			if err != nil || obj(status)["status"] != "idle" {
				t.Fatal("not idle")
			}
			if err = mqtt.SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			if socket, e := mqtt.AcceptTCP(); e == nil {
				socket.Close()
				t.Fatal("unexpected MQTT")
			} else if !e.(net.Error).Timeout() {
				t.Fatal(e)
			}
			t.Log("first socket bytes=0, POST commit=0 cancel=1, idle, MQTT=0")
		})
	}
}

type slowCommitSocket struct {
	net.Conn
	started chan struct{}
}

func (c *slowCommitSocket) Write(b []byte) (int, error) {
	close(c.started)
	return c.Conn.Write(b)
}

func TestCommitWriteBlocked(t *testing.T) {
	store := access.New(t.TempDir())
	agent, _, err := store.Issue("relay", access.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cleanup, err := store.AdminContext(t.Context(), agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	client, server := net.Pipe()
	defer server.Close()
	raw := &slowCommitSocket{Conn: client, started: make(chan struct{})}
	conn := &commitConn{Conn: raw, ctx: ctx}
	if err = access.RegisterAdminBarrier(ctx, conn.revoke); err != nil {
		t.Fatal(err)
	}
	writer := make(chan error, 1)
	go func() { _, e := conn.Write([]byte("blocked")); writer <- e }()
	<-raw.started
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- store.Revoke(agent.ID) }()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked write prevented revocation")
	}
	if err = <-writer; err == nil {
		t.Fatal("write succeeded")
	}
	if n, err := conn.Write([]byte("later")); n != 0 || err != context.Canceled {
		t.Fatal("connection reopened")
	}
	t.Logf("blocked writer joined in %s", time.Since(start))
}

// Model the previous check-only path by deliberately omitting registration.
func TestCommitWriteWithoutBarrierControl(t *testing.T) {
	s := access.New(t.TempDir())
	token, _, err := s.Issue("control", access.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cleanup, err := s.AdminContext(t.Context(), token.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	peer, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err = peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn := &commitConn{Conn: raw, ctx: context.WithValue(ctx, commitWriteHook{}, func(*commitConn) {
		if err := s.Revoke(token.ID); err != nil {
			t.Fatal(err)
		}
	})}
	if _, err = conn.Write([]byte("POST")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if _, err = io.ReadFull(peer, buf); err != nil || string(buf) != "POST" {
		t.Fatal("control did not reproduce the previous race")
	}
	t.Log("unregistered control: 4 bytes received after successful Revoke")
}

func TestCommitWriteAuthorizedTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.Method != "POST" || r.URL.Path != prefixV2+"callback/commit" {
			t.Error("unexpected request")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	s := access.New(t.TempDir())
	agent, _, err := s.Issue("relay", access.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cleanup, err := s.AdminContext(t.Context(), agent.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	transport := newCommitTransport(ctx)
	transport.next.(*http.Transport).TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	client := http.Client{Transport: transport, Timeout: 3 * time.Second}
	req, err := http.NewRequestWithContext(ctx, "POST", server.URL+prefixV2+"callback/commit", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		t.Fatal(res.StatusCode)
	}
}
