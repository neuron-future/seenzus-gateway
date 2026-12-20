package daemon

import (
	"context"
	"io"
	"net"
	"net/http/httptrace"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/adapter/xiaomi"
	"github.com/neuron-future/seenzus-gateway/internal/authsession"
	"github.com/neuron-future/seenzus-gateway/internal/availability/availabilitytest"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Exercise the same worker -> connector lifetime chain as startWorkers
// and Connector.start without starting a broker or an engine. GotConn stops
// net/http after the callback socket has been attached, before any request.
func TestRemoteStopWorkers(t *testing.T) {
	for _, mode := range []string{"workers", "quit", "concurrent"} {
		t.Run(mode, func(t *testing.T) {
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			daemon, quit := access.WithBindingLifetime(t.Context())
			defer quit()
			s := &Server{ctx: daemon, quit: quit}
			worker := s.workerContext()
			binding, revoke := access.WithBindingLifetime(worker)
			defer revoke()
			attached, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { close(attached); <-resume }}
			const state = "synthetic-shutdown-state"
			login := "https://account.xiaomi.com/oauth2/authorize?" + url.Values{
				"redirect_uri": {"http://homeassistant.local:8123/api/webhook/fixture"},
				"state":        {state}, "response_type": {"code"},
			}.Encode()
			window, err := xiaomi.New(httptrace.WithClientTrace(binding, trace), login, ln.Addr().(*net.TCPAddr).Port)
			if err != nil {
				t.Fatal(err)
			}
			defer window.Close()
			window.SetAuthority(func(effect func() error) error { return effect() })
			if !window.PasteAsync("code=fixture&state=" + state) {
				t.Fatal("callback rejected before shutdown")
			}
			wait := func(ch <-chan struct{}, what string) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(3 * time.Second):
					t.Fatal(what)
				}
			}
			wait(attached, "callback did not reach TCP write boundary")
			engine, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer engine.Close()

			// Keep one binding release in flight. Even a late binding must
			// be rejected while both parent contexts are still live.
			draining, finish := make(chan struct{}), make(chan struct{})
			unblock := sync.OnceFunc(func() { close(finish) })
			defer unblock()
			access.RegisterBindingBarrier(binding, func() { close(draining); <-finish })
			s.gate.Lock()
			defer s.gate.Unlock()
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				switch mode {
				case "workers":
					s.stopWorkers()
				case "quit":
					s.quit()
				case "concurrent":
					done := make(chan struct{})
					go func() { s.quit(); close(done) }()
					s.stopWorkers()
					<-done
				}
			}()
			wait(draining, "stop blocked on daemon gate")
			if worker.Err() != nil || binding.Err() != nil || daemon.Err() != nil {
				t.Fatal("parent canceled before binding drained")
			}
			late, end := access.WithBindingLifetime(worker)
			defer end()
			if late.Err() == nil {
				t.Fatal("late binding admitted during stop")
			}
			unblock()
			wait(stopped, "stop did not return")
			if worker.Err() == nil || binding.Err() == nil {
				t.Fatal("lifetime still active")
			}
			select {
			case <-window.Done():
			default:
				t.Fatal("window still open after stop")
			}
			if err := engine.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if n, err := engine.Read(make([]byte, 1)); n != 0 || err != io.EOF {
				t.Fatal("expected EOF before releasing HTTP writer", n, err)
			}
			release()
			wait(window.Consumed(), "callback did not unwind")
			select {
			case <-window.Delivered():
				t.Fatal("callback delivered after stop")
			default:
			}
		})
	}
}

func TestSessionLanguageOnReset(t *testing.T) {
	s, _ := entryFixture(t)
	for _, language := range []string{"", "zh-Hans", "en"} {
		if err := config.Update(s.root, func(settings *config.Settings) { settings.Language = language }); err != nil {
			t.Fatal(err)
		}
		want, err := config.EngineLanguage(s.root)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.reset(); err != nil {
			t.Fatal(err)
		}
		if got := s.sessions.DefaultLanguage; got == "" || got != want {
			t.Fatalf("configured %q, got %q, want engine language %q", language, got, want)
		}
	}
	s.sessions.Close()
}

