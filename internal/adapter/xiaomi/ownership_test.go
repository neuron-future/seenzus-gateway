package xiaomi

import (
	"context"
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

func TestLocalAssignmentAndProxyClassification(t *testing.T) {
	ip := net.ParseIP("192.168.1.123")
	testcases := []struct{ text, want string }{
		{"\ufeff127.0.0.1 homeassistant.local # managed by seenzus-gateway\r\n", "127.0.0.1"},
		{"127.0.0.1\tHOMEASSISTANT.LOCAL. # private", "127.0.0.1"},
		{"192.168.1.123 homeassistant.local", "192.168.1.123"},
		{"198.18.0.44 homeassistant.local", ""},
		{"#127.0.0.1 homeassistant.local", ""},
		{"127.0.0.1 homeassistant.local.other", ""},
		{"127.0.0.1 homeassistant.local\n192.168.1.20 homeassistant.local", ""},
		{"192.168.1.123 homeassistant.local\n::1 homeassistant.local", ""},
	}
	for _, tc := range testcases {
		got := hostAssignment(strings.NewReader(tc.text), ip)
		if (tc.want == "" && got != nil) || (tc.want != "" && !got.Equal(net.ParseIP(tc.want))) {
			t.Fatal("incorrect explicit local assignment")
		}
	}
	fake := []net.IPAddr{{IP: net.ParseIP("198.19.1.88")}}
	if matchesOwnAddresses(fake, ip) || foreignRoute(fake, ip) {
		t.Fatal("a proxy address established ownership or an actual remote conflict")
	}
	if !foreignRoute(append(fake, net.IPAddr{IP: net.ParseIP("192.168.1.222")}), ip) || !foreignRoute([]net.IPAddr{{IP: net.ParseIP("fe80::1")}}, ip) {
		t.Fatal("real conflicting owner ignored")
	}
	var probes atomic.Int32
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	done, ok := watchAssignment(ctx, ip, func(context.Context, net.IP) bool { return probes.Add(1) == 1 })
	if !ok {
		t.Fatal("verified owner rejected")
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("did not stop on loss of ownership")
	}
}

func TestExplicitLoopbackCallbackWithRealHTTP(t *testing.T) {
	t.Setenv("SEENZUS_GATEWAY_XIAOMI_CALLBACK_BIND", "loopback")
	const path = "/api/webhook/local-flow"
	const state = "synthetic-flow-state-for-receipt"
	var hits atomic.Int32
	engine := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || r.URL.Query().Get("state") != state || r.URL.Query().Get("code") != "local-only" {
			t.Error("unexpected engine request")
			rw.WriteHeader(400)
			return
		}
		hits.Add(1)
		rw.WriteHeader(204)
	}))
	defer engine.Close()
	target := "https://account.xiaomi.com/oauth2/authorize?" + url.Values{"state": {state}, "response_type": {"code"}, "redirect_uri": {"http://" + callbackHost + path}}.Encode()
	window, err := New(t.Context(), target, engine.Listener.Addr().(*net.TCPAddr).Port)
	if err != nil {
		t.Fatal(err)
	}
	defer window.Close()
	window.SetAuthority(func(effect func() error) error { return effect() })
	window.address = func() net.IP { t.Fatal("loopback mode examined a LAN interface"); return nil }
	window.publish = func(context.Context, net.IP, context.CancelCauseFunc) (<-chan struct{}, bool) {
		t.Fatal("loopback mode attempted name registration")
		return nil, false
	}
	if !window.StartLAN() {
		t.Fatal("isolated loopback port unavailable")
	}
	req, err := http.NewRequest("GET", "http://127.0.0.1:8123"+path+"?code=local-only&state="+state, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = callbackHost
	client := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: time.Second}
	response, err := client.Do(req)
	if err != nil {
		t.Fatal("no loopback response")
	}
	page, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != 200 || string(page) != successHTML || hits.Load() != 1 {
		t.Fatal("callback did not render the complete static receipt")
	}
	select {
	case <-window.Delivered():
	case <-time.After(time.Second):
		t.Fatal("no completion notification")
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		ln, e := net.Listen("tcp4", "127.0.0.1:8123")
		if e == nil {
			ln.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("callback kept listening after receipt")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
