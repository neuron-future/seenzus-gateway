package xiaomi

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
)

func TestCallbackRevocationBeforeWrite(t *testing.T) {
	for _, mode := range []string{"binding", "ttl"} {
		t.Run(mode, func(t *testing.T) {
			var hits atomic.Int32
			engine := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				hits.Add(1)
			}))
			defer engine.Close()
			binding, revoke := access.WithBindingLifetime(t.Context())
			defer revoke()
			ttl := time.Minute
			if mode == "ttl" {
				ttl = time.Second
			}
			life, cancel := context.WithTimeout(binding, ttl)
			defer cancel()
			const state = "synthetic-return-state"
			redirect := "http://" + callbackHost + "/api/webhook/fixture"
			login := "https://account.xiaomi.com/oauth2/authorize?" + url.Values{"redirect_uri": {redirect}, "response_type": {"code"}, "state": {state}}.Encode()
			window, err := New(life, login, engine.Listener.Addr().(*net.TCPAddr).Port)
			if err != nil {
				t.Fatal(err)
			}
			defer window.Close()
			window.SetAuthority(func(effect func() error) error {
				if life.Err() != nil {
					return life.Err()
				}
				return effect()
			})
			// Stop after the initial grant and deadline checks, before the
			// write lock. Keep the browser alive throughout revocation.
			ready, resume, left := make(chan struct{}), make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			window.beforeWrite = sync.OnceFunc(func() {
				close(ready)
				<-resume
				close(left)
			})
			result := make(chan int, 1)
			go func() {
				r := httptest.NewRequest("GET", window.path+"?code=test&state="+state, nil)
				r.Host = callbackHost
				w := httptest.NewRecorder()
				window.ServeHTTP(w, r)
				result <- w.Code
			}()
			select {
			case <-ready:
			case <-time.After(3 * time.Second):
				t.Fatal("callback never reached write barrier")
			}
			if mode == "binding" {
				revoke()
				window.mu.Lock()
				closed := window.closed && window.conn != nil && window.conn.closed.Load()
				window.mu.Unlock()
				if !closed {
					t.Fatal("binding stop did not close the socket synchronously")
				}
			}
			<-life.Done()
			release()
			<-left
			if <-result != http.StatusBadRequest {
				t.Fatal("revoked callback acknowledged")
			}
			engine.Close()
			if hits.Load() != 0 {
				t.Fatal("revoked callback reached engine")
			}
			select {
			case <-window.Delivered():
				t.Fatal("revoked callback marked delivered")
			default:
			}
		})
	}
}

// Simulate a delayed context timer. The deadline on the actual TCP socket
// must work even if no cancellation goroutine runs before the writer resumes.
type delayedCallbackTimer struct {
	context.Context
	limit time.Time
}

func (d delayedCallbackTimer) Deadline() (time.Time, bool) { return d.limit, true }

type observedCallbackSocket struct {
	net.Conn
	writes     atomic.Int32
	closed     chan struct{}
	beforeSend func()
}

func (s *observedCallbackSocket) Write(p []byte) (int, error) {
	s.writes.Add(1)
	if s.beforeSend != nil {
		s.beforeSend()
	}
	return s.Conn.Write(p)
}

func (s *observedCallbackSocket) Close() error {
	err := s.Conn.Close()
	close(s.closed)
	return err
}

