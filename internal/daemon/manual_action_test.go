package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	bridge "github.com/neuron-future/seenzus-gateway/internal/mcp"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

// deviceEngine answers the engine API for a few devices and applies commands.
type deviceEngine struct {
	mu        sync.Mutex
	states    map[string]string
	posts     []string
	settings  map[string]map[string]any
	loseReply bool
}

func (e *deviceEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	type wire = map[string]any
	if r.URL.Path == "/api/websocket" {
		up := websocket.Upgrader{}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		var in wire
		if ws.WriteJSON(wire{"type": "auth_required"}) != nil || ws.ReadJSON(&in) != nil || ws.WriteJSON(wire{"type": "auth_ok"}) != nil {
			return
		}
		for {
			in = wire{}
			if ws.ReadJSON(&in) != nil {
				return
			}
			rows := []any{}
			e.mu.Lock()
			for id := range e.states {
				name := strings.SplitN(id, ".", 2)[1]
				switch in["type"] {
				case "config/device_registry/list":
					rows = append(rows, wire{"id": name, "name": name, "config_entries": []any{"account"}})
				case "config/entity_registry/list":
					rows = append(rows, wire{"id": "r-" + name, "entity_id": id, "device_id": name, "config_entry_id": "account", "platform": "mqtt"})
				}
			}
			e.mu.Unlock()
			if in["type"] == "config_entries/get" {
				rows = append(rows, wire{"entry_id": "account", "domain": "mqtt", "state": "loaded"})
			}
			if ws.WriteJSON(wire{"id": in["id"], "type": "result", "success": true, "result": rows}) != nil {
				return
			}
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var out any = []any{}
	if action, ok := strings.CutPrefix(r.URL.Path, "/api/services/"); ok {
		e.posts = append(e.posts, action)
		domain, service, _ := strings.Cut(action, "/")
		next := map[string]string{"unlock": "unlocked", "open": "open", "lock": "locked", "turn_on": "on", "turn_off": "off"}[service]
		if e.settings != nil {
			var data wire
			if json.NewDecoder(r.Body).Decode(&data) != nil {
				http.Error(w, "invalid settings", 400)
				return
			}
			ids, _ := data["entity_id"].([]any)
			if len(ids) != 1 {
				http.Error(w, "invalid target", 400)
				return
			}
			id, _ := ids[0].(string)
			delete(data, "entity_id")
			e.settings[id] = data
			if mode, ok := data["operation_mode"].(string); ok {
				e.states[id] = mode
			}
		} else {
			for id := range e.states {
				if strings.HasPrefix(id, domain+".") {
					e.states[id] = next
				}
			}
		}
		if e.loseReply {
			panic(http.ErrAbortHandler)
		}
	} else if id, ok := strings.CutPrefix(r.URL.Path, "/api/states/"); ok {
		attrs := wire{"friendly_name": id}
		for k, v := range e.settings[id] {
			attrs[k] = v
		}
		out = wire{"entity_id": id, "state": e.states[id], "attributes": attrs}
	} else if r.URL.Path == "/api/states" {
		rows := []any{}
		for id, state := range e.states {
			rows = append(rows, wire{"entity_id": id, "state": state, "attributes": wire{"friendly_name": id}})
		}
		out = rows
	} else {
		out = wire{"version": "test"}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
func (e *deviceEngine) sent() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return strings.Join(e.posts, " ")
}

// deviceFixture serves the fake engine's devices through a running pool.
func deviceFixture(t *testing.T, fake *deviceEngine) (*Server, config.Auth) {
	t.Helper()
	engineHTTP := httptest.NewServer(fake)
	t.Cleanup(engineHTTP.Close)
	s, a := entryFixture(t)
	if err := config.Update(s.root, func(c *config.Settings) {
		c.EnginePort = engineHTTP.Listener.Addr().(*net.TCPAddr).Port
	}); err != nil {
		t.Fatal(err)
	}
	if err := config.WritePrivate(s.root, "engine.json", map[string]string{"token": "fixture"}); err != nil {
		t.Fatal(err)
	}
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.sessions.Close() })
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.pool.Run(ctx) }()
	t.Cleanup(func() { stop(); <-done })
	for until := time.Now().Add(10 * time.Second); ; {
		v, changed := s.pool.View()
		if v.Ready && len(v.Devices) == len(fake.states) {
			return s, a
		}
		select {
		case <-changed:
		case <-time.After(time.Until(until)):
			t.Fatal("device pool never became ready")
		}
	}
}

