package daemon

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/connector/seenzus"
)

const siteA = "https://192.168.1.101:9792"
const siteB = "https://192.168.1.102:9792"
const siteC = "https://192.168.1.101:9793"

func TestOwnerLocalRecoveryAndUnbind(t *testing.T) {
	s, _ := entryFixture(t)
	if s.lanListener() != nil || s.dashboardInfo()["lan"] != "disabled" {
		t.Fatal("default exposure")
	}
	path := filepath.Join(s.root, "web-lan.json")
	for _, tc := range []struct{ policy, want string }{
		{`{"listen":"192.168.1.101:9792","extra":true}`, "invalid_settings"},
		{`{"listen":"192.168.1.101:9792","key":"missing"}`, "invalid_settings"},
	} {
		if os.WriteFile(path, []byte(tc.policy), 0600) != nil || s.lanListener() != nil || s.dashboardInfo()["lan"] != tc.want {
			t.Fatal("invalid policy")
		}
	}
	// This connector never starts a publisher. Force local retirement of a
	// synthetic legacy binding without any external request.
	broker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close()
	conn := seenzus.New(s.root, nil)
	if _, err := conn.Do(t.Context(), "bind", map[string]any{
		"manual": true, "broker": "mqtt://" + broker.Addr().String(), "bridge_id": "fixture", "topic_root": "fixture",
	}); err != nil {
		t.Fatal(err)
	}
	code, err := config.IssueOwnerCode(s.root)
	if err != nil {
		t.Fatal(err)
	}
	body := ownerInput{Username: "Case.Name_3-1", Password: "isolated local password", Code: code}
	setup := func() *http.Request { return entryReq(localOrigin, "/api/web/owner-setup", body, true) }
	viaProxy := setup()
	viaProxy.Header.Set("Via", "fixture")
	if entryResponse(s, viaProxy).Code != 403 {
		t.Fatal("proxy not accepted for local approval")
	}
	s.readOnly = true
	if entryResponse(s, setup()).Code != 403 {
		t.Fatal("read-only setup")
	}
	s.readOnly = false
	if entryResponse(s, setup()).Code != 200 {
		t.Fatal("loopback setup")
	}
	if state := entryResponse(s, entryReq(localOrigin, "/api/web/owner-state", map[string]any{}, true)); state.Code != 200 || strings.Contains(state.Body.String(), body.Username) {
		t.Fatal("unexpected owner state or username disclosure")
	}
	if _, err = conn.Do(t.Context(), "unbind", map[string]any{"yes": true, "force": true}); err != nil {
		t.Fatal(err)
	}
	body.Code = ""
	if entryResponse(s, entryReq(localOrigin, "/api/web/owner-login", body, true)).Code != 200 {
		t.Fatal("lost local sign-in after unbind")
	}
}

func lanRequest(s *Server, p string, body any, edit func(*http.Request)) *httptest.ResponseRecorder {
	r := entryReq(s.lanOrigin, "/api/web/"+p, body, true)
	r.RemoteAddr = "192.168.1.10:32000"
	r.TLS.ServerName = "" // IP-literal TLS clients omit SNI.
	if edit != nil {
		edit(r)
	}
	w := httptest.NewRecorder()
	s.serveLAN(w, r)
	return w
}

