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
	p.data = build(f.registry, f.devices, f.configs, []any{object{"entity_id": first, "state": "off"}, object{"entity_id": second, "state": "off"}}, "test")
	f.returnState = "on"
	return p, f
}

func TestSinglePressRestrictedBatch(t *testing.T) {
	for _, action := range []string{"switch.turn_on", "switch.toggle", "lock.unlock", "lock.open", "climate.turn_on", "climate.set_temperature"} {
		domain, service, _ := strings.Cut(action, ".")
		a, b := domain+".first", domain+".second"
		for name, targets := range map[string]any{
			"first": []any{b, a}, "last": []string{a, b}, "duplicate": []any{b, b}, "repeated-mixed": []any{a, b, a},
		} {
			t.Run(action+"/"+name, func(t *testing.T) {
				p, f := pressPool(domain)
				body := object{"entity_id": targets}
				if service == "set_temperature" {
					body["temperature"] = 22.0
				}
				for _, dry := range []bool{true, false} {
					if _, err := p.Call(ByPerson(t.Context()), domain, service, body, dry); !refused(err) || f.posts != 0 {
						t.Fatalf("dry=%v err=%v mock_engine_posts=%d", dry, err, f.posts)
					}
				}
				if run, err := p.PrepareControl(domain, service, body, true); !refused(err) || run != nil || f.posts != 0 {
					t.Fatalf("prepare err=%v mock_engine_posts=%d", err, f.posts)
				}
			})
		}
	}
}

func TestSinglePressAllowedTargets(t *testing.T) {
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

func TestSinglePressLateRisk(t *testing.T) {
	for _, idx := range []int{0, 1} {
		p, f := fixturePool()
		run, err := p.PrepareControl("switch", "turn_on", object{"entity_id": []string{"switch.first", "switch.second"}}, true)
		if err != nil {
			t.Fatal(err)
		}
		obj(f.registry[idx])["name"] = "热水器"
		receipt, err := run(t.Context())
		if !refused(err) || obj(receipt)["rejected"] != true || f.posts != 0 {
			t.Errorf("changed target %d: %v %v posts=%d", idx, receipt, err, f.posts)
		}
	}
}

func TestSinglePressIndirectAndAmbiguous(t *testing.T) {
	for _, key := range []string{"entity_id", "children", "group_members", "entity_ids", "members"} {
		p, f := policyPool(policyTarget{id: "switch.gas", attrs: object{key: []any{"switch.one", "switch.two"}}})
		if _, err := p.Call(ByPerson(t.Context()), "switch", "turn_on", object{"entity_id": "switch.gas"}, true); !refused(err) {
			t.Errorf("%s: %v", key, err)
		}
		if f.posts != 0 {
			t.Fatal("group dispatched")
		}
	}
	p, f := pressPool("switch")
	for _, target := range []any{nil, "", "all", "group.space", "switch.first,switch.second", []any{}, []any{nil}, []any{"switch.second", nil}, []any{[]any{"switch.second"}}, []any{"switch.second", "switch.unknown"}} {
		if _, err := p.Call(ByPerson(t.Context()), "switch", "turn_on", object{"entity_id": target}, false); err == nil {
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
	if _, err := same.Do(ByPerson(t.Context()), "call", object{"id": "device", "service": "switch.turn_on", "dry_run": true}); err == nil {
		t.Error("ambiguous device alias")
	}
	if _, err := same.Call(ByPerson(t.Context()), "switch", "turn_on", object{"entity_id": []any{"switch.gas", "switch.other"}}, true); !refused(err) {
		t.Errorf("two controls on one device: %v", err)
	}
	if f.posts != 0 {
		t.Fatal("ambiguous target reached engine")
	}
}

func TestSinglePressTargetBecomesGroup(t *testing.T) {
	p, f := pressPool("switch")
	run, err := p.PrepareControl("switch", "turn_on", object{"entity_id": "switch.second"}, true)
	if err != nil {
		t.Fatal(err)
	}
	f.attrs = object{"group_members": []any{"switch.first", "switch.second"}}
	receipt, err := run(t.Context())
	if !refused(err) || obj(receipt)["rejected"] != true || f.posts != 0 {
		t.Fatalf("group passed live validation: %v %v posts=%d", receipt, err, f.posts)
	}
}

func TestSinglePressRiskFoundByRefresh(t *testing.T) {
	p, f := fixturePool()
	run, err := p.PrepareControl("switch", "turn_on", object{"entity_id": []string{"switch.first", "switch.second"}}, true)
	if err != nil {
		t.Fatal(err)
	}
	// A pool refresh can see a sibling gas sensor whose state is absent
	// from the live check of only the selected controls.
	e := p.data.entities["switch.second"]
	e.risk |= riskHeat
	p.data.entities[e.ID] = e
	if _, err := run(t.Context()); !refused(err) || f.posts != 0 {
		t.Fatalf("cached risk lost: err=%v posts=%d", err, f.posts)
	}
}
