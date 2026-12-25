package daemon

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func TestBrokerPageBoundary(t *testing.T) {
	s, _ := entryFixture(t)
	s.client = engine.New(s.root, "", 2, 1883)
	login := entryResponse(s, entryReq(localOrigin, "/api/web/local-bootstrap", map[string]any{}, true))
	proof := entryData(t, login)["proof"]
	cookie := login.Result().Cookies()[0]
	for _, tc := range []struct {
		name   string
		change func(*http.Request)
		status int
	}{
		{"duplicate field", func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader(`{"action":"apply","action":"view"}`)) }, 400},
		{"forwarded", func(r *http.Request) { r.Header.Set("Forwarded", "for=proxy") }, 403},
		{"no proof", func(r *http.Request) { r.Header.Del("X-seenzus-gateway-Session-Proof") }, 401},
		{"remote", func(r *http.Request) { r.RemoteAddr = "192.0.2.20:1200" }, 403},
		{"read only", func(r *http.Request) { r.Header.Set("X-seenzus-gateway-Read-Only", "1") }, 403},
		{"foreign origin", func(r *http.Request) { r.Header.Set("Origin", "https://example.invalid") }, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := entryReq(localOrigin, "/api/web/broker", map[string]any{"action": "view"}, true)
			r.AddCookie(cookie)
			r.Header.Set("X-seenzus-gateway-Session-Proof", proof)
			tc.change(r)
			if got := entryResponse(s, r).Code; got != tc.status {
				t.Fatalf("got %d want %d", got, tc.status)
			}
		})
	}

	// Check a genuine read-only session too. A missing read-only header
	// must never promote the session to administrator.
	s.readOnly = true
	read := entryResponse(s, entryReq(localOrigin, "/api/web/local-bootstrap", map[string]any{}, true))
	readProof := entryData(t, read)["proof"]
	s.readOnly = false
	r := entryReq(localOrigin, "/api/web/broker", map[string]any{"action": "view"}, true)
	r.AddCookie(read.Result().Cookies()[0])
	r.Header.Set("X-seenzus-gateway-Session-Proof", readProof)
	if response := entryResponse(s, r); response.Code != 403 {
		t.Fatal("read-only session admitted", response.Code)
	}
}
