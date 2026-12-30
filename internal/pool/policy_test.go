package pool

import (
	"context"
	"strings"
	"testing"
	"time"
)

type policyTarget struct {
	id       string
	registry object // extra registry fields
	device   object // extra device fields
	attrs    object
	siblings []any // more registry rows on the same device
	platform string
}

func policyPool(v policyTarget) (*Pool, *fakeEngine) {
	platform := first(v.platform, "mqtt")
	row := object{"id": "registry-id", "entity_id": v.id, "device_id": "device", "config_entry_id": "account", "platform": platform}
	for k, x := range v.registry {
		row[k] = x
	}
	device := object{"id": "device", "name": "Plug", "config_entries": []any{"account"}}
	for k, x := range v.device {
		device[k] = x
	}
	attrs := object{"friendly_name": "Plug"}
	for k, x := range v.attrs {
		attrs[k] = x
	}
	f := &fakeEngine{returnState: "off", attrs: attrs, registry: append([]any{row}, v.siblings...), devices: []any{device},
		configs: []any{object{"entry_id": "account", "domain": platform, "state": "loaded"}}}
	p := newPool(f)
	p.ready, p.connected = true, true
	p.data = build(f.registry, f.devices, f.configs, []any{object{"entity_id": v.id, "state": "off", "attributes": attrs}}, "test")
	return p, f
}

