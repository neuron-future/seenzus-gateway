package xiaomi

import (
	"context"
	"html"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSessionBoundLoopbackCallback(t *testing.T) {
	const path = "/api/webhook/synthetic-local-window"
	const state = "local-synthetic-window-state"
	const redirect = "http://" + callbackHost + path
	link := "https://account.xiaomi.com/oauth2/authorize?" + url.Values{"redirect_uri": {redirect}, "response_type": {"code"}, "state": {state}}.Encode()
	const callback = "?code=synthetic&state=" + state
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var forwarded atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || r.URL.Query().Get("state") != state || r.URL.Query().Get("code") != "synthetic" {
			t.Error("engine received unrelated request")
			w.WriteHeader(400)
			return
		}
		forwarded.Add(1)
		_, _ = io.WriteString(w, "private engine response")
	}))
	defer server.Close()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	makeWindow := func() *Window {
		w, e := New(ctx, link, port)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(w.Close)
		w.SetAuthority(func(effect func() error) error { return effect() })
		return w
	}
	if ProgressURL("<a href=\""+html.EscapeString(link)+"\">") != link {
		t.Fatal("provider progress hyperlink missing")
	}
	for _, bad := range []string{strings.Replace(link, "account.xiaomi.com", "localhost", 1), strings.Replace(link, "homeassistant.local", "example.invalid", 1), link + "&state=duplicate"} {
		if _, e := New(ctx, bad, port); e == nil {
			t.Fatal("unrelated authorization request accepted")
		}
	}
	w := makeWindow()
	ln, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	addr := ln.Addr().String()
	release := make(chan struct{})
	aliasDone := make(chan struct{})
	ok := w.startLAN(net.IPv4(127, 0, 0, 1), func() (net.Listener, error) { return ln, nil }, func(ctx context.Context, _ net.IP, _ context.CancelCauseFunc) (<-chan struct{}, bool) {
		go func() { <-ctx.Done(); close(aliasDone) }()
		return release, true
	})
	if !ok {
		t.Fatal("isolated listener failed")
	}
	client := http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: time.Second}
	do := func(host, target string, want int) {
		t.Helper()
		req, e := http.NewRequest("GET", "http://"+addr+target, nil)
		if e != nil {
			t.Fatal(e)
		}
		req.Host = host
		resp, e := client.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer resp.Body.Close()
		b, readErr := io.ReadAll(resp.Body)
		if resp.StatusCode != want || strings.Contains(string(b), "private engine response") {
			t.Fatalf("unexpected response: HTTP %d", resp.StatusCode)
		}
		if want == 200 && (readErr != nil || string(b) != successHTML || resp.Header.Get("Content-Type") != "text/html; charset=utf-8" || resp.Header.Get("Referrer-Policy") != "no-referrer" || resp.Header.Get("Cache-Control") != "no-store" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") || strings.Contains(string(b), state) || strings.Contains(string(b), path) || strings.Contains(string(b), "synthetic") || strings.Contains(string(b), "<script")) {
			t.Fatal("browser acknowledgement was incomplete, unsafe, or reflected callback input")
		}
	}
	do(callbackHost, "/", 404)
	do(callbackHost, "/api/webhook/another"+callback, 404)
	do("other.invalid", path+callback, 404)
	do(callbackHost, path+"?code=synthetic&state=foreign", 400)
	if forwarded.Load() != 0 {
		t.Fatal("unrelated callback reached engine")
	}
	do(callbackHost, path+callback, 200)
	if w.Paste(ctx, callback) == nil || forwarded.Load() != 1 {
		t.Fatal("callback consumption was not exclusive")
	}
	close(release)
	select {
	case <-aliasDone:
	case <-time.After(time.Second):
		t.Fatal("registration did not end on collision")
	}
	waitClosed := func(addr string) {
		t.Helper()
		until := time.Now().Add(time.Second)
		for time.Now().Before(until) {
			c, e := net.DialTimeout("tcp4", addr, 50*time.Millisecond)
			if e != nil {
				return
			}
			c.Close()
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("listener remains active")
	}
	waitClosed(addr)

	paste := makeWindow()
	collided, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	if paste.startLAN(net.IPv4(127, 0, 0, 1), func() (net.Listener, error) { return collided, nil }, func(context.Context, net.IP, context.CancelCauseFunc) (<-chan struct{}, bool) { return nil, false }) {
		t.Fatal("colliding name accepted")
	}
	waitClosed(collided.Addr().String())
	for _, bad := range []string{strings.Replace(redirect, "homeassistant.local", "127.0.0.1", 1) + callback, redirect + callback + "&next=http://elsewhere", redirect + callback + "&code=repeated", redirect + callback + "#fragment", "code=synthetic", "?state=another&code=synthetic", callback + "&code=x", callback + "&extra=x", callback + "#fragment", "https://elsewhere.invalid/" + callback} {
		if paste.Paste(ctx, bad) == nil {
			t.Fatal("invalid paste accepted")
		}
	}
	if paste.Paste(ctx, redirect+callback) != nil || forwarded.Load() != 2 {
		t.Fatal("fallback did not deliver exact callback")
	}
	select {
	case <-paste.Delivered():
	default:
		t.Fatal("successful paste did not signal delivery")
	}
	paste.Close()
	for _, input := range []string{callback, strings.TrimPrefix(callback, "?")} {
		parameterPaste := makeWindow()
		if err := parameterPaste.Paste(ctx, input); err != nil || parameterPaste.Paste(ctx, input) == nil {
			t.Fatal("parameter-only paste did not consume the bound window exactly once")
		}
	}
	fresh := makeWindow()
	live, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	if !fresh.startLAN(net.IPv4(127, 0, 0, 1), func() (net.Listener, error) { return live, nil }, func(ctx context.Context, _ net.IP, _ context.CancelCauseFunc) (<-chan struct{}, bool) {
		return ctx.Done(), true
	}) {
		t.Fatal("could not start temporary listener")
	}
	fresh.Close()
	waitClosed(live.Addr().String())
	if fresh.Paste(ctx, redirect+callback) == nil {
		t.Fatal("closed session accepted request")
	}
}
