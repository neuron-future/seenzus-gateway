package pool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

type fakeEngine struct {
	posts                      int
	beforeState, returnState   string
	history                    []any
	registry, devices, configs []any
	attrs                      object
	posted                     object
}

func (f *fakeEngine) Watch(context.Context, func(string, map[string]any)) {}
func (f *fakeEngine) WS(_ context.Context, typ string, _ map[string]any) (any, error) {
	switch typ {
	case "config/entity_registry/list":
		return f.registry, nil
	case "config/device_registry/list":
		return f.devices, nil
	case "config_entries/get":
		return f.configs, nil
	}
	return []any{}, nil
}
func (f *fakeEngine) REST(_ context.Context, method, path string, body any) (any, error) {
	if method == "POST" {
		f.posts++
		f.posted = obj(body)
		return []any{}, nil
	}
	if strings.HasPrefix(path, "/api/history/") {
		if f.history != nil {
			return f.history, nil
		}
		return []any{[]any{object{"entity_id": "switch.first", "state": "on"}, object{"entity_id": "person.user", "state": "away"}}}, nil
	}
	attrs := f.attrs
	if attrs == nil {
		attrs = object{"friendly_name": "Switch", "secret": true}
	}
	state := f.returnState
	if f.posts == 0 && f.beforeState != "" {
		state = f.beforeState
	}
	return object{"entity_id": strings.TrimPrefix(path, "/api/states/"), "state": state, "attributes": attrs}, nil
}
func fixturePool() (*Pool, *fakeEngine) {
	registry, states, devices, configs := []any{}, []any{}, []any{}, []any{}
	for _, s := range []string{"first", "second"} {
		configs = append(configs, object{"entry_id": s, "domain": "mqtt", "title": "My Account", "state": "loaded", "data": object{"password": "sensitive-value"}})
		devices = append(devices, object{"id": s, "name": "Switch", "config_entries": []any{s}})
	}
	configs = append(configs, object{"entry_id": "faulty", "domain": "mqtt", "state": "setup_error"}, object{"entry_id": "system", "domain": "backup", "state": "loaded"})
	add := func(id, device, account string, extra object) {
		r := object{"id": id, "entity_id": id, "device_id": device, "config_entry_id": account, "platform": "mqtt"}
		for k, v := range extra {
			r[k] = v
		}
		registry = append(registry, r)
		states = append(states, object{"entity_id": id, "state": "off", "attributes": object{"friendly_name": id, "credential": "sensitive-value"}})
	}
	add("switch.first", "first", "first", nil)
	add("switch.second", "second", "second", nil)
	for _, id := range []string{"sensor.backup_last", "backup.last", "person.foo", "conversation.chat", "sun.sun", "zone.home", "sensor.seenzus_mqtt_bridge_connection", "binary_sensor.savanai_bridge_online", "update.core", "input_text.helper"} {
		add(id, "first", "first", nil)
	}
	add("sensor.technical", "first", "first", object{"entity_category": "diagnostic"})
	add("switch.hidden", "first", "first", object{"hidden_by": "user"})
	add("sensor.orphan", "", "first", nil)
	add("switch.mismatch", "first", "second", nil)
	add("switch.foreign", "first", "first", object{"platform": "other"})
	f := &fakeEngine{returnState: "on", registry: registry, devices: devices, configs: configs}
	p := newPool(f)
	p.ready = true
	p.connected = true
	p.data = build(registry, devices, configs, states, "2026.12.2")
	return p, f
}
func (p *Pool) event(kind string, data object) { p.watchEvent(0, kind, data) }

type watchFixture struct {
	*fakeEngine
	dial           chan func(string, object)
	duringSnapshot func()
}

func (f *watchFixture) Watch(ctx context.Context, event func(string, object)) {
	select {
	case f.dial <- event:
	case <-ctx.Done():
		return
	}
	<-ctx.Done()
	// A delayed callback from the old socket must be ignored even here.
	event("connected", nil)
}
func (f *watchFixture) REST(_ context.Context, _, path string, _ any) (any, error) {
	if path == "/api/config" {
		if f.duringSnapshot != nil {
			f.duringSnapshot()
		}
		return object{"version": "2026.12.2"}, nil
	}
	return []any{}, nil
}