func TestControlResponseLost(t *testing.T) {
	fake := &deviceEngine{states: map[string]string{"switch.lamp": "off"}, loseReply: true}
	s, a := deviceFixture(t, fake)
	web := webReader(t, s, a.Admin)
	for i, route := range []string{"http", "mcp", "web"} {
		args := map[string]any{"id": "lamp", "service": "switch.turn_on"}
		r := entryReq(localOrigin, "/v1/device/call", args, false)
		if route == "mcp" {
			r = entryReq(localOrigin, "/mcp", map[string]any{"jsonrpc": "2.0", "method": "tools/call", "id": 1, "params": map[string]any{"name": "seenzus_gateway_control_device", "arguments": args}}, false)
		}
		r.Header.Set("Authorization", "Bearer "+a.Admin)
		if route == "web" {
			r = web("command", map[string]any{"group": "device", "action": "call", "args": args})
		}
		body := entryResponse(s, r).Body.String()
		if !strings.Contains(body, "engine_unavailable") || !strings.Contains(body, "Never automatically retry") || strings.Contains(body, "retry when") || strings.Count(fake.sent(), "switch/turn_on") != i+1 {
			t.Fatal(route, body, fake.sent())
		}
	}
}

func TestDeviceActionsAtEveryLocalEntry(t *testing.T) {
	fake := &deviceEngine{states: map[string]string{"lock.door": "locked", "climate.room": "cool", "switch.lamp": "off", "switch.gas": "off", "switch.heater": "off"}}
	s, a := deviceFixture(t, fake)
	_, agent, err := s.agents.Issue("automation", access.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	cli := func(args map[string]any) string {
		r := entryReq(localOrigin, "/v1/device/call", args, false)
		r.Header.Set("Authorization", "Bearer "+a.Admin)
		return entryResponse(s, r).Body.String()
	}
	mcp := func(args map[string]any) string {
		r := entryReq(localOrigin, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "seenzus_gateway_control_device", "arguments": args}}, false)
		r.Header.Set("Authorization", "Bearer "+agent)
		return entryResponse(s, r).Body.String()
	}
	// Match the synthetic listener used by the other three local clients.
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		local := entryReq(localOrigin, "/mcp", nil, false)
		local.Header, local.Body, local.ContentLength = r.Header, r.Body, r.ContentLength
		s.ServeHTTP(w, local)
	}))
	defer endpoint.Close()
	stdio := func(args map[string]any) string {
		frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "seenzus_gateway_control_device", "arguments": args}})
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		if err := bridge.ServeStdio(t.Context(), strings.NewReader(string(frame)), &out, endpoint.URL+"/mcp", agent, bridge.Access{}); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	reader := webReader(t, s, a.Admin)
	web := func(args map[string]any) string {
		return entryResponse(s, reader("command", map[string]any{"group": "device", "action": "call", "args": args})).Body.String()
	}
	for name, call := range map[string]func(map[string]any) string{"http": cli, "mcp": mcp, "stdio": stdio, "web": web} {
		for _, args := range []map[string]any{
			{"id": "door", "service": "lock.unlock", "dry_run": true},
			{"id": "room", "service": "climate.toggle", "dry_run": true},
			{"id": "heater", "service": "switch.toggle", "dry_run": true},
			{"id": "gas", "service": "switch.turn_on", "dry_run": true},
		} {
			if body := call(args); !strings.Contains(body, "dry_run") || strings.Contains(body, pool.ManualCode) {
				t.Errorf("%s %v: %s", name, args, body)
			}
		}
		for _, args := range []map[string]any{
			{"id": "door", "service": "lock.unlock", "initiator": "user_direct"},
			{"id": "door", "service": "lock.unlock", "source": "web"},
			{"id": "door", "service": "lock.unlock", "data": map[string]any{"initiator": "user_direct"}},
		} {
			if body := call(args); strings.Contains(body, "confirmed") || strings.Contains(body, pool.ManualCode) {
				t.Errorf("%s %v: %s", name, args, body)
			}
		}
	}
	// An agent token cannot impersonate the web session.
	r := entryReq(localOrigin, "/api/web/command", map[string]any{"group": "device", "action": "call", "args": map[string]any{"id": "door", "service": "lock.unlock"}}, true)
	r.Header.Set("Authorization", "Bearer "+agent)
	if w := entryResponse(s, r); w.Code != 401 {
		t.Error("agent credential accepted by the web entry", w.Code)
	}
	if got := fake.sent(); got != "" {
		t.Fatal("refused actions reached the engine: ", got)
	}
	s.publicURL = endpoint.URL
	if body := mcp(map[string]any{"id": "lamp", "service": "switch.turn_on"}); !strings.Contains(body, "read_only") || fake.sent() != "" {
		t.Fatal("proxy origin allowed MCP control")
	}
	s.publicURL = ""
	for name, call := range map[string]func(map[string]any) string{"http": cli, "mcp": mcp, "stdio": stdio, "web": web} {
		for _, args := range []map[string]any{
			{"id": "room", "service": "climate.set_temperature", "data": map[string]any{"temperature": 17, "hvac_mode": "cool"}, "dry_run": true},
			{"id": "room", "service": "climate.set_hvac_mode", "data": map[string]any{"hvac_mode": "heat"}, "dry_run": true},
		} {
			if body := call(args); !strings.Contains(body, "dry_run") || strings.Contains(body, pool.ManualCode) {
				t.Errorf("%s %v: %s", name, args, body)
			}
		}
		for _, action := range []string{"lock.unlock door", "lock.open door", "lock.lock door", "switch.turn_on gas", "switch.turn_on heater", "climate.turn_on room", "climate.turn_off room", "switch.turn_on lamp", "switch.turn_off lamp", "switch.turn_off gas", "switch.turn_off heater"} {
			service, id, _ := strings.Cut(action, " ")
			if body := call(map[string]any{"id": id, "service": service}); !strings.Contains(body, "confirmed") || strings.Contains(body, pool.ManualCode) {
				t.Errorf("%s %s: %s", name, action, body)
			}
		}
	}
	if got := fake.sent(); strings.Count(got, "lock/unlock") != 4 || strings.Count(got, "lock/open") != 4 || strings.Count(got, "switch/turn_on") != 12 || strings.Count(got, "lock/lock") != 4 || strings.Count(got, "climate/turn_on") != 4 || strings.Contains(got, "climate/set_") {
		t.Error("unexpected commands: ", got)
	}
}