func sibling(id string, extra object) object {
	out := object{"id": id, "entity_id": id, "device_id": "device", "config_entry_id": "account", "platform": "mqtt"}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func TestClimateAgentControl(t *testing.T) {
	const id = "climate.lumi_cn_2059318077_mcn02"
	for _, tc := range []struct {
		service, state string
		data           object
	}{
		{"set_temperature", "cool", object{"temperature": 17.0, "hvac_mode": "cool"}},
		{"set_temperature", "cool", object{"temperature": 23.5}},
		{"turn_on", "cool", object{}},
		{"turn_off", "off", object{}},
		{"set_hvac_mode", "cool", object{"hvac_mode": "cool"}},
		{"set_hvac_mode", "heat", object{"hvac_mode": "heat"}},
		{"set_hvac_mode", "dry", object{"hvac_mode": "dry"}},
		{"set_hvac_mode", "fan_only", object{"hvac_mode": "fan_only"}},
		{"set_hvac_mode", "auto", object{"hvac_mode": "auto"}},
		{"set_hvac_mode", "off", object{"hvac_mode": "off"}},
		{"set_fan_mode", "cool", object{"fan_mode": "low"}},
		{"set_swing_mode", "cool", object{"swing_mode": "vertical"}},
		{"set_preset_mode", "cool", object{"preset_mode": "sleep"}},
		{"set_humidity", "dry", object{"humidity": 55}},
	} {
		p, f := policyPool(policyTarget{id: id, device: object{"name": "格力-云佳空调伴侣", "model": "lumi.acpartner.mcn02"},
			attrs: object{"friendly_name": "Air Conditioner", "min_temp": 16, "max_temp": 30, "hvac_modes": []any{"cool", "heat", "dry", "fan_only", "auto", "off"},
				"fan_modes": []any{"low"}, "swing_modes": []any{"vertical"}, "preset_modes": []any{"sleep"}}})
		f.returnState = tc.state
		for k, v := range tc.data {
			if k != "hvac_mode" {
				f.attrs[k] = v
			}
		}
		args := object{"id": "device", "entity_id": id, "service": "climate." + tc.service, "data": tc.data}
		result, err := p.Do(t.Context(), "call", args)
		if err != nil || obj(result)["confirmed"] != true || f.posts != 1 || strings.Join(targetIDs(f.posted["entity_id"]), ",") != id {
			t.Errorf("%s %v: %v posts=%d", tc.service, tc.data, err, f.posts)
			continue
		}
		for k, v := range tc.data {
			if f.posted[k] != v {
				t.Errorf("%s lost %s: %v", tc.service, k, f.posted)
			}
		}
	}
}

// The registry, service and parameters determine the outcome. Names,
// sibling devices, heating modes and initiator metadata do not.
func TestDeviceActionsIgnoreRiskLabels(t *testing.T) {
	for _, tc := range []struct {
		action, state string
		data, attrs   object
	}{
		{"lock.unlock", "unlocked", object{}, nil},
		{"lock.open", "open", object{}, nil},
		{"climate.turn_on", "heat", object{}, object{"hvac_modes": []any{"heat", "off"}}},
		{"climate.set_temperature", "heat", object{"temperature": 40}, object{"temperature": 40}},
		{"climate.set_temperature", "heat_cool", object{"target_temp_low": 15, "target_temp_high": 31, "hvac_mode": "heat_cool"}, object{"target_temp_low": 15, "target_temp_high": 31}},
		{"number.set_value", "60", object{"value": 60}, object{"device_class": "temperature", "unit_of_measurement": "°C"}},
		{"select.select_option", "unlock", object{"option": "unlock"}, nil},
		{"fan.set_preset_mode", "on", object{"preset_mode": "heat"}, object{"preset_mode": "heat"}},
		{"humidifier.set_mode", "on", object{"mode": "加热"}, object{"mode": "加热"}},
		{"switch.turn_on", "on", object{}, nil},
		{"switch.turn_off", "off", object{}, nil},
		{"light.turn_on", "on", object{}, nil},
		{"cover.open_cover", "open", object{}, nil},
		{"media_player.media_play", "playing", object{}, nil},
		{"vacuum.start", "cleaning", object{}, nil},
		{"vacuum.return_to_base", "returning", object{}, nil},
		{"water_heater.turn_on", "eco", object{}, nil},
		{"water_heater.set_operation_mode", "heat", object{"operation_mode": "heat"}, nil},
		{"water_heater.set_temperature", "heat", object{"temperature": 55}, object{"temperature": 55}},
		{"valve.open_valve", "open", object{}, nil},
		{"valve.set_valve_position", "open", object{"position": 50}, object{"current_position": 50}},
		{"alarm_control_panel.alarm_disarm", "disarmed", object{}, nil},
		{"alarm_control_panel.alarm_arm_away", "armed_away", object{}, nil},
		{"script.turn_on", "on", object{}, nil},
		{"input_boolean.turn_on", "on", object{}, nil},
		{"input_number.set_value", "45", object{"value": 45}, nil},
		{"input_select.select_option", "heat", object{"option": "heat"}, nil},
	} {
		t.Run(tc.action, func(t *testing.T) {
			domain, service, _ := strings.Cut(tc.action, ".")
			id := domain + ".gas_heater"
			p, f := policyPool(policyTarget{id: id, attrs: tc.attrs, device: object{"name": "燃气 门锁 壁炉"}, siblings: []any{
				sibling("lock.hidden", object{"hidden_by": "user"}), sibling("water_heater.other", object{"disabled_by": "integration"}), sibling("valve.line", nil),
			}})
			f.returnState = tc.state
			tc.data["entity_id"] = id
			for _, marked := range []bool{false, true} {
				run, err := p.PrepareControl(domain, service, tc.data, marked)
				if err != nil {
					t.Fatal(err)
				}
				result, err := run(t.Context())
				if err != nil || obj(result)["confirmed"] != true {
					t.Fatalf("marked=%v result=%v err=%v", marked, result, err)
				}
			}
			if f.posts != 2 {
				t.Fatal(f.posts)
			}
		})
	}
}

func TestDeviceActionTransitions(t *testing.T) {
	for _, tc := range []struct{ action, from, to string }{
		{"select.select_next", "low", "heat"},
		{"select.select_previous", "heat", "low"},
		{"input_select.select_next", "normal", "unlock"},
		{"climate.toggle", "off", "heat"},
		{"button.press", "unknown", "2026-01-02T00:00:00Z"},
		{"input_button.press", "unknown", "2026-01-02T00:00:00Z"},
		{"scene.turn_on", "unknown", "2026-01-02T00:00:00Z"},
	} {
		domain, service, _ := strings.Cut(tc.action, ".")
		id := domain + ".fixture"
		p, f := policyPool(policyTarget{id: id, attrs: object{"options": []any{"normal", "heat", "unlock"}}})
		f.beforeState, f.returnState = tc.from, tc.to
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		result, err := p.Call(ctx, domain, service, object{"entity_id": id}, false)
		cancel()
		if err != nil || obj(result)["confirmed"] != true || f.posts != 1 {
			t.Errorf("%s: %v %v posts=%d", tc.action, result, err, f.posts)
		}
		f.posts = 0
		f.beforeState = tc.to
		if confirmed(Entity{State: tc.to}, Entity{Domain: domain, State: tc.to, Available: true}, service, object{"entity_id": id}) {
			t.Errorf("%s confirmed stale state", tc.action)
		}
	}
}

func TestBridgeSceneScope(t *testing.T) {
	// Lutron Caséta exposes a Smart Bridge scene with a last-activated
	// timestamp, but no list of the devices programmed into the scene.
	const id = "scene.evening"
	p, f := policyPool(policyTarget{id: id, platform: "lutron_caseta", device: object{"name": "Smart Bridge"}, attrs: object{"friendly_name": "Evening"}})
	f.beforeState, f.returnState = "unknown", "2026-12-30T12:00:00Z"
	body := object{"entity_id": id}
	result, err := p.Call(t.Context(), "scene", "turn_on", body, false)
	if err != nil || obj(result)["confirmed"] != true || f.posts != 1 || len(f.posted) != 1 || strings.Join(targetIDs(f.posted["entity_id"]), ",") != id {
		t.Fatalf("unexpected scene dispatch: %v %v", f.posted, err)
	}
	for _, change := range []object{{"hidden_by": "user"}, {"id": "reassigned"}, {"config_entry_id": "other"}} {
		run, err := p.PrepareControl("scene", "turn_on", body, false)
		if err != nil {
			t.Fatal(err)
		}
		row := obj(f.registry[0])
		for k, v := range change {
			old := row[k]
			row[k] = v
			if _, err = run(t.Context()); err == nil || f.posts != 1 {
				t.Fatalf("scene change %s not caught", k)
			}
			row[k] = old
		}
	}
}