func TestRestartBarrierRequiresNewSubscriptionAndSnapshot(t *testing.T) {
	for _, step := range []string{"no subscription", "fresh", "reconnect during snapshot", "disconnect during confirmation", "wrong version"} {
		t.Run(step, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			f := &watchFixture{fakeEngine: &fakeEngine{}, dial: make(chan func(string, object))}
			p := newPool(f)
			joined := make(chan struct{})
			go func() { defer close(joined); p.watch(ctx) }()
			defer func() { stop(); <-joined }()
			dial := func() func(string, object) {
				select {
				case cb := <-f.dial:
					return cb
				case <-ctx.Done():
					t.Fatal(ctx.Err())
					return nil
				}
			}
			old := dial()
			old("connected", nil)
			// The old engine reconnects during Compose, before the target ID check.
			old("disconnected", nil)
			old("connected", nil)
			if err := p.refresh(ctx); err != nil || p.EngineVersion() == "" {
				t.Fatal("old snapshot", err)
			}
			var current func(string, object)
			attempt, cancel := context.WithCancel(ctx)
			defer cancel()
			done := make(chan error, 1)
			want := "2026.12.2"
			if step == "wrong version" {
				want = "2026.12.3"
			}
			go func() {
				done <- p.VerifyRestart(attempt, want, func() error {
					if step == "disconnect during confirmation" {
						current("disconnected", nil)
					}
					return nil
				})
			}()
			current = dial() // The previous watcher has returned. No new auth yet.
			old("connected", nil)
			old("state_changed", object{"entity_id": "switch.stale"})
			if err := p.refresh(ctx); err != nil || p.EngineVersion() != "" {
				t.Fatal("old watcher published a snapshot", err)
			}
			if step == "no subscription" {
				cancel()
				if err := <-done; err != context.Canceled {
					t.Fatal("accepted old subscription", err)
				}
				return
			}
			current("connected", nil)
			old("disconnected", nil)
			if step == "reconnect during snapshot" {
				f.duringSnapshot = func() { current("disconnected", nil); current("connected", nil) }
				if err := p.refresh(ctx); err != nil || p.EngineVersion() != "" {
					t.Fatal("cross-connection snapshot", err)
				}
				f.duringSnapshot = nil
			}
			if err := p.refresh(ctx); err != nil {
				t.Fatal(err)
			}
			err := <-done
			expectFailure := step == "disconnect during confirmation" || step == "wrong version"
			if (err != nil) != expectFailure || ctx.Err() != nil {
				t.Fatal("unexpected subscription result", err)
			}
		})
	}
}

