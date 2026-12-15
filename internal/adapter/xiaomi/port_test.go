package xiaomi

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

// Both interfaces are loopback aliases so the test exercises the same
// address-specific 8123 bindings without sending packets onto a LAN.
func TestStartLANWithDefaultEnginePort(t *testing.T) {
	t.Setenv("SEENZUS_GATEWAY_XIAOMI_CALLBACK_BIND", "auto")
	const path = "/api/webhook/synthetic-port-scope"
	const state = "synthetic-address-scope"
	const redirect = "http://" + callbackHost + path
	engine, err := net.Listen("tcp4", "127.0.0.1:8123")
	if err != nil {
		t.Fatalf("test requires isolated default engine socket: %v", err)
	}
	var arrived, registrations atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || r.URL.Query().Get("state") != state || r.URL.Query().Get("code") != "fixture" {
			t.Error("wrong engine callback")
			w.WriteHeader(400)
			return
		}
		arrived.Add(1)
		w.WriteHeader(204)
	})}
	go srv.Serve(engine)
	defer srv.Close()
	makeWindow := func() *Window {
		raw := "https://account.xiaomi.com/oauth2/authorize?" + url.Values{"response_type": {"code"}, "redirect_uri": {redirect}, "state": {state}}.Encode()
		w, e := New(t.Context(), raw, 8123)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(w.Close)
		w.SetAuthority(func(effect func() error) error { return effect() })
		w.conflict = func(context.Context) bool { return false }
		w.address = func() net.IP { return net.IPv4(127, 0, 0, 2) }
		w.publish = func(ctx context.Context, ip net.IP, _ context.CancelCauseFunc) (<-chan struct{}, bool) {
			if !ip.Equal(net.IPv4(127, 0, 0, 2)) {
				t.Fatal("wrong published address")
			}
			registrations.Add(1)
			return ctx.Done(), true
		}
		return w
	}
	window := makeWindow()
	if !window.StartLAN() {
		t.Fatal("loopback-only engine blocked distinct relay address")
	}
	second := makeWindow()
	if second.StartLAN() || registrations.Load() != 1 {
		t.Fatal("advertised an occupied relay address")
	}
	client := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: time.Second}
	req, _ := http.NewRequest("GET", "http://127.0.0.2:8123"+path+"?code=fixture&state="+state, nil)
	req.Host = callbackHost
	res, e := client.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || arrived.Load() != 1 {
		t.Fatal("relay did not reach default engine listener")
	}
	if got := second.CallbackStatus(); got != (CallbackStatus{"manual", "port_busy"}) {
		t.Fatalf("occupied socket: %#v", got)
	}
	if second.Paste(t.Context(), redirect+"?code=fixture&state="+state) != nil || arrived.Load() != 2 {
		t.Fatal("occupied relay broke paste fallback")
	}
	window.Close()
	until := time.Now().Add(2 * time.Second)
	for {
		l, e := net.Listen("tcp4", "127.0.0.2:8123")
		if e == nil {
			l.Close()
			break
		}
		if time.Now().After(until) {
			t.Fatal("adapter retained address")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
