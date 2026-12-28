package daemon

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/connector/seenzus"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

func TestMQTTDiagnosticsRequireAuthenticatedLocalSocket(t *testing.T) {
	s, auth := entryFixture(t)
	s.pool = pool.New(nil)
	s.connector = seenzus.New(s.root, s.pool)
	if _, err := s.connector.Do(t.Context(), "bind", map[string]any{
		"manual": true, "broker": "mqtt://127.0.0.1:1", "bridge_id": "fixture",
	}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/connector/status", "/v1/status"} {
		for _, kind := range []string{"local", "alias", "header", "readonly", "remoteTLS", "remotePeer", "forwarded", "missingDestination", "noAuth"} {
			t.Run(path+"/"+kind, func(t *testing.T) {
				for _, credential := range []string{auth.Read, auth.Admin} {
					endpoint, host, peer := "http://127.0.0.1:9792", "127.0.0.1", "127.0.0.1:39101"
					if kind == "remoteTLS" {
						endpoint, host = "https://192.0.2.10:9792", "192.0.2.10"
					}
					if kind == "remoteTLS" || kind == "remotePeer" {
						peer = "198.51.100.20:21412"
					}
					s.listen = host + ":9792"
					s.readOnly = kind == "readonly"
					if kind == "alias" {
						endpoint = "http://127.0.0.2:9792"
					}
					r := httptest.NewRequest("GET", endpoint+path, nil)
					r.RemoteAddr = peer
					if kind != "missingDestination" {
						r = r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP(host), Port: 9792}))
					}
					if kind == "header" {
						r.Header.Set("X-seenzus-gateway-Read-Only", "1")
					}
					if kind == "forwarded" {
						r.Header.Set("X-Forwarded-For", "127.0.0.1")
					}
					if kind != "noAuth" {
						r.Header.Set("Authorization", "Bearer "+credential)
					}
					w := httptest.NewRecorder()
					s.ServeHTTP(w, r)
					if kind == "noAuth" {
						if w.Code != http.StatusUnauthorized {
							t.Fatal("anonymous request accepted")
						}
						continue
					}
					if w.Code != http.StatusOK {
						t.Fatal("status failed", w.Code)
					}
					var res struct {
						Data map[string]json.RawMessage `json:"data"`
					}
					if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
						t.Fatal(err)
					}
					if path == "/v1/status" {
						var connector map[string]json.RawMessage
						if err := json.Unmarshal(res.Data["connector"], &connector); err != nil {
							t.Fatal("missing aggregate connector")
						}
						res.Data = connector
					}
					if res.Data["bound"] == nil {
						t.Fatal("ordinary connector status missing")
					}
					if _, found := res.Data["mqtt_diagnostics"]; found != (kind == "local" || kind == "header" || kind == "readonly") {
						t.Fatal("diagnostics visibility mismatch")
					}
					if _, found := res.Data["binding_id"]; found != ((kind == "local" || kind == "alias") && credential == auth.Admin) {
						t.Fatal("binding ID visibility mismatch")
					}
				}
			})
		}
	}
}
