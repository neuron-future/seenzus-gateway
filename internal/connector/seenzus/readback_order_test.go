package seenzus

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

// Replace the pool immediately before or after the readback View takes
// its lock. A subsequent generation lookup would see the replacement.
type rebuildingPool struct {
	*readbackFixture
	views, at int
	before    bool
	next      pool.Snapshot
}

func (p *rebuildingPool) View() (pool.Snapshot, <-chan struct{}) {
	p.views++
	if p.views == p.at && p.before {
		p.replace(p.next)
	}
	v, changed := p.syncFixturePool.View()
	if p.views == p.at && !p.before {
		p.replace(p.next)
	}
	return v, changed
}

func TestMQTTAtomicCommandView(t *testing.T) {
	for _, tc := range []string{"get", "service", "service-rebuilt", "service-unready", "service-removed"} {
		t.Run(tc, func(t *testing.T) {
			v := fixtureSnapshot(1)
			v.Generation = 7
			e := &v.Devices[0].Entities[0]
			e.ID, e.Domain, e.State = "switch.fixture", "switch", "off"
			base := &syncFixturePool{view: v, changed: make(chan struct{})}
			next := fixtureSnapshot(1)
			next.Generation = v.Generation + 1
			next.Devices[0].Entities[0] = *e
			p := &rebuildingPool{readbackFixture: &readbackFixture{syncFixturePool: base, observed: *e}, at: 2, next: next}
			p.observed.State = "on"
			c := &Connector{pool: p, root: t.TempDir()}
			req := command{Method: "POST", Path: "/api/services/switch/turn_on", MsgID: "cmd", Body: object{"entity_id": e.ID}}
			want := "on"
			switch tc {
			case "get":
				req.Method, req.Path, p.at, want = "GET", "/api/states/"+e.ID, 1, "off"
			case "service-rebuilt":
				p.before = true
			case "service-unready":
				p.before, p.next = true, pool.Snapshot{}
			case "service-removed":
				p.before, p.next = true, pool.Snapshot{Ready: true, Generation: v.Generation}
			}
			r := c.dispatch(t.Context(), Binding{Broker: "mqtt://localhost", BridgeID: "fixture"}, req)
			if r.Status != 200 || p.views != p.at {
				t.Fatalf("status=%d views=%d, want 200 and %d", r.Status, p.views, p.at)
			}
			if p.before {
				if len(r.states) != 0 {
					t.Fatal("projected a previous service response onto a replacement or missing target")
				}
				return
			}
			if len(r.states) != 1 || r.states[0].State != want || r.stateGeneration != v.Generation {
				t.Fatal("entity and generation did not come from one snapshot")
			}
			pub := &sessionPublisher{connector: c, client: &syncClient{}, stateGate: make(chan struct{}, 1)}
			if pub.sendStateInGeneration(t.Context(), r.states[0], "command", req.MsgID, &r.stateGeneration) != nil {
				t.Fatal("published an old command state after replacement")
			}
		})
	}
}

func TestMQTTFirstReadyCatalogAfterCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := fixtureSnapshot(1)
		p := &syncFixturePool{view: first, changed: make(chan struct{})}
		m := &syncClient{base: "fixture"}
		pub := &sessionPublisher{connector: &Connector{pool: p}, client: m, topics: topics{base: m.base}, stateGate: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		e := first.Devices[0].Entities[0]
		e.State = "22"
		if !pub.sendStateInGeneration(ctx, e, "command", "early", &first.Generation).wait(ctx) {
			t.Fatal("initial command failed")
		}
		checkStates(t, m.take(), 1, 1, "command", "early")
		p.replace(pool.Snapshot{})
		next := fixtureSnapshot(1)
		next.Devices[0].Entities[0].State = "23"
		p.replace(next)
		go pub.syncPool(ctx)
		got := m.take()
		if len(got) != 2 || got[1].data["state"] != "23" {
			t.Fatal("first catalog did not restore the new generation")
		}
		checkCatalog(t, got[0], "startup_snapshot", "")
		checkStates(t, got[1:], 1, 0, "startup_snapshot", "")
	})
}

func TestMQTTNewerEventCapturedBeforeCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &syncFixturePool{view: fixtureSnapshot(1), changed: make(chan struct{})}
		m := &syncClient{base: "fixture"}
		pub := &sessionPublisher{connector: &Connector{pool: p}, client: m, topics: topics{base: m.base}, stateGate: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go pub.syncPool(ctx)
		m.take()
		hold := &syncToken{done: make(chan struct{})}
		m.setHook(func(e publication) mqtt.Token {
			if e.topic == "catalog" {
				return hold
			}
			return nil
		})
		next := fixtureSnapshot(1)
		next.Devices[0].Name = "updated"
		event := &next.Devices[0].Entities[0]
		event.State, event.LastUpdated = "23", "2026-12-16T17:01:02.000000002Z"
		p.replace(next)
		if got := m.take(); len(got) != 1 || got[0].topic != "catalog" {
			t.Fatal("catalog not held")
		}
		rest := *event
		rest.State, rest.LastUpdated = "22", "2026-12-17T01:01:02.000000001+08:00"
		if !pub.sendState(ctx, rest, "command", "earlier").wait(ctx) {
			t.Fatal("readback failed")
		}
		checkStates(t, m.take(), 1, 1, "command", "earlier")
		close(hold.done)
		got := m.take()
		checkStates(t, got, 1, 1, "ha_state_changed", "")
		if got[0].data["state"] != "23" || pub.committed[event.ID].entity.State != "23" {
			t.Fatal("newer event lost")
		}
	})
}

func TestMQTTConcurrentServiceReadbackOrder(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		v := fixtureSnapshot(1)
		e := &v.Devices[0].Entities[0]
		e.ID, e.Domain, e.State = "switch.fixture", "switch", "off"
		p := &readbackFixture{syncFixturePool: &syncFixturePool{view: v, changed: make(chan struct{})}, observed: *e}
		c := &Connector{pool: p, root: root}
		b := Binding{Broker: "mqtt://localhost", BridgeID: "test", TopicRoot: "fixture"}
		m := &syncClient{base: routes(b).base}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go c.sessionWithClient(ctx, b, func(*mqtt.ClientOptions) mqtt.Client { return m })
		m.take()
		hold := &syncToken{done: make(chan struct{})}
		m.setHook(func(e publication) mqtt.Token {
			if e.topic == "result/older" {
				return hold
			}
			return nil
		})
		send := func(id, state, updated string) *syncMessage {
			p.observed.State, p.observed.LastUpdated = state, updated
			raw, err := json.Marshal(object{"method": "POST", "path": "/api/services/switch/turn_" + state, "msgId": id, "body": object{"entity_id": e.ID}})
			if err != nil {
				t.Fatal(err)
			}
			msg := &syncMessage{topic: m.base + "/command/" + id, data: raw}
			m.handler(m, msg)
			return msg
		}
		older := send("older", "on", "2026-12-16T17:01:02Z")
		if got := m.take(); len(got) != 1 || got[0].topic != "result/older" || got[0].data["success"] != true || older.acked.Load() {
			t.Fatal("older result not held")
		}
		newer := send("newer", "off", "2026-12-16T17:01:03Z")
		got := m.take()
		if len(got) != 2 || got[0].topic != "result/newer" || got[0].data["success"] != true || !newer.acked.Load() || got[1].data["state"] != "off" {
			t.Fatal("newer result or readback missing")
		}
		checkStates(t, got[1:], 1, 1, "command", "newer")
		time.Sleep(time.Millisecond)
		close(hold.done)
		if len(m.take()) != 0 || !older.acked.Load() {
			t.Fatal("late readback overwrote newer state or blocked result acknowledgement")
		}
	})
}

