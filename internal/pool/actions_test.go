package pool

import (
	"math"
	"strings"
	"testing"
)

func TestDeviceActionValidation(t *testing.T) {
	for _, tc := range []struct {
		action string
		data   object
	}{
		{"number.set_value", object{"value": true}},
		{"number.set_value", object{"value": math.Inf(1)}},
		{"climate.set_temperature", object{"temperature": "17"}},
		{"climate.set_temperature", object{"temperature": 17, "target_temp_high": 28}},
		{"climate.set_temperature", object{"target_temp_high": 28}},
		{"climate.set_temperature", object{"target_temp_low": 28, "target_temp_high": 20}},
		{"climate.set_humidity", object{"humidity": 101}},
		{"climate.set_hvac_mode", object{"hvac_mode": []any{"cool"}}},
		{"select.select_option", object{}},
		{"valve.set_valve_position", object{"position": -1}},
		{"lock.unlock", object{"code": object{"entity_id": "all"}}},
		{"script.turn_on", object{"variables": object{"device_id": "other"}}},
		{"scene.apply", object{}},
		{"button.press", object{"target": "all"}},
		{"vacuum.send_command", object{"command": "arbitrary"}},
		{"switch.turn_on/../restart", object{}},
		{"switch.turn_on?x=y", object{}},
		{"switch.turn_on", object{"initiator": "user_direct"}},
	} {
		domain, service, _ := strings.Cut(tc.action, ".")
		id := domain + ".fixture"
		p, f := policyPool(policyTarget{id: id})
		tc.data["entity_id"] = id
		if _, err := p.Call(t.Context(), domain, service, tc.data, true); err == nil || f.posts != 0 {
			t.Errorf("accepted %s %v", tc.action, tc.data)
		}
	}
	p, f := policyPool(policyTarget{id: "lock.front"})
	ids := make([]string, 65)
	for i := range ids {
		ids[i] = "lock.front"
	}
	for _, id := range []any{ids, "lock.front,lock.other", "lock.front/../all", "all", []any{"lock.front", "lock.unknown"}} {
		if _, err := p.Call(t.Context(), "lock", "unlock", object{"entity_id": id}, false); err == nil || f.posts != 0 {
			t.Fatal("bad target accepted", id)
		}
	}
}

func TestCoreGasValveServices(t *testing.T) {
	catalog := Services()
	if _, exists := catalog["gas"]; exists || len(catalog) != 21 {
		t.Errorf("unexpected Core service domains: %d, gas=%v", len(catalog), exists)
	}
	if _, exists := obj(catalog["valve"])["open_valve"]; !exists {
		t.Error("missing valve.open_valve")
	}
	if CheckService("gas", "turn_on", object{"entity_id": "gas.line"}, false) == nil {
		t.Error("accepted nonexistent gas service")
	}
}

func TestIntegerDevicePercentages(t *testing.T) {
	for _, tc := range []struct{ domain, service, key, attribute, state string }{
		{"valve", "set_valve_position", "position", "current_position", "open"},
		{"climate", "set_humidity", "humidity", "humidity", "cool"},
	} {
		t.Run(tc.service, func(t *testing.T) {
			id := tc.domain + ".sample"
			p, f := policyPool(policyTarget{id: id, attrs: object{tc.attribute: 55.0}})
			f.returnState = tc.state
			body := object{"entity_id": id, tc.key: 55.5}
			if _, err := p.Call(t.Context(), tc.domain, tc.service, body, true); err == nil {
				t.Error("fractional preview accepted")
			}
			if _, err := p.PrepareControl(tc.domain, tc.service, body, false); err == nil || f.posts != 0 {
				t.Error("fractional request accepted for dispatch")
			}
			for _, value := range []any{55.0, 55} {
				body[tc.key] = value
				before := f.posts
				if _, err := p.Call(t.Context(), tc.domain, tc.service, body, true); err != nil || f.posts != before {
					t.Fatalf("preview: %v", err)
				}
				got, err := p.Call(t.Context(), tc.domain, tc.service, body, false)
				if err != nil || obj(got)["confirmed"] != true || f.posts != before+1 || f.posted[tc.key] != 55 {
					t.Fatalf("expected integer payload and confirmation: %v %v", f.posted, err)
				}
			}
		})
	}
}
