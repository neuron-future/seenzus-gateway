package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestBrowserGateAndCredentialSeparation(t *testing.T) {
	root := t.TempDir()
	const listen = "127.0.0.1:9792"
	const base = "http://" + listen
	if e := config.Init(root, config.Settings{Listen: listen, EnginePort: 2, BrokerPort: 3}); e != nil {
		t.Fatal(e)
	}
	s := &Server{root: root, listen: listen, agents: access.New(root)}
	var creds config.Auth
	if e := config.ReadPrivate(root, "daemon.json", &creds); e != nil {
		t.Fatal(e)
	}
	proofs := map[string]string{}
	call := func(path, body, origin string, cookie *http.Cookie, web bool, host string, override ...string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", base+path, strings.NewReader(body))
		if host != "" {
			r.Host = host
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		r.Header.Set("Content-Type", "application/json")
		if web {
			r.Header.Set("X-seenzus-gateway-Web", "1")
		}
		if cookie != nil {
			r.AddCookie(cookie)
			proof := proofs[cookie.Value]
			if len(override) > 0 {
				proof = override[0]
			}
			if proof != "" {
				r.Header.Set("X-seenzus-gateway-Session-Proof", proof)
			}
		} else if len(override) > 0 {
			r.Header.Set("X-seenzus-gateway-Session-Proof", override[0])
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	login := func(token string) *http.Cookie {
		w := call("/api/web/login", `{"token":"`+token+`"}`, base, nil, true, "")
		if w.Code != 200 {
			t.Fatal("login", w.Code)
		}
		ck := w.Result().Cookies()[0]
		var reply struct {
			Data struct {
				Proof string
				Until time.Time `json:"proof_expires_at"`
			}
		}
		if json.Unmarshal(w.Body.Bytes(), &reply) != nil || len(reply.Data.Proof) != 64 || reply.Data.Proof == ck.Value || reply.Data.Proof == token || !reply.Data.Until.After(time.Now()) || time.Until(reply.Data.Until) > browserLifetime {
			t.Fatal("separate, short-lived session proof required")
		}
		proofs[ck.Value] = reply.Data.Proof
		if !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode || ck.Value == token || ck.MaxAge != int(browserLifetime.Seconds()) {
			t.Fatal("cookie policy")
		}
		return ck
	}
	admin, reader := login(creds.Admin), login(creds.Read)
	for _, check := range []struct {
		cookie *http.Cookie
		origin string
		web    bool
		want   int
	}{
		{nil, base, true, 401}, {reader, base, true, 403}, {admin, "http://localhost:9793", true, 403}, {admin, base, false, 403},
	} {
		if got := call("/api/web/session", `{"action":"pairing_callback","session_id":"fixture","code":"fixture","state":"fixture"}`, check.origin, check.cookie, check.web, ""); got.Code != check.want {
			t.Fatalf("pairing callback gate returned %d, want %d", got.Code, check.want)
		}
	}
	for _, test := range []struct {
		cookie              *http.Cookie
		proof, origin, host string
		want                int
	}{
		{admin, "", base, "", 401}, {nil, proofs[admin.Value], base, "", 401},
		{admin, proofs[reader.Value], base, "", 401},
		{admin, proofs[admin.Value], "http://localhost:9792", "localhost:9792", 401},
		{admin, "", "http://127.0.0.1:9793", "", 403},
		{admin, proofs[admin.Value], base, "", 200},
	} {
		if w := call("/api/web/me", "{}", test.origin, test.cookie, true, test.host, test.proof); w.Code != test.want {
			t.Fatalf("browser proof gate returned %d, want %d", w.Code, test.want)
		}
	}
	for _, test := range []struct {
		origin, host string
		cookie       *http.Cookie
		web          bool
		want         int
	}{
		{base, "", nil, true, 401}, {base, "", admin, false, 403}, {"", "", admin, true, 403}, {"http://other.invalid", "", admin, true, 403},
		{"http://other.invalid", "other.invalid", admin, true, 403}, {base, "", reader, true, 403},
	} {
		if w := call("/api/web/tokens", `{"action":"list"}`, test.origin, test.cookie, test.web, test.host); w.Code != test.want {
			t.Fatal("gate", w.Code, test.want)
		}
	}
	w := call("/api/web/tokens", `{"action":"issue","name":"reader","scope":"read_only"}`, base, admin, true, "")
	var issued struct{ Data struct{ Token, ID string } }
	if json.Unmarshal(w.Body.Bytes(), &issued) != nil || issued.Data.Token == "" {
		t.Fatal("issuance")
	}
	w = call("/api/web/login", `{"token":"`+issued.Data.Token+`"}`, base, nil, true, "")
	if w.Code != 401 {
		t.Fatal("agent opened operator session")
	}
	w = call("/api/web/command", `{"group":"backup","action":"create","args":{}}`, base, reader, true, "")
	if w.Code != 403 {
		t.Fatal("read-only cookie may write")
	}
	w = call("/api/web/logout", "{}", base, admin, true, "")
	if w.Code != 200 {
		t.Fatal("logout")
	}
	w = call("/api/web/me", "{}", base, admin, true, "")
	if w.Code != 401 {
		t.Fatal("reused logged out cookie")
	}
	if w := call("/api/web/me", "{}", base, reader, true, ""); w.Code != 200 {
		t.Fatal("independent session invalidated by logout")
	}
	id := fingerprint(reader.Value)
	expired := s.browsers.sessions[id]
	expired.until = time.Now().Add(-time.Second)
	s.browsers.sessions[id] = expired
	if w := call("/api/web/me", "{}", base, reader, true, ""); w.Code != 401 {
		t.Fatal("expired proof accepted")
	}
}
