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
