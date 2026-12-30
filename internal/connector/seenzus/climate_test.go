package seenzus

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

// Exercise the real command parser, pool policy, engine POST and readback.
func TestDeviceChatCommand(t *testing.T) {
	const ac = "climate.lumi_cn_2059318077_mcn02"
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: "127.0.0.1:1", EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	if err := config.WritePrivate(root, "engine.json", object{"token": "fixture"}); err != nil {
		t.Fatal(err)
	}
	devices, registry, states := []object{}, []object{}, []object{}
	byID := map[string]object{}
	for _, id := range []string{ac, "lock.front", "switch.gas", "water_heater.tank", "valve.line", "valve.gas_line", "alarm_control_panel.home", "number.heater", "select.mode", "vacuum.room", "button.heater"} {
		d := object{"id": id, "name": id, "config_entries": []string{"account"}}
		if id == ac {
			d["name"] = "格力-云佳空调伴侣"
			d["model"] = "lumi.acpartner.mcn02"
		}
		devices = append(devices, d)
		registry = append(registry, object{"id": "r-" + id, "entity_id": id, "device_id": id, "config_entry_id": "account", "platform": "mqtt"})
		attrs := object{}
		if id == "valve.gas_line" {
			attrs["device_class"] = "gas"
		}
		if id == "number.heater" {
			attrs["unit_of_measurement"] = "°C"
		}
		byID[id] = object{"entity_id": id, "state": "off", "attributes": attrs}
		states = append(states, byID[id])
	}
	var mu sync.Mutex
	var posts []object
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/websocket" {
			up := websocket.Upgrader{}
			ws, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close()
			var auth object
			if ws.WriteJSON(object{"type": "auth_required"}) != nil || ws.ReadJSON(&auth) != nil || ws.WriteJSON(object{"type": "auth_ok"}) != nil {
				return
			}
			for {
				var req object
				if ws.ReadJSON(&req) != nil {
					return
				}
				rows := []object{}
				switch req["type"] {
				case "config/device_registry/list":
					rows = devices
				case "config/entity_registry/list":
					rows = registry
				case "config_entries/get":
					rows = []object{{"entry_id": "account", "domain": "mqtt", "state": "loaded"}}
				}
				if ws.WriteJSON(object{"id": req["id"], "type": "result", "success": true, "result": rows}) != nil {
					return
				}
			}
		}
		mu.Lock()
		defer mu.Unlock()
		var result any = []any{}
		switch {
		case r.URL.Path == "/api/config":
			result = object{"version": "test"}
		case r.URL.Path == "/api/states":
			result = states
		case strings.HasPrefix(r.URL.Path, "/api/states/"):
			result = byID[strings.TrimPrefix(r.URL.Path, "/api/states/")]
		case r.Method == "POST":
			var body object
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			posts = append(posts, object{"path": r.URL.Path, "body": body})
			ids, _ := body["entity_id"].([]any)
			if len(ids) != 1 || byID[str(ids[0])] == nil {
				t.Error("invalid target")
				return
			}
			row := byID[str(ids[0])]
			for k, v := range body {
				switch k {
				case "entity_id":
				case "hvac_mode", "option":
					row["state"] = v
				case "value":
					row["state"] = strconv.FormatFloat(v.(float64), 'f', -1, 64)
				default:
					obj(row["attributes"])[k] = v
				}
			}
			next := map[string]string{"climate/turn_on": "cool", "switch/turn_on": "on", "lock/unlock": "unlocked", "valve/open_valve": "open", "alarm_control_panel/alarm_disarm": "disarmed", "water_heater/turn_on": "eco", "vacuum/start": "cleaning", "button/press": "2026-12-30T13:00:00Z", "select/select_next": "unlock", "select/select_previous": "heat"}
			if state := next[strings.TrimPrefix(r.URL.Path, "/api/services/")]; state != "" {
				row["state"] = state
			}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(result)
	}))
	defer srv.Close()
	p := pool.New(engine.New(root, "", srv.Listener.Addr().(*net.TCPAddr).Port, 0))
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); p.Run(ctx) }()
	defer func() { stop(); <-done }()
	timeout := time.After(10 * time.Second)
	for {
		view, ch := p.View()
		if view.Ready && len(view.Devices) == len(devices) {
			break
		}
		select {
		case <-ch:
		case <-timeout:
			t.Fatal("pool not ready")
		}
	}
	c := &Connector{root: root, pool: p}
	b := Binding{BridgeID: "bridge", Broker: "mqtts://fixture.invalid"}
	for i, tc := range []struct {
		action, id string
		body       object
	}{
		{"climate/set_temperature", ac, object{"temperature": 17.0, "hvac_mode": "cool"}},
		{"climate/turn_on", ac, object{}},
		{"climate/set_hvac_mode", ac, object{"hvac_mode": "cool"}},
		{"climate/set_hvac_mode", ac, object{"hvac_mode": "heat"}},
		{"climate/set_hvac_mode", ac, object{"hvac_mode": "auto"}},
		{"climate/set_fan_mode", ac, object{"fan_mode": "low"}},
		{"climate/set_swing_mode", ac, object{"swing_mode": "vertical"}},
		{"number/set_value", "number.heater", object{"value": 55.0}},
		{"select/select_option", "select.mode", object{"option": "heat"}},
		{"select/select_next", "select.mode", object{}},
		{"select/select_previous", "select.mode", object{}},
		{"vacuum/start", "vacuum.room", object{}},
		{"button/press", "button.heater", object{}},
		{"lock/unlock", "lock.front", object{}},
		{"switch/turn_on", "switch.gas", object{}},
		{"water_heater/turn_on", "water_heater.tank", object{}},
		{"valve/open_valve", "valve.line", object{}},
		{"valve/open_valve", "valve.gas_line", object{}},
		{"alarm_control_panel/alarm_disarm", "alarm_control_panel.home", object{}},
	} {
		t.Run(tc.action+strconv.Itoa(i), func(t *testing.T) {
			key := "chat" + strconv.Itoa(i)
			path := "/api/services/" + tc.action
			tc.body["entity_id"] = tc.id
			raw, _ := json.Marshal(object{"msgId": key, "operationKey": key, "method": "POST", "path": path, "body": tc.body})
			cmd, ok := parseCommand(key, raw)
			if !ok || cmd.Person {
				t.Fatal("expected unmarked command")
			}
			mu.Lock()
			before := len(posts)
			mu.Unlock()
			requestCtx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			r := c.dispatch(requestCtx, b, cmd)
			mu.Lock()
			defer mu.Unlock()
			tc.body["entity_id"] = []any{tc.id}
			if r.Status != 200 || len(posts) != before+1 || !reflect.DeepEqual(posts[before], object{"path": path, "body": tc.body}) {
				t.Fatalf("%+v posts=%v", r.outcome, posts[before:])
			}
		})
	}
}