func TestRemoteCancelDuringInstall(t *testing.T) {
	s := &Server{root: t.TempDir()}
	started, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	s.sessions = authsession.New(s.root, 1, func(ctx context.Context, group, action string, args map[string]any) (any, error) {
		switch group + "/" + action {
		case "device/list":
			return []map[string]any{}, nil
		case "integration/search":
			return []map[string]any{{"domain": args["query"], "source": "community"}}, nil
		case "integration/install":
			if args["dry_run"] == true {
				return map[string]any{"license_url": "https://example.invalid/LICENSE", "license_text": "terms", "commit": "fixture", "license_sha256": "fixture"}, nil
			}
			close(started)
			<-ctx.Done()
			close(cancelled)
			<-release // Simulate a slow unwind while still holding the daemon gate.
			return map[string]any{"installed": true}, nil
		}
		t.Error("continued into flow after cancellation")
		return nil, invalidArgs()
	}, &s.gate)
	s.waiter.Store(s.sessions)
	g := remoteGateway{s, s.sessions}
	binding, revoke := context.WithCancel(t.Context())
	defer s.sessions.Close()
	defer close(release)
	defer revoke()
	call := func(action string, body map[string]any) map[string]any {
		t.Helper()
		body["owner"] = "owner"
		v, err := g.Auth(t.Context(), binding, action, "owner", body)
		if err != nil {
			t.Fatal(action, err)
		}
		return v
	}
	call("start", map[string]any{"domain": "midea_auto_cloud"})
	deadline := time.After(5 * time.Second)
	for {
		v := call("status", map[string]any{})
		if v["step"].(map[string]any)["kind"] == "license" {
			s.gate.Lock()
			s.gate.Unlock()
			call("submit", map[string]any{"sessionId": v["sessionId"], "revision": float64(v["revision"].(int)), "stepId": v["stepId"], "data": map[string]any{"accepted": true}})
			break
		}
		select {
		case <-g.Changes():
		case <-deadline:
			t.Fatal("license not ready")
		}
	}
	select {
	case <-started:
	case <-deadline:
		t.Fatal("missing install")
	}
	if call("cancel", map[string]any{})["cancelled"] != true {
		t.Fatal("install not cancelled")
	}
	select {
	case <-cancelled:
	case <-deadline:
		t.Fatal("install context stayed live")
	}
	if call("status", map[string]any{}) != nil {
		t.Fatal("stale status")
	}
	if call("start", map[string]any{"domain": "other"})["domain"] != "other" {
		t.Fatal("next integration blocked")
	}
	s.waiter.Store(nil)
	if _, err := g.Auth(t.Context(), binding, "cancel", "owner", map[string]any{"owner": "owner"}); err == nil {
		t.Fatal("stale manager accepted cancellation")
	}
}

func TestRemoteGatewayDaemon(t *testing.T) {
	s := &Server{root: t.TempDir()}
	availabilitytest.Enable(t, s.root)
	s.sessions = authsession.New(s.root, 1, s.coreCall, &s.gate)
	g := remoteGateway{s, s.sessions}
	defer g.manager.Close()
	result, err := g.Search(t.Context(), "xiaomi_home")
	if err != nil {
		t.Fatal(err)
	}
	rows, ok := result["integrations"].([]map[string]string)
	if !ok || len(rows) == 0 || rows[0]["domain"] != "xiaomi_home" || rows[0]["name"] == "" || len(rows[0]) != 2 {
		t.Fatal("unexpected catalog projection")
	}
	binding, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Shutdown joins workers from inside the exclusive gate. Neither diagnostic
	// path nor a command submission may wait for it. Status stays readable.
	s.gate.Lock()
	done := make(chan bool, 1)
	go func() {
		_, e1 := g.Search(t.Context(), "xiaomi_home")
		_, e2 := g.Info(t.Context())
		_, e3 := g.Auth(t.Context(), binding, "start", "owner", map[string]any{"owner": "owner", "domain": "xiaomi_home"})
		v, e4 := g.Auth(t.Context(), binding, "status", "owner", map[string]any{"owner": "owner"})
		done <- e1 != nil && e2 != nil && e3 != nil && e4 == nil && v == nil
	}()
	select {
	case ok := <-done:
		s.gate.Unlock()
		if !ok {
			t.Fatal("gateway gate not respected")
		}
	case <-time.After(3 * time.Second):
		s.gate.Unlock()
		t.Fatal("worker blocked shutdown")
	}
	s.sessions = nil
	if _, err = g.Search(t.Context(), "xiaomi_home"); err == nil {
		t.Fatal("stale callback ran after reset")
	}
}