func TestPasswordTextExcludedFromSnapshotEventsAndHistory(t *testing.T) {
	const id = "text.fixture"
	row := func(mode, value string) object {
		attrs := object{}
		if mode != "" {
			attrs["mode"] = mode
		}
		return object{"entity_id": id, "state": value, "attributes": attrs}
	}
	reg := object{"entity_id": id, "device_id": "d", "config_entry_id": "a", "platform": "mqtt"}
	buildText := func(s object) dataset {
		return build([]any{reg}, []any{object{"id": "d", "config_entries": []any{"a"}}}, []any{object{"entry_id": "a", "domain": "mqtt", "state": "loaded"}}, []any{s}, "test")
	}
	plain, secret, missing := row("text", "visible"), row("password", "protected-value"), row("", "unlabelled-value")
	for _, r := range []object{secret, missing} {
		d := buildText(r)
		if len(d.entities) != 0 || len(d.devices) != 0 {
			t.Fatal("private text entered startup snapshot")
		}
	}
	reg["capabilities"] = object{"mode": "password"}
	if len(buildText(plain).entities) != 0 {
		t.Fatal("private registry mode ignored")
	}
	delete(reg, "capabilities")
	f := &fakeEngine{history: []any{[]any{plain, secret, missing}}}
	p := newPool(f)
	p.event("connected", nil)
	p.ready = true
	p.data = buildText(plain)
	h, err := p.Do(context.Background(), "history", object{"id": id})
	if err != nil {
		t.Fatal(err)
	}
	rows := h.([][]object)
	if len(rows) != 1 || len(rows[0]) != 1 || rows[0][0]["state"] != "visible" {
		t.Fatal("private history escaped")
	}
	p.event("state_changed", object{"entity_id": id, "old_state": plain, "new_state": secret})
	if s, _ := p.View(); len(s.Devices) != 0 {
		t.Fatal("password transition reached connector snapshot")
	}
	if _, err = p.Do(context.Background(), "get", object{"id": id}); err == nil {
		t.Fatal("password transition still readable")
	}
	p.event("state_changed", object{"entity_id": id, "old_state": secret, "new_state": missing})
	if p.pending[id] != nil {
		t.Fatal("private text retained during synchronization")
	}
}
func TestPoolOwnershipAndAlerts(t *testing.T) {
	p, _ := fixturePool()
	v, _ := p.View()
	if len(v.Devices) != 2 || len(p.data.entities) != 2 || len(p.data.alerts) != 1 || p.data.alerts[0].State != "setup_error" {
		t.Fatal("incorrect registry projection")
	}
	for _, d := range v.Devices {
		if len(d.Entities) != 1 || d.IntegrationInstanceID != d.ID || d.Entities[0].ID != "switch."+d.ID {
			t.Fatal("account association lost")
		}
	}
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), "sensitive-value") {
		t.Fatal("private metadata included")
	}
	value, e := p.Do(context.Background(), "list", object{"fields": "id,name,online", "integration": "first"})
	if e != nil || len(value.([]any)) != 1 || len(value.([]any)[0].(object)) != 3 {
		t.Fatal("projection/filters")
	}
	old := v.Devices[0].Entities[0]
	p.event("state_changed", object{"entity_id": "switch.first", "new_state": object{"state": "on"}})
	next, _ := p.entity("switch.first")
	if old.State != "off" || next.State != "on" {
		t.Fatal("mutable snapshot")
	}
	p.event("disconnected", nil)
	if _, e = p.Do(context.Background(), "list", nil); e == nil {
		t.Fatal("stale pool exposed")
	}
}
func TestDeviceControlAndHistoryAreScoped(t *testing.T) {
	p, f := fixturePool()
	ctx := context.Background()
	bad := []object{{"entity_id": "all"}, {"entity_id": []any{"switch.first", "switch.unknown"}}, {"entity_id": "switch.first", "device_id": "second"}, {"entity_id": "switch.first", "target": object{"entity_id": "switch.second"}}, {"entity_id": "switch.first", "area_id": "all"}}
	for _, v := range bad {
		if _, err := p.Call(ctx, "switch", "turn_on", v, false); err == nil {
			t.Fatal("accepted indirect target")
		}
	}
	v := object{"id": "switch.first", "domain": "switch", "service": "turn_on", "dry_run": true}
	if _, e := p.Do(ctx, "call", v); e != nil || f.posts != 0 {
		t.Fatal("dry-run issued call")
	}
	v["dry_run"] = false
	r, e := p.Do(ctx, "call", v)
	if e != nil || f.posts != 1 || r.(object)["confirmed"] != true {
		t.Fatal("missing readback")
	}
	got, e := p.Do(ctx, "history", object{"id": "first"})
	if e != nil {
		t.Fatal(e)
	}
	rows := got.([][]object)
	if len(rows) != 1 || len(rows[0]) != 1 || rows[0][0]["entity_id"] != "switch.first" {
		t.Fatal("history exposed out-of-pool entity")
	}
	p.event("state_changed", object{"entity_id": "switch.first", "new_state": object{"state": "off", "attributes": object{"entity_id": []any{"switch.hidden"}}}})
	if _, err := p.Call(ctx, "switch", "turn_on", object{"entity_id": "switch.first"}, false); err == nil || f.posts != 1 {
		t.Fatal("group forwarded")
	}
}