func TestOwnerLANBoundaries(t *testing.T) {
	s, _ := entryFixture(t)
	s.lanOrigin = siteA
	for _, edit := range []func(*http.Request){
		func(r *http.Request) { r.Host = "other.invalid:9792" },
		func(r *http.Request) { r.Host = "192.168.1.101:9793" },
		func(r *http.Request) { r.Header.Set("Origin", siteB) },
		func(r *http.Request) { r.Header.Set("Origin", siteC) },
		func(r *http.Request) { r.Header.Add("Origin", siteA) },
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.TLS = nil },
		func(r *http.Request) { r.TLS.ServerName = "other.invalid" },
		func(r *http.Request) { r.RemoteAddr = "203.0.113.1:5000" },
	} {
		if got := lanRequest(s, "owner-state", map[string]string{}, edit).Code; got != 403 {
			t.Fatal(got)
		}
	}
	for _, p := range []string{"local-bootstrap", "ticket-login", "login"} {
		if lanRequest(s, p, nil, nil).Code != 404 {
			t.Fatal(p)
		}
	}
	s.instance.Store("a")
	name := s.cookieName(siteA)
	s.instance.Store("b")
	if name == s.cookieName(siteA) || s.cookieName(siteA) == s.cookieName(siteC) {
		t.Fatal("cookie namespaces")
	}
	for i := 0; i < 6; i++ {
		w := lanRequest(s, "owner-setup", ownerInput{Username: "owner", Password: "isolated test passphrase"}, nil)
		if i < 5 && w.Code != 401 || i == 5 && w.Code != 429 {
			t.Fatal(i, w.Code)
		}
	}
	if !s.ownerLimiter.allow("192.168.1.10", time.Now().Add(2*time.Minute)) {
		t.Fatal("cooldown")
	}
}

func TestOwnerLegacyAndOfflineRestart(t *testing.T) {
	s, a := deviceFixture(t, &deviceEngine{states: map[string]string{"sensor.offline": "23"}})
	s.lanOrigin = siteA
	if err := config.Update(s.root, func(c *config.Settings) { c.OwnerSetup = false }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(lanRequest(s, "owner-state", map[string]string{}, nil).Body.String(), "migration") {
		t.Fatal("legacy")
	}
	body := ownerInput{Username: "owner", Password: "isolated test passphrase", Remember: true}
	if lanRequest(s, "owner-setup", body, nil).Code != 401 {
		t.Fatal("unapproved")
	}
	if entryResponse(s, entryReq(localOrigin, "/api/web/login", map[string]string{"token": a.Admin}, true)).Code != 200 {
		t.Fatal("original operator unavailable")
	}
	var err error
	body.Code, err = config.IssueOwnerCode(s.root)
	if err != nil {
		t.Fatal(err)
	}
	invalid := body
	invalid.Code = "invalid"
	if lanRequest(s, "owner-setup", invalid, nil).Code != 401 ||
		entryResponse(s, entryReq(localOrigin, "/api/web/login", map[string]string{"token": a.Admin}, true)).Code != 200 {
		t.Fatal("failed migration blocked old operator")
	}
	w := lanRequest(s, "owner-setup", body, nil)
	proof := entryData(t, w)["proof"]
	cookie := w.Result().Cookies()[0]
	if !cookie.Secure || !cookie.HttpOnly || cookie.Domain != "" || cookie.SameSite != http.SameSiteStrictMode || cookie.MaxAge != 7*86400 {
		t.Fatal("remember")
	}
	if entryResponse(s, entryReq(localOrigin, "/api/web/local-bootstrap", map[string]string{}, true)).Code != 403 {
		t.Fatal("bootstrap after claim")
	}
	use := func(r *http.Request) { r.AddCookie(cookie); r.Header.Set("X-seenzus-gateway-Session-Proof", proof) }
	if lanRequest(s, "me", map[string]string{}, use).Code != 200 {
		t.Fatal("session")
	}
	next := &Server{root: s.root, listen: s.listen, lanOrigin: siteA, pool: s.pool}
	if lanRequest(next, "me", map[string]string{}, use).Code != 401 {
		t.Fatal("restart kept session")
	}
	body.Code = ""
	body.Remember = false
	w = lanRequest(next, "owner-login", body, nil)
	proof = entryData(t, w)["proof"]
	cookie = w.Result().Cookies()[0]
	if cookie.MaxAge != 0 {
		t.Fatal("not remembered")
	}
	w = lanRequest(next, "command", map[string]any{"group": "device", "action": "list", "args": map[string]any{}}, use)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "sensor.offline") || !strings.Contains(w.Body.String(), "23") {
		t.Fatal("offline device read", w.Code)
	}
	if lanRequest(next, "logout", map[string]string{}, use).Code != 200 || lanRequest(next, "me", map[string]string{}, use).Code != 401 {
		t.Fatal("logout")
	}
}