func TestMQTTReadbackUndatedOrdering(t *testing.T) {
	const (
		t2    = "2026-12-17T01:01:02+08:00"
		t3    = "2026-12-16T17:01:03Z"
		equal = "2026-12-17T01:01:03+08:00"
		t4    = "2026-12-16T17:01:03.000000001Z"
	)
	for _, via := range []string{"readback", "diff"} {
		t.Run(via, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := &syncClient{}
				pub := &sessionPublisher{client: m, stateGate: make(chan struct{}, 1)}
				e := pool.Entity{ID: "switch.fixture", State: "on"}
				view := stateSnapshot{generation: 3, hasSeq: true}
				send := func(op, updated string, changed bool, want sendDecision) {
					t.Helper()
					e.LastUpdated = updated
					source := "command"
					if op == "diff" {
						source = "ha_state_changed"
					}
					j := pub.stateJob(t.Context(), op, view, stateDiff{entity: e, stateChanged: changed}, source, "")
					if got := pub.send(t.Context(), j); got != want {
						t.Fatalf("%s %q state=%s got %v want %v", op, updated, e.State, got, want)
					}
					if want == admitted {
						if !j.wait(t.Context()) || len(m.take()) != 1 {
							t.Fatal("missing admission")
						}
						prev := pub.committed[e.ID]
						if prev.entity.LastUpdated != updated || prev.entity.State != e.State || prev.source != source || prev.generation != view.generation {
							t.Fatal("incorrect last observation", prev)
						}
					} else if len(m.take()) != 0 {
						t.Fatal("skipped state published")
					}
				}
				send("readback", t3, true, admitted)
				e.State = "off"
				send("readback", "", true, admitted)
				send("readback", "invalid", true, admitted)
				seq := pub.stateSeq.Load()
				e.State = "on"
				view.capturedSeq = seq
				send(via, t2, true, skipped)
				send("full", t2, true, skipped)
				if pub.stateSeq.Load() != seq || pub.committed[e.ID].entity.State != "off" {
					t.Fatal("stale observation changed committed state")
				}
				// Equal or unknown event times still use the most recent local sequence and source.
				view.capturedSeq = seq - 1
				for _, stamp := range []string{equal, "", "bad"} {
					send("diff", stamp, true, skipped)
				}
				view.capturedSeq = seq
				send("diff", equal, false, skipped)
				send(via, equal, true, admitted)
				e.State = "off"
				send("readback", "", true, admitted)
				view.capturedSeq = 0
				send("diff", t4, false, admitted)
				send("readback", "invalid", true, admitted)
				send("readback", t3, true, skipped)
				// Before the next catalog, neither the old generation's time nor its sequence may block the replacement.
				view.generation++
				send("diff", t2, true, admitted)
				send("readback", "", true, admitted)
				send("readback", t3, true, admitted)
			})
		})
	}
}

func TestMQTTReadbackFreshnessFallback(t *testing.T) {
	const stamp = "2026-12-16T17:01:02Z"
	for _, tc := range []struct {
		updated    string
		generation uint64
		skip       bool
	}{
		{"2026-12-16T17:01:01Z", 1, true},
		{"2026-12-16T17:01:01Z", 2, false},
		{"2026-12-17T01:01:02+08:00", 1, false},
		{"", 1, false},
		{"invalid", 1, false},
	} {
		e := pool.Entity{ID: "switch.fixture", State: "on", LastUpdated: stamp}
		prev := committedState{generation: 1, entity: e, seq: 5, source: "command"}
		pub := &sessionPublisher{client: &syncClient{}, stateGate: make(chan struct{}, 1), committed: map[string]committedState{e.ID: prev}}
		e.State, e.LastUpdated = "off", tc.updated
		s := stateSnapshot{generation: tc.generation, hasSeq: true, capturedSeq: 4}
		if tc.generation == 1 && !pub.superseded(&s, stateDiff{entity: e, stateChanged: true}, true) {
			t.Fatal("missing sequence fallback for older, equal or invalid HA timestamp")
		}
		j := pub.stateJob(t.Context(), "readback", s, stateDiff{entity: e}, "command", "test")
		state := pub.send(t.Context(), j)
		if tc.skip {
			if state != skipped || pub.committed[e.ID].seq != prev.seq || pub.committed[e.ID].entity.State != "on" {
				t.Fatal("stale readback changed committed state")
			}
		} else if state != admitted || !j.wait(t.Context()) || pub.committed[e.ID].entity.State != "off" {
			t.Fatalf("rejected valid readback %+v", tc)
		}
	}
}
