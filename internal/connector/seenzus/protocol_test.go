package seenzus

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

func normalized(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	if m, ok := out.(map[string]any); ok {
		for _, k := range []string{"eventId", "finishedAt", "ts"} {
			if _, ok := m[k]; ok {
				m[k] = "dynamic"
			}
		}
	}
	return out
}
func equal(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(normalized(got), normalized(want)) {
		t.Fatalf("contract mismatch: got %#v want %#v", got, want)
	}
}
func TestPythonWireContract(t *testing.T) {
	reference := os.Getenv("SEENZUS_GATEWAY_BRIDGE_REFERENCE")
	if reference == "" {
		reference = filepath.Join("..", "..", "..", "..", "seenzus", "integration", "seenzus-mqtt-bridge", "custom_components", "seenzus_bridge")
		if _, err := os.Stat(reference); err != nil {
			t.Skip("set SEENZUS_GATEWAY_BRIDGE_REFERENCE to run against the external Python source")
		}
	}
	python := os.Getenv("SEENZUS_GATEWAY_CONTRACT_PYTHON")
	if python == "" {
		python = "python"
	}
	commands := []object{{"method": "POST", "path": "/api/template", "msgId": "custom-id"}, {"method": "POST", "path": "/api/services/homeassistant/restart", "correlationId": "second"}}
	fixture := object{"root": " /seenzus/v2/ ", "bridge": "My Room", "commands": commands, "entities": []string{"sensor.temperature", "sensor.seenzus_mqtt_bridge_connection", "binary_sensor.savanai_bridge_online"}}
	body, _ := json.Marshal(fixture)
	proc := exec.Command(python, "-B", "testdata/contract.py", reference, config.BuildVersion)
	proc.Stdin = bytes.NewReader(body)
	raw, err := proc.CombinedOutput()
	if err != nil {
		t.Fatalf("Python reference: %s", raw)
	}
	var got struct {
		Topics, Catalog, State, Defaults object
		Emitted                          []struct {
			Topic  string
			Body   object
			Qos    int
			Retain bool
		}
		Internal []bool
	}
	if e := json.Unmarshal(raw, &got); e != nil {
		t.Fatal(e)
	}
	b, e := binding(object{"broker": "mqtt://localhost", "topic_root": fixture["root"], "bridge_id": fixture["bridge"]})
	if e != nil {
		t.Fatal(e)
	}
	route := routes(b)
	equal(t, object{"bridge_id": b.BridgeID, "command_sub": route.path("command/+"), "result_prefix": route.path("result"), "state_prefix": route.path("state"), "presence_topic": route.path("presence"), "catalog_topic": route.path("catalog")}, got.Topics)
	entity := pool.Entity{ID: "sensor.temperature", StableID: "stable", Name: "temperature", Domain: "sensor", DeviceID: "d", State: "21", Available: true, Attributes: object{"friendly_name": "temperature", "unit_of_measurement": "C"}}
	s := pool.Snapshot{Ready: true, EngineVersion: "2026.12.1", Devices: []pool.Device{{ID: "d", Name: "Room", Entities: []pool.Entity{entity}, Sources: []pool.Source{{ID: "account", Domain: "mqtt", Title: "Room account"}}}}}
	equal(t, catalog(b, s, "test", "msg"), got.Catalog)
	equal(t, state(b, entity, "test", "msg"), got.State)
	equal(t, presence(b, "online", 0, 0), got.Emitted[0].Body)
	equal(t, result(b, "msg", outcome{Status: 200, Data: []any{}}), got.Emitted[1].Body)
	if !got.Emitted[0].Retain || got.Emitted[0].Qos != 1 || got.Emitted[1].Retain || got.Emitted[1].Qos != 1 {
		t.Fatal("Python QoS or retain contract changed")
	}
	c := New(t.TempDir(), pool.New(nil))
	for i, cmd := range commands {
		data, _ := json.Marshal(cmd)
		r, ok := parseCommand("topic-id", data)
		if !ok {
			t.Fatal("invalid command")
		}
		res := c.dispatch(context.Background(), b, r)
		wire := result(b, r.MsgID, res.outcome)
		equal(t, wire["status"], got.Emitted[i+2].Body["status"])
		equal(t, wire["success"], got.Emitted[i+2].Body["success"])
		equal(t, wire["msgId"], got.Emitted[i+2].Body["msgId"])
		if res.Status != 403 || got.Emitted[i+2].Topic != route.path("result/"+r.MsgID) {
			t.Fatal("unsafe policy or incorrect route")
		}
	}
	equal(t, got.Defaults, object{"allow_template": false, "allow_dangerous_services": false, "expose_full_config": false, "access": nil})
	equal(t, got.Internal, []bool{false, true, true})
}
func TestTransportAndBounding(t *testing.T) {
	for input, want := range map[string]string{"mqtt://localhost": "tcp://localhost:1883", "mqtts://localhost": "ssl://localhost:8883", "ws://127.0.0.1": "ws://127.0.0.1:80/mqtt", "wss://localhost/custom": "wss://localhost:443/custom"} {
		b, e := binding(object{"broker": input, "bridge_id": "unit"})
		if e != nil || mqttURL(b) != want {
			t.Fatalf("transport %s", input)
		}
	}
	for _, raw := range []string{`{"msgId":"a/b"}`, `{"msgId":"#"}`, `[]`} {
		if _, ok := parseCommand("safe", []byte(raw)); ok {
			t.Fatal("invalid route accepted")
		}
	}
	for _, u := range []string{
		"mqtt://user:private@localhost",
		"mqtt://localhost?token=test",
		"http://localhost",
		"wss://localhost/a/../b",
		"wss://localhost/./mqtt",
		"wss://localhost/a/%2e%2e/b",
		"wss://localhost/a/%2Fb",
		`wss://localhost/a\b`,
	} {
		if _, err := binding(object{"broker": u, "bridge_id": "unit"}); err == nil {
			t.Fatalf("invalid configuration accepted: %s", u)
		}
	}
}
func TestPersistentOperationFence(t *testing.T) {
	root := t.TempDir()
	b := Binding{Broker: "mqtt://local", BridgeID: "fixture"}
	req := command{Method: "POST", Path: "/api/services/switch/toggle", MsgID: "m1", OperationKey: "op", Body: object{"entity_id": "switch.test"}}
	c := New(root, nil)
	key, r := c.claim(b, req)
	if key == "" || r != nil {
		t.Fatal("claim")
	}
	c = New(root, nil)
	if _, r := c.claim(b, req); r == nil || r.Status != 409 {
		t.Fatal("pending operation accepted")
	}
	if !c.complete(key, outcome{Status: 200, Data: []any{}}) {
		t.Fatal("completion")
	}
	req.MsgID = "different"
	if _, r := c.claim(b, req); r == nil || r.Status != 200 {
		t.Fatal("completed operation not replayed")
	}
	req.Body = object{"entity_id": "switch.other"}
	if _, r := c.claim(b, req); r == nil || r.Error != "idempotency_conflict" {
		t.Fatal("conflicting operation accepted")
	}
}
