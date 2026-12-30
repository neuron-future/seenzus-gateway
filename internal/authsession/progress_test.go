package authsession

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/neuron-future/seenzus-gateway/internal/adapter/xiaomi"
	"github.com/neuron-future/seenzus-gateway/internal/availability/availabilitytest"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

func TestDeliveredLANCompletesWithoutBrowser(t *testing.T)   { testDelivered(t, false) }
func TestPastedCallbackCompletesWithoutRefresh(t *testing.T) { testDelivered(t, true) }
func testDelivered(t *testing.T, paste bool) {
	const cb = "/api/webhook/synthetic-session"
	const pending = "/api/config/config_entries/flow"
	const state = "synthetic-session-state"
	authorize := "https://account.xiaomi.com/oauth2/authorize?" + url.Values{"redirect_uri": {"http://homeassistant.local:8123" + cb}, "state": {state}, "response_type": {"code"}}.Encode()
	var callbacks, readbacks, submits atomic.Int32
	var up websocket.Upgrader
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case cb:
			if r.URL.Query().Get("state") != state || r.URL.Query().Get("code") != "synthetic" {
				t.Error("unrelated callback reached engine")
				w.WriteHeader(400)
				return
			}
			callbacks.Add(1)
			w.WriteHeader(204)
		case pending:
			if r.Method != "POST" {
				t.Error("unexpected flow action")
			}
			json.NewEncoder(w).Encode(object{"flow_id": "owned", "type": "external", "url": authorize})
		case pending + "/owned":
			if r.Method != "GET" {
				submits.Add(1)
				w.WriteHeader(400)
				return
			}
			if callbacks.Load() == 0 {
				json.NewEncoder(w).Encode(object{"flow_id": "owned", "type": "external", "url": authorize})
				return
			}
			if readbacks.Add(1) == 1 {
				json.NewEncoder(w).Encode(object{"flow_id": "owned", "type": "progress_done"})
				return
			}
			json.NewEncoder(w).Encode(object{"flow_id": "owned", "type": "create_entry", "result": object{"entry_id": "new-account"}})
		case "/api/websocket":
			conn, e := up.Upgrade(w, r, nil)
			if e != nil {
				return
			}
			defer conn.Close()
			var msg object
			conn.WriteJSON(object{"type": "auth_required"})
			if conn.ReadJSON(&msg) != nil || msg["access_token"] != "fixture" {
				return
			}
			conn.WriteJSON(object{"type": "auth_ok"})
			if conn.ReadJSON(&msg) != nil || msg["type"] != "config_entries/get" {
				t.Error("unexpected WS command")
				return
			}
			conn.WriteJSON(object{"type": "result", "id": msg["id"], "success": true, "result": []object{{"entry_id": "new-account", "domain": "xiaomi_home", "state": "loaded"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer core.Close()
	root := t.TempDir()
	availabilitytest.Enable(t, root)
	port := core.Listener.Addr().(*net.TCPAddr).Port
	if e := config.WritePrivate(root, "engine.json", object{"token": "fixture"}); e != nil {
		t.Fatal(e)
	}
	engineClient := engine.New(root, "", port, 0)
	var gate sync.Mutex
	m := New(root, port, guarded(t, func(ctx context.Context, g, a string, data object) (any, error) {
		if a == "search" {
			return []object{}, nil
		}
		if g == "device" {
			if data["integration"] == "new-account" {
				return []object{{"id": "new-device"}}, nil
			}
			return []object{}, nil
		}
		return flow.RunWithPackageCheck(ctx, engineClient, a, data, verifiedFixture)
	}), &gate)
	defer m.Close()
	var relay *httptest.Server
	// Keep the actual gateway handler and network hop; replace only NIC/name
	// registration so the fixture never announces a hostname on the office LAN.
	m.startRelay = func(w *xiaomi.Window) { relay = httptest.NewServer(w); t.Cleanup(relay.Close) }
	s := start(t, m, Request{Kind: "integration", Domain: "xiaomi_home"})
	gate.Lock()
	v := submit(t, m, s.SessionID, 1, "start", nil)
	gate.Unlock()
	if v.Stage != "xiaomi" || relay == nil {
		t.Fatal("missing callback window")
	}
	send := func(state string, want int) {
		t.Helper()
		req, _ := http.NewRequest("GET", relay.URL+cb+"?"+url.Values{"code": {"synthetic"}, "state": {state}}.Encode(), nil)
		req.Host = "homeassistant.local:8123"
		res, e := relay.Client().Do(req)
		if e != nil {
			t.Fatal(e)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != want {
			t.Fatalf("HTTP %d", res.StatusCode)
		}
	}
	send("foreign", 400)
	if readbacks.Load() != 0 || callbacks.Load() != 0 {
		t.Fatal("rejected callback woke the engine")
	}
	gate.Lock()
	if paste {
		before, e := m.Submit(t.Context(), "browser", s.SessionID, Input{Action: "refresh", Revision: v.Revision})
		if e != nil || before.Revision != v.Revision || before.CallbackReceived {
			gate.Unlock()
			t.Fatal("passive refresh invalidated paste")
		}
		result, e := m.Submit(t.Context(), "browser", s.SessionID, Input{Action: "paste", Revision: v.Revision, Data: object{"url": "http://homeassistant.local:8123" + cb + "?code=synthetic&state=" + state}})
		if e != nil || !result.CallbackReceived || result.Stage != "xiaomi" {
			gate.Unlock()
			t.Fatal("paste receipt missing")
		}
	} else {
		send(state, 200)
	}
	delivered, err := m.View("browser", s.SessionID)
	gate.Unlock()
	if err != nil || !delivered.CallbackReceived {
		t.Fatal("LAN delivery missing")
	}

	// No browser refresh and no polling that could advance the flow. The cached
	// snapshot becomes terminal solely because the relay worker did the readback.
	deadline := time.Now().Add(4 * time.Second)
	for {
		gate.Lock()
		p, e := m.Status("owner", s.SessionID)
		gate.Unlock()
		if e != nil {
			t.Fatal(e)
		}
		if p.State == "completed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("relay did not complete the session independently")
		}
		time.Sleep(10 * time.Millisecond)
	}
	gate.Lock()
	p, e := m.Poll(t.Context(), "owner", s.SessionID)
	gate.Unlock()
	if e != nil || p.State != "completed" || p.Summary == nil || p.Summary.EntryID != "new-account" || p.Summary.DeviceCount == nil || *p.Summary.DeviceCount != 1 {
		t.Fatal("agent did not receive completed entry and device count")
	}
	if callbacks.Load() != 1 || readbacks.Load() != 2 || submits.Load() != 0 {
		t.Fatal("callback replay or extra write")
	}
	waited, e := m.Wait(t.Context(), "owner", s.SessionID, time.Second)
	if e != nil || waited.Summary == nil || waited.Summary.DeviceCount == nil || *waited.Summary.DeviceCount != 1 {
		t.Fatal("incomplete wait result")
	}
	assertHidden(t, p, state, "synthetic", "access_token", "account.xiaomi")
}

type observedGate struct {
	mu                sync.Mutex
	waiting, released chan struct{}
}

func (g *observedGate) Lock()   { close(g.waiting); g.mu.Lock() }
func (g *observedGate) Unlock() { g.mu.Unlock(); close(g.released) }

func TestResetDiscardsQueuedRelayReadback(t *testing.T) {
	const state = "synthetic-reset-state"
	const path = "/api/webhook/reset"
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer core.Close()
	link := "https://account.xiaomi.com/oauth2/authorize?" + url.Values{"redirect_uri": {"http://homeassistant.local:8123" + path}, "state": {state}, "response_type": {"code"}}.Encode()
	gate := &observedGate{waiting: make(chan struct{}), released: make(chan struct{})}
	var reads atomic.Int32
	root := t.TempDir()
	availabilitytest.Enable(t, root)
	m := New(root, core.Listener.Addr().(*net.TCPAddr).Port, guarded(t, func(ctx context.Context, g, a string, data object) (any, error) {
		if g == "device" || a == "search" {
			return []object{}, nil
		}
		if flow.IsProgressCheck(ctx) {
			reads.Add(1)
			return nil, context.Canceled
		}
		if e := config.WritePrivate(root, "flow-auth-held.json", object{"url": link}); e != nil {
			t.Fatal(e)
		}
		return object{"type": "external", "flow_id": "held"}, config.NewError(3, "flow_input_required", "continue")
	}), gate)
	var relay *httptest.Server
	m.startRelay = func(w *xiaomi.Window) { relay = httptest.NewServer(w); t.Cleanup(relay.Close) }
	s := start(t, m, Request{Kind: "integration", Domain: "xiaomi_home"})
	submit(t, m, s.SessionID, 1, "start", nil)
	// Restore already owns the daemon gate when the acknowledgement arrives.
	gate.mu.Lock()
	req, _ := http.NewRequest("GET", relay.URL+path+"?state="+state+"&code=fixture", nil)
	req.Host = "homeassistant.local:8123"
	res, err := relay.Client().Do(req)
	if err != nil {
		gate.mu.Unlock()
		t.Fatal(err)
	}
	res.Body.Close()
	select {
	case <-gate.waiting:
	case <-time.After(time.Second):
		gate.mu.Unlock()
		t.Fatal("worker did not queue on daemon gate")
	}
	m.Close()
	gate.mu.Unlock()
	select {
	case <-gate.released:
	case <-time.After(time.Second):
		t.Fatal("queued worker survived reset")
	}
	if reads.Load() != 0 {
		t.Fatal("stale window accessed the replacement gateway")
	}
	if _, e := m.Poll(t.Context(), "owner", s.SessionID); e == nil {
		t.Fatal("closed session remained accessible")
	}
}

func TestOAuthPollingIsBoundedAndStopsForHumanInput(t *testing.T) {
	root := t.TempDir()
	var reads atomic.Int32
	m := New(root, 1, guarded(t, func(ctx context.Context, g, a string, data object) (any, error) {
		if a == "search" || g == "device" {
			return []object{}, nil
		}
		if !flow.IsProgressCheck(ctx) {
			if e := config.WritePrivate(root, "flow-auth-external.json", object{"url": "https://example.invalid/oauth"}); e != nil {
				t.Fatal(e)
			}
			return object{"type": "external", "flow_id": "external"}, config.NewError(3, "flow_input_required", "open provider")
		}
		if _, ok := data["data"]; ok || data["flow_id"] != "external" || data["request_id"] == "" {
			t.Fatal("passive check supplied input or had no owner")
		}
		if reads.Add(1) == 1 {
			return nil, errors.New("transient fixture failure")
		}
		return object{"type": "form", "step_id": "consent", "flow_id": "external", "fields": []object{{"name": "agree", "type": "boolean", "required": true}}}, config.NewError(3, "flow_input_required", "confirm")
	}))
	defer m.Close()
	p := start(t, m, Request{Kind: "integration", Domain: "fixture"})
	v := submit(t, m, p.SessionID, 1, "start", nil)
	if v.Stage != "oauth" {
		t.Fatal("not ready for transport polling")
	}
	if _, e := m.Poll(t.Context(), "other", p.SessionID); e == nil || reads.Load() != 0 {
		t.Fatal("foreign polling reached the engine")
	}
	for i := 0; i < 4; i++ {
		v, e := m.Poll(t.Context(), "owner", p.SessionID)
		if e != nil || v.State != "waiting_user" {
			t.Fatal("transient error ended user session")
		}
	}
	if reads.Load() != 1 {
		t.Fatal("rapid polling bypassed readback limit")
	}
	time.Sleep(550 * time.Millisecond)
	p, e := m.Poll(t.Context(), "owner", p.SessionID)
	if e != nil || p.Status != "action_required" {
		t.Fatal("human consent bypassed")
	}
	v, e = m.View("browser", p.SessionID)
	if e != nil || v.Stage != "form" || v.Revision != 3 {
		t.Fatal("new human step not surfaced")
	}
	time.Sleep(550 * time.Millisecond)
	m.Poll(t.Context(), "owner", p.SessionID)
	if reads.Load() != 2 {
		t.Fatal("operator form was automatically resumed")
	}
}

func TestXiaomiCallbackStatusBrowserOnly(t *testing.T) {
	w, err := xiaomi.New(t.Context(), "https://account.xiaomi.com/oauth2/authorize?response_type=code&state=private-state-123456&redirect_uri=http://homeassistant.local:8123/api/webhook/private-hook", 18123)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	m := new(Manager)
	s := &session{window: w, view: View{State: "waiting_user", Stage: "xiaomi"}}
	check := func(mode, reason string) {
		t.Helper()
		v := m.browserView(t.Context(), s)
		web, e := json.Marshal(v)
		public, e2 := json.Marshal(s.public(v))
		if e != nil || e2 != nil || v.CallbackMode != mode || v.CallbackReason != reason || strings.Contains(string(public), "callback_") ||
			strings.Contains(string(web), "private-") || strings.Contains(string(web), "homeassistant.local") ||
			strings.Contains(string(web), "callback_mode") != (mode != "") || strings.Contains(string(web), "callback_reason") != (reason != "") {
			t.Fatal("unsafe or missing callback status")
		}
	}
	check("probing", "")
	t.Setenv("SEENZUS_GATEWAY_XIAOMI_CALLBACK_BIND", "private-invalid-192.0.2.1")
	w.StartLAN()
	check("manual", "disabled")
	s.view.Stage = "oauth"
	check("", "")
}