func TestSinglePressWebNoSelectorFallback(t *testing.T) {
	fake := &deviceEngine{states: map[string]string{"switch.gas": "off", "switch.lamp": "off"}}
	s, a := deviceFixture(t, fake)
	reader := webReader(t, s, a.Admin)
	call := func(args map[string]any) *httptest.ResponseRecorder {
		return entryResponse(s, reader("command", map[string]any{"group": "device", "action": "call", "args": args}))
	}
	for _, args := range []map[string]any{
		{"id": "gas", "entity_id": []any{"switch.gas", "switch.lamp"}},
		{"id": []any{"lamp", "gas"}, "entity_id": "switch.gas"},
		{"id": "gas", "entity_id": nil},
		{"id": "gas", "entity_id": ""},
		{"id": "gas", "entity_id": "switch.lamp"},
		{"id": "gas", "target": map[string]any{"entity_id": []any{"switch.gas", "switch.lamp"}}},
		{"id": "gas", "scene_id": "scene.test"},
		{"id": "gas", "data": map[string]any{"entity_id": "switch.lamp"}},
		{"id": "gas", "dry_run": "true"},
	} {
		args["service"] = "switch.turn_on"
		if w := call(args); w.Code < 400 || fake.sent() != "" {
			t.Fatalf("accepted %v: %d calls=%s", args, w.Code, fake.sent())
		}
	}
	for _, raw := range []string{
		`{"group":"device","action":"call","args":{"id":"lamp","id":"gas","service":"switch.turn_on"}}`,
		`{"group":"device","action":"call","args":{"id":"gas","service":"switch.turn_on"},"targets":["gas","lamp"]}`,
	} {
		r := reader("command", nil)
		r.Body = io.NopCloser(strings.NewReader(raw))
		r.ContentLength = int64(len(raw))
		if w := entryResponse(s, r); w.Code < 400 || fake.sent() != "" {
			t.Fatalf("ambiguous command %s: %d calls=%s", raw, w.Code, fake.sent())
		}
	}
	if w := call(map[string]any{"id": "gas", "entity_id": "switch.gas", "service": "switch.turn_on"}); !strings.Contains(w.Body.String(), "confirmed") || fake.sent() != "switch/turn_on" {
		t.Fatalf("single explicit target: %d %s", w.Code, w.Body)
	}
}

