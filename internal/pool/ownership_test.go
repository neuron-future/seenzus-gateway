package pool

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestExclusiveDevicesUsesFullRegistry(t *testing.T) {
	devices, entities, states := []any{}, []any{}, []any{}
	configs := []any{
		object{"entry_id": "a", "domain": "mqtt", "state": "loaded"},
		object{"entry_id": "hidden-owner", "domain": "mqtt", "state": "loaded", "disabled_by": "user"},
	}
	for _, device := range []string{"only", "shared", "conflict", "hidden"} {
		owners := []any{"a"}
		if device == "shared" {
			owners = append(owners, "hidden-owner")
		}
		devices = append(devices, object{"id": device, "config_entries": owners})
		if device != "hidden" {
			entities = append(entities, object{"entity_id": "switch." + device, "platform": "mqtt", "config_entry_id": "a", "device_id": device})
			states = append(states, object{"entity_id": "switch." + device, "state": "off"})
		}
	}
	entities = append(entities, object{"device_id": "conflict", "config_entry_id": "hidden-owner", "hidden_by": "user"})
	p := newPool(nil)
	p.data = build(entities, devices, configs, states, "test")
	p.ready = true
	s, _ := p.View()
	if ids, known := s.ExclusiveDevices("a"); !known || !slices.Equal(ids, []string{"only"}) || len(s.Devices) != 3 {
		t.Fatal("incorrect ownership", ids, known)
	}
	if _, found := s.Owners["hidden"]; !found {
		t.Fatal("missing raw registry member for re-add protection")
	}
	if b, err := json.Marshal(s); err != nil || strings.Contains(string(b), "hidden-owner") || strings.Contains(string(b), "Owners") {
		t.Fatal("internal attribution escaped")
	}
	p.AfterRemoval()
	s, _ = p.View()
	if _, known := s.ExclusiveDevices("a"); known || s.Owners != nil {
		t.Fatal("stale snapshot after removal")
	}
	for _, rows := range []any{nil, []any{nil}, append(devices, devices[0])} {
		if deviceOwners(rows, entities) != nil {
			t.Fatal("malformed registry used as evidence")
		}
	}
}

func TestRegistryObserverAfterRefresh(t *testing.T) {
	f := &watchFixture{fakeEngine: &fakeEngine{devices: []any{}, registry: []any{}, configs: []any{}}}
	p := newPool(f)
	p.connected = true
	calls := 0
	p.OnRegistry = func(owners DeviceOwners) {
		s, _ := p.View()
		if !s.Ready || owners == nil {
			t.Fatal("callback before synchronized view")
		}
		calls++
	}
	for range 2 {
		if err := p.refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	f.duringSnapshot = p.AfterRemoval
	if err := p.refresh(t.Context()); err != nil || calls != 2 {
		t.Fatal("lost or stale refresh", calls, err)
	}
}
