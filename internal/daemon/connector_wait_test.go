package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/connector/seenzus"
)

// No upstream socket or DNS. The preset API and MQTT endpoint are both isolated.
type pairTransport func(*http.Request) (*http.Response, error)

func (f pairTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMCPConnectorWait(t *testing.T) {
	const listen = "127.0.0.1:9792"
	const origin = "http://" + listen
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: listen, EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	s := &Server{root: root, listen: listen}
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	_, token, err := s.agents.Issue("owner", access.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, other, err := s.agents.Issue("other", access.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport
	defer func() { http.DefaultTransport = transport }()
	state := ""
	http.DefaultTransport = pairTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "app.seenzus.cn" || r.Method != "POST" {
			t.Fatal("unexpected network request")
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		reply := map[string]any{"ok": true, "sessionId": "wps_fixture"}
		switch r.URL.Path {
		case "/api/seenzus/integrations/ha/web-pairing/session":
			if req["redirectUri"] != origin+seenzus.CallbackPath || req["environment"] != "cn" || req["protocolVersion"] != float64(2) {
				t.Fatal("wrong session")
			}
			state, _ = req["state"].(string)
			reply["environment"], reply["protocolVersion"] = "cn", 2
			reply["pairingPageUrl"] = "https://app.seenzus.cn/pair?state=" + state
		case "/api/seenzus/integrations/ha/web-pairing/callback/exchange":
			if req["state"] != state || req["commitMode"] != "deferred" || req["catalogRemovalVersion"] != float64(1) {
				t.Fatal("wrong exchange")
			}
			reply["catalogRemoval"] = map[string]any{"version": 1, "bridgeId": "fixture", "proof": strings.Repeat("A", 43)}
			reply["mqtt"] = map[string]any{"bridgeId": "fixture", "host": "127.0.0.1", "port": 1, "scheme": "mqtt", "username": "fixture", "password": "synthetic-password"}
			reply["commit"] = map[string]any{"token": strings.Repeat("z", 40), "expiresAt": time.Now().Add(time.Hour)}
		case "/api/seenzus/integrations/ha/web-pairing/callback/commit":
			reply["state"], reply["sourceId"] = "committed", "source_fixture"
		case "/api/seenzus/mote/catalog-removal/v1":
			if req["kind"] != "status" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("A", 43) {
				t.Error("unexpected catalog credential or action")
			}
			reply = map[string]any{"version": 1, "bridgeId": "fixture", "enabled": false}
		default:
			t.Fatal("unexpected API")
		}
		raw, _ := json.Marshal(reply)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
	})
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.connector.Run(ctx) }()
	defer func() { stop(); <-done }()
	call := func(secret, op string) string {
		args := map[string]any{"mode": "relay", "action": "bind", "operation": op}
		if op == "start" {
			args["environment"] = "cn"
			args["callback_scope"] = "local"
		} else {
			args["timeout_seconds"] = 2
		}
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "seenzus_gateway_configure_connector", "arguments": args}})
		r := entryReq(origin, "/mcp", json.RawMessage(body), false)
		r.Header.Set("Authorization", "Bearer "+secret)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Body.String()
	}
	for deadline := time.Now().Add(time.Second); ; time.Sleep(10 * time.Millisecond) {
		result := call(token, "start")
		if strings.Contains(result, `"status":"waiting"`) {
			break
		}
		if !strings.Contains(result, "not_running") || time.Now().After(deadline) {
			t.Fatal("MCP start failed")
		}
	}
	if out := call(other, "wait"); !strings.Contains(out, "pairing_busy") || strings.Contains(out, state) {
		t.Fatal("foreign waiter")
	}
	result := make(chan string, 1)
	go func() { result <- call(token, "wait") }()
	time.Sleep(75 * time.Millisecond)
	if !s.gate.TryLock() {
		t.Fatal("connector wait held gate")
	}
	s.gate.Unlock()
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", seenzus.CallbackPath+"?environment=cn&session_id=wps_fixture&app=1&code=stub-code&state="+url.QueryEscape(state), nil)
	r.Host = listen
	s.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatal("callback failed", w.Code)
	}
	then := time.Now()
	select {
	case out := <-result:
		if !strings.Contains(out, `"status":"bound"`) || !strings.Contains(out, "source_fixture") || strings.Contains(out, "synthetic-password") || strings.Contains(out, strings.Repeat("z", 40)) || strings.Contains(out, state) {
			t.Fatal("wrong waiter result")
		}
		t.Logf("MCP bound delivered within %v of callback completion", time.Since(then))
	case <-time.After(500 * time.Millisecond):
		t.Fatal("connector wait missed event")
	}
	if out := call(other, "wait"); !strings.Contains(out, "pairing_busy") {
		t.Fatal("foreign owner read previous result")
	}
}
