package pool

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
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

func refused(err error) bool {
	var f *config.Fault
	return errors.As(err, &f) && f.Code == ManualCode && f.Message == ManualMessage && f.Exit == 3
}

func sibling(id string, extra object) object {
	out := object{"id": id, "entity_id": id, "device_id": "device", "config_entry_id": "account", "platform": "mqtt"}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// Every action in the services table gets an explicit verdict for an agent.
// A new action fails here until somebody decides.
func TestAgentVerdictCoversEveryAction(t *testing.T) {
	restricted := words("lock.unlock lock.open climate.set_temperature climate.set_hvac_mode climate.set_fan_mode climate.set_preset_mode climate.set_swing_mode climate.set_humidity climate.turn_on climate.toggle")
	open := words("switch.turn_on switch.turn_off switch.toggle light.turn_on light.turn_off light.toggle fan.turn_on fan.turn_off fan.toggle fan.set_percentage fan.set_preset_mode fan.oscillate fan.set_direction " +
		"cover.open_cover cover.close_cover cover.stop_cover cover.set_cover_position cover.open_cover_tilt cover.close_cover_tilt cover.stop_cover_tilt cover.set_cover_tilt_position " +
		"climate.turn_off lock.lock humidifier.turn_on humidifier.turn_off humidifier.toggle humidifier.set_humidity humidifier.set_mode number.set_value select.select_option select.select_next select.select_previous " +
		"media_player.volume_set media_player.volume_mute media_player.volume_up media_player.volume_down media_player.media_play media_player.media_pause media_player.media_stop media_player.media_next_track media_player.media_previous_track")
	total := 0
	for domain, names := range services {
		for service := range names {
			total++
			action := domain + "." + service
			if restricted[action] == open[action] {
				t.Errorf("%s has no verdict", action)
				continue
			}
			p, f := policyPool(policyTarget{id: domain + ".plug"})
			for _, dry := range []bool{true, false} {
				ctx, cancel := context.WithCancel(t.Context())
				if !dry {
					cancel() // the verdict is wanted, not a readback
				}
				_, err := p.Call(ctx, domain, service, object{"entity_id": domain + ".plug"}, dry)
				cancel()
				if refused(err) != restricted[action] {
					t.Errorf("%s dry=%v: %v", action, dry, err)
				}
			}
			if f.posts != 0 {
				t.Errorf("%s reached the engine", action)
			}
			if _, err := p.PrepareControl(domain, service, object{"entity_id": domain + ".plug"}, false); refused(err) != restricted[action] {
				t.Errorf("%s prepared: %v", action, err)
			}
			// A person keeps the whole table.
			if _, err := p.Call(ByPerson(t.Context()), domain, service, object{"entity_id": domain + ".plug"}, true); err != nil {
				t.Errorf("%s refused to a person: %v", action, err)
			}
			if _, err := p.PrepareControl(domain, service, object{"entity_id": domain + ".plug"}, true); err != nil {
				t.Errorf("%s refused to a marked person: %v", action, err)
			}
		}
	}
	if total != len(restricted)+len(open) {
		t.Error("verdict list names an action that no longer exists")
	}
}

func TestAgentRefusalIgnoresSpelling(t *testing.T) {
	p, f := policyPool(policyTarget{id: "lock.plug"})
	for _, args := range []object{
		{"id": "lock.plug", "service": "unlock"},
		{"id": "device", "service": "unlock"},
		{"id": "device", "service": "lock.unlock"},
		{"entity_id": "lock.plug", "domain": "lock", "service": "open"},
		{"id": "lock.plug", "service": "unlock", "data": object{"code": "0000"}},
		{"id": "lock.plug", "service": "unlock", "dry_run": true},
	} {
		if _, err := p.Do(t.Context(), "call", args); !refused(err) {
			t.Errorf("%v: %v", args, err)
		}
	}
	// Another domain, spelling or claim in the arguments is not a way around.
	for _, args := range []object{
		{"id": "lock.plug", "domain": "switch", "service": "turn_on"},
		{"id": "lock.plug", "domain": "homeassistant", "service": "turn_on"},
		{"id": "lock.plug", "domain": "homeassistant", "service": "toggle"},
		{"id": "lock.plug", "service": "UNLOCK"},
		{"id": "lock.plug", "service": "unlock", "data": object{"initiator": "user_direct"}},
		{"id": "lock.plug", "service": "unlock", "data": object{"by_person": true}},
	} {
		if _, err := p.Do(t.Context(), "call", args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	for _, key := range []string{"initiator", "by_person", "source"} {
		if _, err := p.Do(t.Context(), "call", object{"id": "lock.plug", "service": "unlock", key: "user_direct"}); !refused(err) {
			t.Errorf("argument %s changed the verdict: %v", key, err)
		}
	}
	// One restricted target refuses the whole call.
	q, g := policyPool(policyTarget{id: "switch.plug", siblings: []any{sibling("switch.lamp", object{"device_id": "other", "name": "燃气阀"})}})
	g.devices = append(g.devices, object{"id": "other", "name": "Plug", "config_entries": []any{"account"}})
	q.data = build(g.registry, g.devices, g.configs, []any{object{"entity_id": "switch.plug", "state": "off"}, object{"entity_id": "switch.lamp", "state": "off"}}, "test")
	if _, err := q.Call(t.Context(), "switch", "turn_on", object{"entity_id": []any{"switch.plug", "switch.lamp"}}, false); !refused(err) {
		t.Error("mixed targets", err)
	}
	if f.posts+g.posts != 0 {
		t.Error("a refused action reached the engine")
	}
}

func TestAgentRecognizesHeatGasAndLocks(t *testing.T) {
	for name, v := range map[string]policyTarget{
		"entity name":         {id: "switch.plug", registry: object{"name": "Water Heater"}},
		"original name":       {id: "switch.plug", registry: object{"original_name": "加热"}},
		"entity id":           {id: "switch.kitchen_gas_valve"},
		"translation key":     {id: "switch.plug", registry: object{"translation_key": "heating"}},
		"shown name":          {id: "switch.plug", attrs: object{"friendly_name": "小厨宝 电热"}},
		"device name":         {id: "switch.plug", device: object{"name": "Plug", "name_by_user": "燃气灶"}},
		"light heat control":  {id: "light.heat_lamp"},
		"gas device class":    {id: "switch.plug", registry: object{"original_device_class": "gas"}},
		"device model id":     {id: "switch.plug", device: object{"model_id": "gas_valve"}},
		"device model":        {id: "switch.plug", device: object{"model": "Panel-Heater-2"}},
		"thermostat sibling":  {id: "switch.plug", siblings: []any{sibling("climate.plug", nil)}},
		"hidden sibling":      {id: "switch.plug", siblings: []any{sibling("climate.plug", object{"hidden_by": "user"})}},
		"disabled sibling":    {id: "switch.plug", siblings: []any{sibling("water_heater.plug", object{"disabled_by": "integration"})}},
		"valve sibling":       {id: "switch.plug", siblings: []any{sibling("valve.plug", nil)}},
		"lock sibling":        {id: "switch.plug", siblings: []any{sibling("lock.plug", nil)}},
		"lock name":           {id: "switch.plug", registry: object{"name": "远程开锁"}},
		"heater as fan":       {id: "fan.plug", registry: object{"name": "暖风机"}},
		"fan with heat mode":  {id: "fan.plug", attrs: object{"preset_modes": []any{"nature", "heat"}}},
		"gas shutter":         {id: "cover.plug", registry: object{"name": "Gas valve"}},
		"heating humidifier":  {id: "humidifier.plug", attrs: object{"mode": "加热"}},
		"lamp wraps a heater": {id: "light.plug", platform: "switch_as_x", registry: object{"name": "Heater"}},
	} {
		p, f := policyPool(v)
		domain, _, _ := strings.Cut(v.id, ".")
		on, off := "turn_on", "turn_off"
		if domain == "cover" {
			on, off = "open_cover", "close_cover"
		}
		if _, err := p.Call(t.Context(), domain, on, object{"entity_id": v.id}, false); !refused(err) {
			t.Errorf("%s switched on: %v", name, err)
		}
		if domain != "cover" {
			if _, err := p.Call(t.Context(), domain, "toggle", object{"entity_id": v.id}, true); !refused(err) {
				t.Errorf("%s toggled: %v", name, err)
			}
		}
		// Off stays available, except where off may mean unlocked.
		_, err := p.Call(t.Context(), domain, off, object{"entity_id": v.id}, true)
		if refused(err) != strings.HasPrefix(name, "lock ") {
			t.Errorf("%s switched off: %v", name, err)
		}
		if _, err := p.Call(ByPerson(t.Context()), domain, on, object{"entity_id": v.id}, true); err != nil {
			t.Errorf("%s refused to a person: %v", name, err)
		}
		if f.posts != 0 {
			t.Errorf("%s reached the engine", name)
		}
	}
}

func TestAgentSettingsOnHeatingEquipment(t *testing.T) {
	heater := object{"name": "Heater"}
	for name, c := range map[string]struct {
		v       policyTarget
		service string
		body    object
		refuse  bool
	}{
		"climate off mode":       {policyTarget{id: "climate.plug"}, "set_hvac_mode", object{"hvac_mode": "off"}, false},
		"climate heat mode":      {policyTarget{id: "climate.plug"}, "set_hvac_mode", object{"hvac_mode": "heat"}, true},
		"climate cool mode":      {policyTarget{id: "climate.plug"}, "set_hvac_mode", object{"hvac_mode": "cool"}, true},
		"climate combined":       {policyTarget{id: "climate.plug"}, "set_temperature", object{"temperature": 20.0, "hvac_mode": "off"}, true},
		"temperature unit":       {policyTarget{id: "number.plug", attrs: object{"unit_of_measurement": "°C"}}, "set_value", object{"value": 60.0}, true},
		"temperature class":      {policyTarget{id: "number.plug", attrs: object{"device_class": "temperature"}}, "set_value", object{"value": 60.0}, true},
		"plain number":           {policyTarget{id: "number.plug", attrs: object{"unit_of_measurement": "%"}}, "set_value", object{"value": 60.0}, false},
		"heater level":           {policyTarget{id: "number.plug", registry: heater}, "set_value", object{"value": 2.0}, true},
		"unlock option":          {policyTarget{id: "select.plug"}, "select_option", object{"option": "unlock"}, true},
		"cycle to unlock":        {policyTarget{id: "select.plug", attrs: object{"options": []any{"lock", "unlock"}}}, "select_next", object{}, true},
		"heat option":            {policyTarget{id: "select.plug"}, "select_option", object{"option": "制热"}, true},
		"plain option":           {policyTarget{id: "select.plug", attrs: object{"options": []any{"quiet", "heat"}}}, "select_option", object{"option": "quiet"}, false},
		"cycle into heat":        {policyTarget{id: "select.plug", attrs: object{"options": []any{"quiet", "heat"}}}, "select_next", object{"cycle": true}, true},
		"cycle plain":            {policyTarget{id: "select.plug", attrs: object{"options": []any{"quiet", "loud"}}}, "select_previous", object{"cycle": true}, false},
		"fan preset":             {policyTarget{id: "fan.plug"}, "set_preset_mode", object{"preset_mode": "Heat"}, true},
		"fan on with preset":     {policyTarget{id: "fan.plug"}, "turn_on", object{"preset_mode": "heat_low"}, true},
		"fan on plain":           {policyTarget{id: "fan.plug", attrs: object{"preset_modes": []any{"sleep"}}}, "turn_on", object{"preset_mode": "sleep"}, false},
		"humidifier mode":        {policyTarget{id: "humidifier.plug"}, "set_mode", object{"mode": "加热"}, true},
		"lamp on a heater":       {policyTarget{id: "light.plug", siblings: []any{sibling("climate.plug", nil)}}, "turn_on", object{"brightness_pct": 50.0}, false},
		"neighbour words":        {policyTarget{id: "switch.plug", registry: object{"name": "Theater lamp"}}, "turn_on", object{}, false},
		"child lock switch":      {policyTarget{id: "switch.plug", registry: object{"name": "Child lock"}}, "turn_on", object{}, false},
		"speaker on a heater":    {policyTarget{id: "media_player.plug", registry: heater}, "media_play", object{}, false},
		"heater valve shut half": {policyTarget{id: "cover.plug", registry: object{"name": "Gas"}}, "set_cover_position", object{"position": 50.0}, true},
	} {
		p, _ := policyPool(c.v)
		domain, _, _ := strings.Cut(c.v.id, ".")
		c.body["entity_id"] = c.v.id
		_, err := p.Call(t.Context(), domain, c.service, c.body, true)
		if c.refuse && !refused(err) || !c.refuse && err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// These domains have no supported action. The answer still names the way.
	p, _ := policyPool(policyTarget{id: "switch.plug", siblings: []any{sibling("water_heater.plug", nil), sibling("valve.plug", nil)}})
	for _, action := range []string{"water_heater.turn_on", "water_heater.set_temperature", "water_heater.set_operation_mode", "valve.open_valve", "valve.toggle"} {
		domain, service, _ := strings.Cut(action, ".")
		if _, err := p.Call(t.Context(), domain, service, object{"entity_id": domain + ".plug"}, false); !refused(err) {
			t.Errorf("%s: %v", action, err)
		}
		if _, err := p.Call(ByPerson(t.Context()), domain, service, object{"entity_id": domain + ".plug"}, false); err == nil || refused(err) {
			t.Errorf("the mark widened %s: %v", action, err)
		}
	}
}

// The cached pool can lag behind a rename or a device reconfiguration.
func TestAgentRefusalRechecksLiveRegistry(t *testing.T) {
	for name, change := range map[string]func(*fakeEngine){
		"renamed entity": func(f *fakeEngine) { obj(f.registry[0])["name"] = "热水器" },
		"renamed device": func(f *fakeEngine) { obj(f.devices[0])["name_by_user"] = "Heater" },
		"shown name":     func(f *fakeEngine) { f.attrs["friendly_name"] = "Gas valve" },
		"new sibling":    func(f *fakeEngine) { f.registry = append(f.registry, sibling("climate.plug", nil)) },
	} {
		for _, person := range []bool{false, true} {
			p, f := policyPool(policyTarget{id: "switch.plug"})
			execute, err := p.PrepareControl("switch", "turn_on", object{"entity_id": "switch.plug"}, person)
			if err != nil {
				t.Fatal(name, err)
			}
			change(f)
			f.returnState = "on"
			_, err = execute(t.Context())
			if person && (err != nil || f.posts != 1) || !person && (!refused(err) || f.posts != 0) {
				t.Errorf("%s person=%v: %v, %d posts", name, person, err, f.posts)
			}
		}
	}
	// The live read has no sibling states. A gas reading seen earlier still counts.
	p, f := policyPool(policyTarget{id: "switch.plug", siblings: []any{sibling("sensor.usage", nil)}})
	p.data = build(f.registry, f.devices, f.configs, []any{object{"entity_id": "switch.plug", "state": "off"},
		object{"entity_id": "sensor.usage", "state": "1", "attributes": object{"device_class": "gas"}}}, "test")
	if _, err := p.Call(t.Context(), "switch", "turn_on", object{"entity_id": "switch.plug"}, false); !refused(err) || f.posts != 0 {
		t.Error("gas meter device switched on", err)
	}
}

// The mark lifts the new refusals only. Target and argument checks remain.
func TestPersonKeepsOtherChecks(t *testing.T) {
	p, f := policyPool(policyTarget{id: "lock.plug", siblings: []any{sibling("lock.hidden", object{"hidden_by": "user"})}})
	for _, body := range []object{{"entity_id": "lock.hidden"}, {"entity_id": "all"}, {"entity_id": "lock.plug", "area_id": "all"}, {"entity_id": "lock.plug", "initiator": "user_direct"}} {
		if _, err := p.PrepareControl("lock", "unlock", body, true); err == nil {
			t.Error("accepted", body)
		}
	}
	if _, err := p.PrepareControl("homeassistant", "restart", object{"entity_id": "lock.plug"}, true); err == nil {
		t.Error("service outside the table")
	}
	f.returnState = "unlocked"
	if _, err := p.Call(ByPerson(t.Context()), "lock", "unlock", object{"entity_id": "lock.plug"}, false); err != nil || f.posts != 1 {
		t.Error("person could not unlock", err)
	}
}