func TestLightEffectReadback(t *testing.T) {
	e := Entity{ID: "light.fixture", Domain: "light"}
	request := object{"entity_id": e.ID, "effect": "pulse"}
	current := withState(e, object{"state": "on", "attributes": object{"effect": "pulse"}})
	if !confirmed(e, current, "turn_on", request) {
		t.Fatal("matching effect was discarded")
	}
	current = withState(e, object{"state": "on", "attributes": object{"effect": "steady"}})
	if confirmed(e, current, "turn_on", request) {
		t.Fatal("wrong effect confirmed")
	}
}

func TestRefuseLiveRegistryDriftBeforeDispatch(t *testing.T) {
	for _, which := range []string{"registry", "missing_registry_id", "device", "source", "source_disabled", "hidden", "group"} {
		t.Run(which, func(t *testing.T) {
			p, f := fixturePool()
			row := obj(f.registry[0])
			switch which {
			case "registry":
				row["id"] = "replacement"
			case "missing_registry_id":
				row["unique_id"] = row["id"]
				delete(row, "id")
			case "device":
				row["device_id"] = "second"
				obj(f.devices[1])["config_entries"] = []any{"first", "second"}
			case "source":
				row["config_entry_id"] = "second"
				obj(f.devices[0])["config_entries"] = []any{"first", "second"}
			case "source_disabled":
				obj(f.configs[0])["disabled_by"] = "user"
			case "hidden":
				row["hidden_by"] = "user"
			case "group":
				f.attrs = object{"entity_id": []any{"switch.second"}}
			}
			_, err := p.Do(context.Background(), "call", object{"id": "first", "service": "switch.turn_on"})
			if err == nil || f.posts != 0 {
				t.Fatal("dispatched after ownership or eligibility changed", which)
			}
		})
	}
}

type delayedControlRead struct {
	*fakeEngine
	delay time.Duration
	reads int
}

func (f *delayedControlRead) REST(ctx context.Context, method, path string, body any) (any, error) {
	if method == "GET" {
		f.reads++
		time.Sleep(f.delay)
	}
	return f.fakeEngine.REST(ctx, method, path, body)
}

func TestServiceGuardAfterReservationAndRead(t *testing.T) {
	for _, mode := range []string{"lock", "live read", "valid"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, f := fixturePool()
				slow := &delayedControlRead{fakeEngine: f}
				p.engine = slow
				run, err := p.PrepareControl("switch", "turn_on", object{"entity_id": "switch.first"}, false)
				if err != nil {
					t.Fatal(err)
				}
				release, err := p.lockTargets(t.Context(), []string{"switch.first"})
				if err != nil {
					t.Fatal(err)
				}
				if mode == "live read" {
					slow.delay = 2 * time.Second
				}
				until := time.Now().Add(time.Second)
				// Simulate a wall deadline while the context is still valid.
				ctx := engine.WithServiceGuard(t.Context(), func() bool { return time.Now().Before(until) })
				done := make(chan error, 1)
				go func() { _, err := run(ctx); done <- err }()
				synctest.Wait()
				if mode == "lock" {
					time.Sleep(2 * time.Second)
				}
				release()
				err = <-done
				if mode == "valid" {
					if err != nil || f.posts != 1 {
						t.Fatal("valid control rejected")
					}
				} else if err != context.Canceled || slow.reads != 1 || f.posts != 0 || ctx.Err() != nil {
					t.Fatal("expired control reached service", err, slow.reads, f.posts)
				}
			})
		})
	}
}

