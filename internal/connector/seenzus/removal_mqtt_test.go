package seenzus

import (
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

func TestCatalogRemovalMQTTContinuity(t *testing.T) {
	h := newCatalogHarness(t)
	check := func(tagged bool, ids ...string) {
		t.Helper()
		s := removalSnapshot(ids...)
		for i := range s.Devices {
			d := &s.Devices[i]
			d.Entities = []pool.Entity{{ID: "light." + d.ID, DeviceID: d.ID, State: "on", Available: true}}
		}
		h.p.replace(s)
		v, _ := h.c.mqttPool(h.b).View()
		out := catalog(h.b, v, "startup_snapshot", "")
		entries := out["devices"].([]object)
		if !v.Ready || out["isComplete"] != true || len(entries) != len(ids) || out["entityCount"] != len(ids) {
			t.Fatal("HTTPS filtered the MQTT catalog")
		}
		for _, entry := range entries {
			if (entry["instanceId"] != nil) != (tagged && entry["deviceId"] != "new") {
				t.Fatal("incorrect catalog identity while HTTPS unavailable")
			}
		}
		for _, d := range v.Devices {
			wantTag := tagged && d.ID != "new"
			row := state(h.b, d.Entities[0], "ha_state_changed", "")
			if row["state"] != "on" || (row["instanceId"] != nil) != wantTag || (row["deviceId"] != nil) != wantTag ||
				wantTag && (row["instanceId"] != d.InstanceID || row["deviceId"] != d.ID) {
				t.Fatal("normal MQTT state lost or incorrectly tagged")
			}
		}
	}
	check(false, "d1", "d2", "d3")
	h.round(0, "", 0, nil)
	check(false, "d1", "d2", "d3")
	h.round(1, "baseline", 503, nil)
	h.restart()
	check(false, "d1", "d2", "d3", "new")
	h.round(1, "baseline", 413, nil)
	check(false, "d1", "d2", "d3", "new")
	h.epoch = uuid()
	h.p.replace(removalSnapshot("d1", "d2", "d3"))
	h.round(1, "baseline", 200, nil)
	check(true, "d1", "d2", "d3", "new")
	h.round(2, "snapshot", 403, nil)
	h.restart()
	check(true, "d1", "d2", "d3", "new")
}

func TestCatalogRemovalMQTTOnlyProtectsRemovedIDs(t *testing.T) {
	h := newCatalogHarness(t)
	h.round(1, "baseline", 200, nil)
	h.remove()
	h.round(2, "integration_removed", 200, nil)
	h.restart()
	h.p.replace(removalSnapshot("d1", "d3", "new"))
	v, _ := h.c.mqttPool(h.b).View()
	if len(v.Devices) != 2 || v.Devices[0].ID != "d3" || v.Devices[1].ID != "new" {
		t.Fatal("expected only the explicitly removed ID to be held")
	}
	h.round(3, "snapshot", 200, nil)
	v, _ = h.c.mqttPool(h.b).View()
	if len(v.Devices) != 3 || v.Devices[0].InstanceID == "" {
		t.Fatal("new instance not released")
	}
}
