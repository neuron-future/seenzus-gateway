package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const localOrigin = "http://127.0.0.1:9792"

func entryFixture(t *testing.T) (*Server, config.Auth) {
	t.Helper()
	root := t.TempDir()
	if e := config.Init(root, config.Settings{Listen: "127.0.0.1:9792", EnginePort: 2, BrokerPort: 3}); e != nil {
		t.Fatal(e)
	}
	var a config.Auth
	if e := config.ReadPrivate(root, "daemon.json", &a); e != nil {
		t.Fatal(e)
	}
	return &Server{root: root, listen: "127.0.0.1:9792", agents: access.New(root)}, a
}
func entryReq(base, path string, body any, web bool) *http.Request {
	b, _ := json.Marshal(body)
	r := httptest.NewRequest("POST", base+path, bytes.NewReader(b))
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = "127.0.0.1:35891"
	r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9792}))
	if web {
		r.Header.Set("Origin", base)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set("Sec-Fetch-Dest", "empty")
		r.Header.Set("Sec-Fetch-Mode", "cors")
		r.Header.Set("X-seenzus-gateway-Web", "1")
	}
	return r
}
func entryResponse(s *Server, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}
func entryData(t *testing.T, r *httptest.ResponseRecorder) map[string]string {
	t.Helper()
	var wire struct{ Data map[string]string }
	if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &wire) != nil {
		t.Fatalf("unexpected HTTP %d", r.Code)
	}
	return wire.Data
}
func TestBootstrapLocalOriginAndSocketBoundaries(t *testing.T) {
	s, a := entryFixture(t)
	for _, test := range []struct {
		name   string
		change func(*http.Request)
	}{
		{"cross-origin", func(r *http.Request) { r.Header.Set("Origin", "https://example.invalid") }},
		{"empty-origin", func(r *http.Request) { r.Header.Del("Origin") }},
		{"multiple-origin", func(r *http.Request) { r.Header.Add("Origin", "https://example.invalid") }},
		{"related-site", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") }},
		{"cross-site", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }},
		{"frame", func(r *http.Request) { r.Header.Set("Sec-Fetch-Dest", "iframe") }},
		{"navigation", func(r *http.Request) { r.Header.Set("Sec-Fetch-Mode", "navigate") }},
		{"no-web-header", func(r *http.Request) { r.Header.Del("X-seenzus-gateway-Web") }},
		{"remote-peer", func(r *http.Request) { r.RemoteAddr = "192.0.2.10:5000" }},
		{"foreign-local-end", func(r *http.Request) {
			*r = *r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 9792}))
		}},
		{"other-port", func(r *http.Request) {
			*r = *r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9793}))
		}},
		{"other-loopback-alias", func(r *http.Request) { r.Host = "127.0.0.2:9792"; r.Header.Set("Origin", "http://"+r.Host) }},
		{"rebound-domain", func(r *http.Request) { r.Host = "owned.example:9792"; r.Header.Set("Origin", "http://"+r.Host) }},
		{"forwarded", func(r *http.Request) { r.Header.Set("Forwarded", "for=127.0.0.1") }},
		{"forwarded-empty", func(r *http.Request) { r.Header.Set("X-Forwarded-Host", "") }},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := entryReq(localOrigin, "/api/web/local-bootstrap", map[string]any{}, true)
			test.change(r)
			w := entryResponse(s, r)
			if w.Code != 403 || len(w.Result().Cookies()) != 0 {
				t.Fatalf("expected rejection, got %d", w.Code)
			}
		})
	}
	for _, tc := range []struct{ listen, public string }{{"0.0.0.0:9792", ""}, {"127.0.0.1:9792", "https://remote.example"}} {
		s.listen = tc.listen
		s.publicURL = tc.public
		if w := entryResponse(s, entryReq(localOrigin, "/api/web/local-bootstrap", map[string]string{}, true)); w.Code != 403 {
			t.Fatal("public listener accepted bootstrap")
		}
	}
	s.listen = "127.0.0.1:9792"
	s.publicURL = ""
	for _, base := range []string{localOrigin, "http://localhost:9792"} {
		r := entryReq(base, "/api/web/local-bootstrap", map[string]any{}, true)
		w := entryResponse(s, r)
		v := entryData(t, w)
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode || v["scope"] != "admin" || !ticketShape.MatchString(v["proof"]) || v["proof"] == cookies[0].Value || strings.Contains(w.Body.String(), a.Admin) {
			t.Fatal("wrong local session")
		}
		me := entryReq(base, "/api/web/me", map[string]any{}, true)
		me.AddCookie(cookies[0])
		if entryResponse(s, me).Code != 401 {
			t.Fatal("cookie alone accepted")
		}
		me.Header.Set("X-seenzus-gateway-Session-Proof", v["proof"])
		me.Body = entryReq(base, "/api/web/me", map[string]any{}, true).Body
		if entryResponse(s, me).Code != 200 {
			t.Fatal("new proof failed")
		}
	}
	frame := httptest.NewRequest("GET", localOrigin+"/", nil)
	frame.Header.Set("Sec-Fetch-Dest", "iframe")
	res := entryResponse(s, frame)
	if res.Code != 403 || res.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatal("frame containment missing")
	}
}
func TestBootstrapOverRealLoopbackHTTP(t *testing.T) {
	s, _ := entryFixture(t)
	srv := httptest.NewUnstartedServer(s)
	s.listen = srv.Listener.Addr().String()
	srv.Start()
	defer srv.Close()
	r := entryReq(srv.URL, "/api/web/local-bootstrap", map[string]any{}, true)
	r.RequestURI = ""
	res, e := srv.Client().Do(r)
	if e != nil {
		t.Fatal(e)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || len(res.Cookies()) != 1 {
		t.Fatal("actual dual-loopback HTTP connection failed")
	}
}
func TestBrowserLinkSingleUseAndScope(t *testing.T) {
	s, a := entryFixture(t)
	const remote = "https://gateway.example"
	s.publicURL = remote
	issue := func(token string, ro bool) (string, *httptest.ResponseRecorder) {
		r := entryReq(remote, "/v1/ui", map[string]any{}, false)
		r.Header.Set("Authorization", "Bearer "+token)
		if ro {
			r.Header.Set("X-seenzus-gateway-Read-Only", "1")
		}
		w := entryResponse(s, r)
		if w.Code != 200 {
			return "", w
		}
		u, e := url.Parse(entryData(t, w)["url"])
		if e != nil || u.Scheme+"://"+u.Host != remote || u.RawQuery != "" || u.Path != "/" {
			t.Fatal("invalid ticket location")
		}
		v := strings.TrimPrefix(u.Fragment, "ticket=")
		if !ticketShape.MatchString(v) || v == a.Admin || v == a.Read {
			t.Fatal("invalid ticket entropy")
		}
		return v, w
	}
	exchange := func(base, key string) *httptest.ResponseRecorder {
		return entryResponse(s, entryReq(base, "/api/web/ticket-login", map[string]string{"ticket": key}, true))
	}
	if _, w := issue("invalid", false); w.Code != 401 {
		t.Fatal("unauthenticated ticket issued")
	}
	tkn, raw, e := s.agents.Issue("test", "admin", nil)
	if e != nil || tkn.ID == "" {
		t.Fatal(e)
	}
	if _, w := issue(raw, false); w.Code != 401 {
		t.Fatal("agent privilege expansion")
	}
	for _, tc := range []struct {
		token string
		ro    bool
		scope string
	}{{a.Admin, false, "admin"}, {a.Admin, true, "read_only"}, {a.Read, false, "read_only"}} {
		key, w := issue(tc.token, tc.ro)
		if w.Code != 200 {
			t.Fatal("operator denied")
		}
		if exchange(localOrigin, key).Code != 401 {
			t.Fatal("cross-origin redemption")
		}
		w = exchange(remote, key)
		v := entryData(t, w)
		if v["scope"] != tc.scope || len(w.Result().Cookies()) != 1 || !w.Result().Cookies()[0].Secure || strings.Contains(w.Body.String(), key) {
			t.Fatal("scope or redaction failure")
		}
		if exchange(remote, key).Code != 401 {
			t.Fatal("ticket replay")
		}
	}
	key, _ := issue(a.Admin, false)
	id := fingerprint(key)
	s.browsers.mu.Lock()
	v := s.browsers.tickets[id]
	v.expires = time.Now().Add(-time.Second)
	s.browsers.tickets[id] = v
	s.browsers.mu.Unlock()
	if exchange(remote, key).Code != 401 {
		t.Fatal("expiry not enforced")
	}
	key, _ = issue(a.Admin, false)
	var wg sync.WaitGroup
	codes := make(chan int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); codes <- exchange(remote, key).Code }()
	}
	wg.Wait()
	close(codes)
	success := 0
	for n := range codes {
		if n == 200 {
			success++
		} else if n != 401 {
			t.Fatal("unexpected status " + strconv.Itoa(n))
		}
	}
	if success != 1 {
		t.Fatal("concurrent multiple redemption")
	}
	key, _ = issue(a.Admin, true)
	a.Admin, _ = config.Random()
	if e := config.WritePrivate(s.root, "daemon.json", a); e != nil {
		t.Fatal(e)
	}
	if exchange(remote, key).Code != 401 {
		t.Fatal("rotated issuer retained a pending ticket")
	}
}