func TestOverlappingControlReservations(t *testing.T) {
	p, f := fixturePool()
	release, err := p.lockTargets(context.Background(), []string{"switch.first", "switch.second"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = p.Call(ctx, "switch", "turn_on", object{"entity_id": "switch.second"}, false)
	if err != context.DeadlineExceeded || f.posts != 0 {
		t.Fatal("overlapping target escaped serialization", err)
	}
	release()
	if _, err = p.Call(context.Background(), "switch", "turn_on", object{"entity_id": "switch.second"}, false); err != nil || f.posts != 1 {
		t.Fatal(err)
	}
}

func TestMiredConvertedAndConfirmedInKelvin(t *testing.T) {
	p, f := fixturePool()
	const id = "light.first"
	obj(f.registry[0])["entity_id"] = id
	p.data = build(f.registry, f.devices, f.configs, []any{object{"entity_id": id, "state": "on"}}, "test")
	f.attrs = object{"color_temp_kelvin": 3002}
	body := object{"entity_id": id, "color_temp": 333}
	if _, err := p.Call(context.Background(), "light", "turn_on", body, false); err != nil {
		t.Fatal(err)
	}
	if f.posts != 1 || f.posted["color_temp_kelvin"] != 3003 || f.posted["color_temp"] != nil || body["color_temp_kelvin"] != nil {
		t.Fatal("incorrect conversion")
	}
	for _, bad := range []object{{"entity_id": id, "color_temp": 0}, {"entity_id": id, "color_temp": 333, "color_temp_kelvin": 3003}} {
		if _, err := p.Call(context.Background(), "light", "turn_on", bad, false); err == nil || f.posts != 1 {
			t.Fatal("invalid color temperature dispatched")
		}
	}
}

func TestPreparedControlRejectsReassignmentDuringClaim(t *testing.T) {
	p, f := fixturePool()
	execute, err := p.PrepareControl("switch", "turn_on", object{"entity_id": "switch.first"}, false)
	if err != nil {
		t.Fatal(err)
	}
	obj(f.registry[0])["id"] = "new-registration"
	e := p.data.entities["switch.first"]
	e.StableID = "new-registration"
	e.registryID = e.StableID
	p.data.entities[e.ID] = e
	if _, err = execute(context.Background()); err == nil || f.posts != 0 {
		t.Fatal("old command reached replacement")
	}
}

func TestControlReadbackIsNotServiceEvidence(t *testing.T) {
	p, f := fixturePool()
	f.returnState = "on"
	execute, err := p.PrepareControl("switch", "turn_on", object{"entity_id": "switch.first"}, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := execute(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rows, ok := obj(raw)["states"].([]object)
	events, hasEvents := obj(raw)["service_changes"].([]object)
	if !ok || !hasEvents || len(rows) != 1 || len(events) != 0 || obj(raw)["confirmed"] != true {
		t.Fatal("readback attributed to an empty service response")
	}
}

func TestSnapshotGeneration(t *testing.T) {
	p, _ := fixturePool()
	first, _ := p.View()
	p.event("state_changed", object{"entity_id": "switch.first", "new_state": object{"state": "on"}})
	changed, _ := p.View()
	if !changed.Ready || changed.Generation != first.Generation {
		t.Fatal("ordinary state change retired generation")
	}
	p.invalidate(false)
	invalid, _ := p.View()
	if invalid.Ready || invalid.Generation <= changed.Generation {
		t.Fatal("lost invalidation")
	}
	p.event("connected", nil)
	next, _ := p.View()
	if next.Generation <= invalid.Generation {
		t.Fatal("missing subscription generation")
	}
	raw, err := json.Marshal(next)
	if err != nil || strings.Contains(string(raw), "Generation") {
		t.Fatal("generation leaked into JSON")
	}
}

// The old REST request can finish after both replacement and authentication.
// Its result must not make the new subscription ready.
func TestRestartDiscardsInFlightSnapshot(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	f := &watchFixture{fakeEngine: &fakeEngine{}, dial: make(chan func(string, object))}
	p := newPool(f)
	joined := make(chan struct{})
	go func() { defer close(joined); p.watch(ctx) }()
	defer func() { stop(); <-joined }()
	dial := func() func(string, object) {
		select {
		case cb := <-f.dial:
			return cb
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return nil
		}
	}
	old := dial()
	old("connected", nil)
	result := make(chan error, 1)
	f.duringSnapshot = func() {
		go func() { result <- p.VerifyRestart(ctx, "2026.12.2", nil) }()
		fresh := dial()
		fresh("connected", nil)
		old("connected", nil)
	}
	if err := p.refresh(ctx); err != nil || p.EngineVersion() != "" {
		t.Fatal("stale request made new connection ready", err)
	}
	f.duringSnapshot = nil
	if err := p.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}