func TestCallbackSocketBarrier(t *testing.T) {
	for _, mode := range []string{"binding", "workers", "daemon", "ttl"} {
		for _, boundary := range []string{"before-admission", "after-final-check"} {
			t.Run(mode+"/"+boundary, func(t *testing.T) {
				ln, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				client, err := net.Dial("tcp4", ln.Addr().String())
				if err != nil {
					t.Fatal(err)
				}
				defer client.Close()
				engine, err := ln.Accept()
				if err != nil {
					t.Fatal(err)
				}
				defer engine.Close()
				daemon, quit := access.WithBindingLifetime(t.Context())
				defer quit()
				worker, stopWorkers := access.WithBindingLifetime(daemon)
				defer stopWorkers()
				binding, revoke := access.WithBindingLifetime(worker)
				defer revoke()
				life, cancel := context.WithCancel(binding)
				w := &Window{ctx: life, cancel: cancel}
				access.RegisterBindingBarrier(life, w.Close)
				defer w.Close()
				ready, resume := make(chan struct{}), make(chan struct{})
				release := sync.OnceFunc(func() { close(resume) })
				defer release()
				pause := func() { close(ready); <-resume }
				raw := &observedCallbackSocket{Conn: client, closed: make(chan struct{})}
				if boundary == "before-admission" {
					w.beforeWrite = pause
				} else {
					// Already past the last user-space check, paused inside
					// the wrapper immediately before the real TCP write.
					raw.beforeSend = pause
				}
				limit := time.Now().Add(time.Minute)
				if mode == "ttl" {
					limit = time.Now().Add(250 * time.Millisecond)
				}
				conn, err := w.attach(delayedCallbackTimer{life, limit}, raw)
				if err != nil {
					t.Fatal(err)
				}
				written := make(chan int, 1)
				go func() {
					n, err := conn.Write([]byte("GET / HTTP/1.0\r\n\r\n"))
					if err == nil {
						n = -1
					}
					written <- n
				}()
				select {
				case <-ready:
				case <-time.After(3 * time.Second):
					t.Fatal("writer missed barrier")
				}
				stopped := make(chan struct{})
				if mode != "ttl" {
					stop := map[string]context.CancelFunc{"binding": revoke, "workers": stopWorkers, "daemon": quit}[mode]
					go func() { stop(); close(stopped) }()
					select {
					case <-raw.closed:
						if boundary == "after-final-check" && (binding.Err() != nil || worker.Err() != nil || daemon.Err() != nil) {
							t.Fatal("canceled a parent before draining its socket")
						}
					case <-time.After(3 * time.Second):
						t.Fatal("close waited on stalled writer")
					}
				} else {
					time.Sleep(time.Until(limit) + 20*time.Millisecond)
					close(stopped)
				}
				release()
				select {
				case n := <-written:
					if n != 0 {
						t.Fatal("write succeeded after revocation or TTL")
					}
				case <-time.After(3 * time.Second):
					t.Fatal("write did not return")
				}
				select {
				case <-stopped:
				case <-time.After(3 * time.Second):
					t.Fatal("writer did not drain")
				}
				want := int32(0)
				if boundary == "after-final-check" {
					want = 1
				}
				if raw.writes.Load() != want {
					t.Fatal("unexpected socket admission count")
				}
				w.Close()
				if err := engine.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				if n, err := engine.Read(make([]byte, 1)); n != 0 || err != io.EOF {
					t.Fatal("engine did not see an empty stream", n, err)
				}
			})
		}
	}
}

func TestClaimedCallbackReleasesListenerAndRegistration(t *testing.T) {
	for _, mode := range []string{"missing_authority", "revoked", "upstream_error", "upstream_timeout"} {
		t.Run(mode, func(t *testing.T) {
			var hits atomic.Int32
			engine := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if mode == "upstream_timeout" {
					<-r.Context().Done()
					return
				}
				rw.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer engine.Close()
			const redirect = "http://" + callbackHost + "/api/webhook/test-claim"
			const state = "synthetic-bound-claim-state"
			addr := "https://account.xiaomi.com/oauth2/authorize?" + url.Values{"redirect_uri": {redirect}, "response_type": {"code"}, "state": {state}}.Encode()
			window, err := New(t.Context(), addr, engine.Listener.Addr().(*net.TCPAddr).Port)
			if err != nil {
				t.Fatal(err)
			}
			defer window.Close()
			var scope sync.RWMutex
			allowed := true
			if mode != "missing_authority" {
				window.SetAuthority(func(effect func() error) error {
					scope.RLock()
					defer scope.RUnlock()
					if !allowed {
						return errors.New("revoked")
					}
					return effect()
				})
			}
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			registrationClosed := make(chan struct{})
			if !window.startLAN(net.IPv4(127, 0, 0, 1), func() (net.Listener, error) { return ln, nil }, func(ctx context.Context, _ net.IP, _ context.CancelCauseFunc) (<-chan struct{}, bool) {
				go func() { <-ctx.Done(); close(registrationClosed) }()
				return ctx.Done(), true
			}) {
				t.Fatal("could not start isolated callback")
			}
			if mode == "revoked" {
				scope.Lock()
				allowed = false
				scope.Unlock()
			}
			req, _ := http.NewRequest("GET", "http://"+ln.Addr().String()+window.path+"?code=synthetic&state="+state, nil)
			req.Host = callbackHost
			client := http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 12 * time.Second}
			res, err := client.Do(req)
			if err != nil {
				t.Fatal("error acknowledgement was interrupted")
			}
			body, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || res.StatusCode != http.StatusBadRequest || string(body) != "Invalid or expired callback\n" {
				t.Fatal("wrong failure response")
			}
			if hits.Load() == 0 && (mode == "upstream_error" || mode == "upstream_timeout") || hits.Load() != 0 && (mode == "missing_authority" || mode == "revoked") {
				t.Fatal("wrong guarded delivery count")
			}
			select {
			case <-window.Delivered():
				t.Fatal("failed exchange announced success")
			default:
			}
			select {
			case <-registrationClosed:
			case <-time.After(time.Second):
				t.Fatal("failed delivery retained the registration")
			}
			deadline := time.Now().Add(time.Second)
			for {
				reuse, e := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)))
				if e == nil {
					reuse.Close()
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("consumed window kept the port")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if window.Paste(t.Context(), "code=synthetic&state="+state) == nil {
				t.Fatal("consumed callback allowed a retry")
			}
		})
	}
}
