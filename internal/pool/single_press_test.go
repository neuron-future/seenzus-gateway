package pool

import (
	"strings"
	"testing"
)

func pressPool(domain string) (*Pool, *fakeEngine) {
	first, second := domain+".first", domain+".second"
	p, f := policyPool(policyTarget{id: first, siblings: []any{sibling(second, object{"device_id": "other"})}})
	f.devices = append(f.devices, object{"id": "other", "name": "Panel", "config_entries": []any{"account"}})
	if domain == "switch" {
		obj(f.registry[1])["name"] = "燃气阀"
	}
	if domain == "climate" {
		obj(f.registry[1])["name"] = "壁炉"
	}
	p.data = build(f.registry, f.devices, f.configs, []any{object{"entity_id": first, "state": "off"}, object{"entity_id": second, "state": "off"}}, "test")
	f.returnState = "on"
	return p, f
}

func TestControlBatchIgnoresRiskLabels(t *testing.T) {
	for _, action := range []string{"switch.turn_on", "lock.unlock", "climate.turn_on"} {
		domain, service, _ := strings.Cut(action, ".")
		p, f := pressPool(domain)
		f.returnState = map[string]string{"lock": "unlocked", "switch": "on", "climate": "heat"}[domain]
		for _, marked := range []bool{false, true} {
			body := object{"entity_id": []any{domain + ".second", domain + ".first", domain + ".second"}}
			run, err := p.PrepareControl(domain, service, body, marked)
			if err != nil {
				t.Fatal(action, err)
			}
			obj(f.registry[0])["name"] = "热水器"
			if _, err := run(t.Context()); err != nil || len(targetIDs(f.posted["entity_id"])) != 2 {
				t.Fatalf("%s: %v posts=%v", action, err, f.posted)
			}
		}
		if f.posts != 2 {
			t.Fatalf("%s posts=%d", action, f.posts)
		}
	}
}

func TestExplicitControlAllowedTargets(t *testing.T) {
	for _, c := range []struct {
		action, state string
		targets       any
		person        bool
	}{
		{"switch.turn_on", "on", "switch.second", true},
		{"switch.turn_on", "on", []any{"switch.second"}, true},
		{"lock.unlock", "unlocked", "lock.second", true},
		{"climate.turn_on", "cool", "climate.first", true},
		{"switch.turn_off", "off", []any{"switch.first", "switch.second"}, true},
		{"lock.lock", "locked", []any{"lock.first", "lock.second"}, false},
		{"climate.turn_off", "off", []string{"climate.first", "climate.second"}, false},
	} {
		domain, service, _ := strings.Cut(c.action, ".")
		p, f := pressPool(domain)
		f.returnState = c.state
		run, err := p.PrepareControl(domain, service, object{"entity_id": c.targets}, c.person)
		if err != nil {
			t.Fatal(c.action, err)
		}
		if _, err = run(t.Context()); err != nil || f.posts != 1 {
			t.Errorf("%s: %v posts=%d", c.action, err, f.posts)
		}
	}
	for _, person := range []bool{false, true} {
		p, f := fixturePool()
		run, err := p.PrepareControl("switch", "turn_on", object{"entity_id": []any{"switch.first", "switch.second", "switch.first"}}, person)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = run(t.Context()); err != nil || f.posts != 1 || len(targetIDs(f.posted["entity_id"])) != 2 {
			t.Errorf("ordinary batch: %v posts=%d", err, f.posts)
		}
	}
}

func TestExplicitControlIndirectAndAmbiguous(t *testing.T) {
	for _, key := range []string{"entity_id", "children", "group_members", "entity_ids", "members"} {
		p, f := policyPool(policyTarget{id: "switch.gas", attrs: object{key: []any{"switch.one", "switch.two"}}})
		if _, err := p.Call(t.Context(), "switch", "turn_on", object{"entity_id": "switch.gas"}, true); err == nil {
			t.Errorf("%s: %v", key, err)
		}
		if f.posts != 0 {
			t.Fatal("group dispatched")
		}
	}
	p, f := pressPool("switch")
	for _, target := range []any{nil, "", "all", "group.space", "switch.first,switch.second", []any{}, []any{nil}, []any{"switch.second", nil}, []any{[]any{"switch.second"}}, []any{"switch.second", "switch.unknown"}} {
		if _, err := p.Call(t.Context(), "switch", "turn_on", object{"entity_id": target}, false); err == nil {
			t.Errorf("accepted %v", target)
		}
	}
	for _, domain := range []string{"scene", "script", "automation", "group"} {
		if _, err := p.PrepareControl(domain, "turn_on", object{"entity_id": domain + ".room"}, true); err == nil {
			t.Error(domain)
		}
	}
	same, engine := policyPool(policyTarget{id: "switch.gas", siblings: []any{sibling("switch.other", nil)}})
	same.data = build(engine.registry, engine.devices, engine.configs, []any{object{"entity_id": "switch.gas", "state": "off"}, object{"entity_id": "switch.other", "state": "off"}}, "test")
	if _, err := same.Do(t.Context(), "call", object{"id": "device", "service": "switch.turn_on", "dry_run": true}); err == nil {
		t.Error("ambiguous device alias")
	}
	if _, err := same.Call(t.Context(), "switch", "turn_on", object{"entity_id": []any{"switch.gas", "switch.other"}}, true); err != nil {
		t.Errorf("two controls on one device: %v", err)
	}
	if f.posts != 0 {
		t.Fatal("ambiguous target reached engine")
	}
}

func TestExplicitControlTargetBecomesGroup(t *testing.T) {
	p, f := pressPool("switch")
	run, err := p.PrepareControl("switch", "turn_on", object{"entity_id": "switch.second"}, true)
	if err != nil {
		t.Fatal(err)
	}
	f.attrs = object{"group_members": []any{"switch.first", "switch.second"}}
	receipt, err := run(t.Context())
	if err == nil || obj(receipt)["rejected"] != true || f.posts != 0 {
		t.Fatalf("group passed live validation: %v %v posts=%d", receipt, err, f.posts)
	}
}