func TestSinglePressLocalNoPartialControl(t *testing.T) {
	fake := &deviceEngine{states: map[string]string{"switch.gas": "off", "switch.lamp": "off"}}
	s, a := deviceFixture(t, fake)
	_, token, err := s.agents.Issue("automation", access.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{
		`{"id":"gas","id":"lamp","service":"switch.turn_on"}`,
		`{"id":"lamp","entity_id":["switch.lamp","switch.gas"],"service":"switch.turn_on"}`,
		`{"id":"lamp","targets":["switch.lamp","switch.gas"],"service":"switch.turn_on"}`,
	} {
		for _, path := range []string{"/v1/device/call", "/mcp"} {
			raw, auth := args, a.Admin
			if path == "/mcp" {
				raw = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"seenzus_gateway_control_device","arguments":` + args + `}}`
				auth = token
			}
			r := entryReq(localOrigin, path, nil, false)
			r.Header.Set("Authorization", "Bearer "+auth)
			r.Body = io.NopCloser(strings.NewReader(raw))
			r.ContentLength = int64(len(raw))
			w := entryResponse(s, r)
			if fake.sent() != "" || w.Code < 400 && !strings.Contains(w.Body.String(), `"error"`) && !strings.Contains(w.Body.String(), `"isError":true`) {
				t.Fatalf("partial control %s %s: %s calls=%s", path, args, w.Body, fake.sent())
			}
		}
	}
}

func TestMCPDeviceSettingsEndToEnd(t *testing.T) {
	type wire = map[string]any
	fake := &deviceEngine{states: map[string]string{"vacuum.floor": "idle", "water_heater.tank": "eco"}, settings: map[string]wire{}}
	s, _ := deviceFixture(t, fake)
	_, agent, err := s.agents.Issue("automation", access.Admin, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, tc := range []struct {
		id, service string
		data        wire
	}{
		{"vacuum.floor", "vacuum.set_fan_speed", wire{"fan_speed": "turbo"}},
		{"water_heater.tank", "water_heater.set_operation_mode", wire{"operation_mode": "electric"}},
		{"water_heater.tank", "water_heater.set_away_mode", wire{"away_mode": true}},
		{"water_heater.tank", "water_heater.set_away_mode", wire{"away_mode": "off"}},
		{"water_heater.tank", "water_heater.set_temperature", wire{"temperature": 52.0, "operation_mode": "eco"}},
	} {
		args := wire{"id": tc.id, "service": tc.service, "data": tc.data}
		r := entryReq(localOrigin, "/mcp", wire{"jsonrpc": "2.0", "id": i + 1, "method": "tools/call", "params": wire{"name": "seenzus_gateway_control_device", "arguments": args}}, false)
		r.Header.Set("Authorization", "Bearer "+agent)
		w := entryResponse(s, r)
		fake.mu.Lock()
		if w.Code != 200 || !strings.Contains(w.Body.String(), "confirmed") || len(fake.posts) != i+1 || fake.posts[i] != strings.Replace(tc.service, ".", "/", 1) || !reflect.DeepEqual(fake.settings[tc.id], tc.data) {
			t.Errorf("%s: status %d posts %v settings %v", tc.service, w.Code, fake.posts, fake.settings)
		}
		fake.mu.Unlock()
	}
}
