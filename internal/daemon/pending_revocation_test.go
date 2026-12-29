package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/connector/seenzus"
)

func TestConfiguredEntryDisablesBootstrap(t *testing.T) {
	const private = "http://192.168.1.20:9792"
	for _, origin := range []string{private, localOrigin, "https://remote.example", ""} {
		t.Run("entry-"+origin, func(t *testing.T) {
			t.Setenv("SEENZUS_GATEWAY_PUBLIC_URL", origin)
			s, _ := entryFixture(t)
			if err := s.configurePublicURL(); err != nil {
				t.Fatal(err)
			}
			if origin == private && (s.callbackURL != private || s.publicURL != "") {
				t.Fatal("private callback not split")
			}
			// A local reverse proxy has rewritten Host and omitted all forwarding headers.
			w := entryResponse(s, entryReq(localOrigin, "/api/web/local-bootstrap", map[string]any{}, true))
			if origin == "" {
				if entryData(t, w)["scope"] != "admin" || len(w.Result().Cookies()) != 1 {
					t.Fatal("local bootstrap failed")
				}
			} else if w.Code != 403 || len(w.Result().Cookies()) != 0 || strings.Contains(w.Body.String(), "proof") {
				t.Fatalf("configured gateway issued bootstrap HTTP %d", w.Code)
			}
		})
	}
}

func TestPendingAgentRevocation(t *testing.T) {
	for _, mode := range []string{"online", "restart", "between-attempts", "in-flight-success"} {
		t.Run(mode, func(t *testing.T) {
			s, _ := entryFixture(t)
			if err := s.reset(); err != nil {
				t.Fatal(err)
			}
			defer s.sessions.Close()
			agent, secret, err := s.agents.Issue("pairing", access.Admin, nil)
			if err != nil {
				t.Fatal(err)
			}
			revoke := func() {
				if e := s.agents.Revoke(agent.ID); e != nil {
					t.Error(e)
				}
			}
			ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			var commits, cancels atomic.Int32
			var recovered atomic.Bool
			const proof = "synthetic-deferred-commit-proof-123456"
			const file = "seenzus-binding.json"
			var state string
			transport := http.DefaultTransport
			defer func() { http.DefaultTransport = transport }()
			http.DefaultTransport = pairTransport(func(r *http.Request) (*http.Response, error) {
				var req map[string]any
				if r.URL.Host != "app.seenzus.cn" || r.Method != "POST" || json.NewDecoder(r.Body).Decode(&req) != nil {
					t.Error("unexpected request")
					return nil, io.ErrUnexpectedEOF
				}
				status := 200
				reply := map[string]any{"ok": true, "sessionId": "wps_fixture"}
				switch strings.TrimPrefix(r.URL.Path, "/api/seenzus/integrations/ha/web-pairing/") {
				case "session":
					state, _ = req["state"].(string)
					reply["environment"], reply["protocolVersion"] = "cn", 2
					reply["pairingPageUrl"] = "https://app.seenzus.cn/pair?state=" + state
				case "callback/exchange":
					reply["catalogRemoval"] = map[string]any{"version": 1, "bridgeId": "fixture", "proof": strings.Repeat("A", 43)}
					reply["mqtt"] = map[string]any{"bridgeId": "fixture", "host": "127.0.0.1", "port": ln.Addr().(*net.TCPAddr).Port, "scheme": "mqtt", "username": "fixture", "password": "synthetic-password"}
					reply["commit"] = map[string]any{"token": proof, "expiresAt": time.Now().Add(time.Hour)}
				case "callback/commit":
					n := commits.Add(1)
					if n == 1 && (mode == "in-flight-success" || mode == "between-attempts") {
						revoke()
					}
					if recovered.Load() || mode == "in-flight-success" {
						reply["state"] = "committed"
					} else {
						status = 503
						reply = map[string]any{"ok": false, "retryable": true}
					}
				case "callback/cancel":
					if req["commitToken"] != proof || req["sessionId"] != "wps_fixture" || len(req) != 2 {
						t.Error("wrong cancellation proof")
					}
					cancels.Add(1)
				default:
					t.Error("unexpected path")
				}
				raw, _ := json.Marshal(reply)
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
			})
			run := func(c *seenzus.Connector) func() {
				worker, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() { defer close(done); c.Run(worker) }()
				return func() { cancel(); <-done }
			}
			c := s.connector
			stop := run(c)
			defer func() { stop() }()
			ctx := s.pairingContext(t.Context(), principal{"agent/" + agent.ID, access.Admin}, "mcp", localOrigin)
			for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				_, err = c.Do(ctx, "bind", map[string]any{"mode": "relay", "environment": "cn", "callback_scope": "local"})
				if err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal(err)
				}
			}
			r := httptest.NewRequest("GET", seenzus.CallbackPath+"?environment=cn&session_id=wps_fixture&app=1&code=stub-code&state="+url.QueryEscape(state), nil)
			r.Host = s.listen
			w := entryResponse(s, r)
			want := int32(1)
			if mode == "online" || mode == "restart" {
				want = 3
				var b map[string]any
				if w.Code != 202 || commits.Load() != want || config.ReadPrivate(s.root, file, &b) != nil || b["Pending"] == nil || b["PairOwner"] != "mcp/agent/"+agent.ID {
					t.Fatalf("expected durable pending, HTTP %d, commits %d", w.Code, commits.Load())
				}
				if b["Pending"].(map[string]any)["Owner"] != b["PairOwner"] {
					t.Fatal("missing deferred issuer")
				}
				raw, _ := json.Marshal(b)
				if strings.Contains(string(raw), secret) || strings.Contains(w.Body.String(), proof) {
					t.Fatal("credential disclosed")
				}
				if mode == "restart" {
					stop()
					// Simulate a previous build with owner metadata only on the binding.
					delete(b["Pending"].(map[string]any), "Owner")
					if err := config.WritePrivate(s.root, file, b); err != nil {
						t.Fatal(err)
					}
				}
				revoke()
				recovered.Store(true)
				if mode == "restart" {
					restarted := &Server{root: s.root, listen: s.listen}
					if err := restarted.reset(); err != nil {
						t.Fatal(err)
					}
					defer restarted.sessions.Close()
					c = restarted.connector
					stop = run(c)
				}
				for deadline := time.Now().Add(6 * time.Second); cancels.Load() == 0 && commits.Load() == want && time.Now().Before(deadline); {
					time.Sleep(10 * time.Millisecond)
				}
			} else if w.Code == 200 || w.Code == 202 {
				t.Errorf("revoked callback HTTP %d", w.Code)
			}
			if commits.Load() != want || cancels.Load() != 1 {
				t.Errorf("commit=%d want %d, cancel=%d want 1", commits.Load(), want, cancels.Load())
			}
			var saved seenzus.Binding
			settings, e := config.Load(s.root)
			if e != nil || len(settings.Connectors) != 0 || config.ReadPrivate(s.root, file, &saved) != nil || saved.Pending != nil || saved.Broker != "" || saved.Password != "" || saved.PairOwner != "" {
				t.Error("candidate or index retained")
			}
			poll, e := c.Do(t.Context(), "bind", map[string]any{"mode": "relay", "operation": "poll"})
			if e != nil || poll.(map[string]any)["status"] != "idle" {
				t.Error("connector not idle")
			}
			if err := ln.SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			if conn, e := ln.AcceptTCP(); e == nil {
				conn.Close()
				t.Fatal("MQTT started after revocation")
			} else if !e.(net.Error).Timeout() {
				t.Fatal(e)
			}
		})
	}
}
