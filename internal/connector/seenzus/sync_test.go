package seenzus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

func fixtureSnapshot(n int) pool.Snapshot {
	s := pool.Snapshot{Ready: true, EngineVersion: "fixture"}
	for i := 0; i < n; i++ {
		if i%39 == 0 {
			s.Devices = append(s.Devices, pool.Device{ID: fmt.Sprintf("d%02d", i/39), Name: "Room",
				Sources: []pool.Source{{ID: "a", Domain: "fixture", Title: "Test"}, {ID: "b"}}})
		}
		d := &s.Devices[len(s.Devices)-1]
		d.Entities = append(d.Entities, pool.Entity{
			ID: fmt.Sprintf("sensor.test%03d", i), Name: "Temperature", DeviceID: d.ID, Domain: "sensor",
			State: "21", Available: true, Attributes: object{"device_class": "temperature", "unit_of_measurement": "C", "icon": "mdi:thermometer"},
		})
	}
	return s
}

func TestCatalogStructureDigest(t *testing.T) {
	original := fixtureSnapshot(538)
	want := catalogStructureDigest(original)
	if len(want) != 64 {
		t.Fatal("missing SHA-256")
	}
	s := fixtureSnapshot(538)
	e := &s.Devices[0].Entities[0]
	e.State, e.LastUpdated, e.LastChanged = "22", "later", "recent"
	e.Attributes["brightness"] = 123
	slices.Reverse(s.Devices[0].Entities)
	slices.Reverse(s.Devices[0].Sources)
	slices.Reverse(s.Devices)
	if catalogStructureDigest(s) != want || s.Devices[0].ID != "d13" || s.Devices[13].Entities[0].ID != "sensor.test038" || s.Devices[13].Sources[0].ID != "b" {
		t.Fatal("ordering or non-catalog data affected digest, or view mutated")
	}
	base := catalogStructureDigest(fixtureSnapshot(2))
	for name, change := range map[string]func(*pool.Device, *pool.Entity){
		"device":        func(d *pool.Device, _ *pool.Entity) { d.ID += "x" },
		"name":          func(d *pool.Device, _ *pool.Entity) { d.Name += "x" },
		"area":          func(d *pool.Device, _ *pool.Entity) { d.AreaID = "a" },
		"manufacturer":  func(d *pool.Device, _ *pool.Entity) { d.Manufacturer = "maker" },
		"model":         func(d *pool.Device, _ *pool.Entity) { d.Model = "model" },
		"model id":      func(d *pool.Device, _ *pool.Entity) { d.ModelID = "m" },
		"via":           func(d *pool.Device, _ *pool.Entity) { d.ViaDeviceID = "parent" },
		"source id":     func(d *pool.Device, _ *pool.Entity) { d.Sources[0].ID = "new" },
		"source title":  func(d *pool.Device, _ *pool.Entity) { d.Sources[0].Title = "new" },
		"source domain": func(d *pool.Device, _ *pool.Entity) { d.Sources[0].Domain = "other" },
		"entity":        func(_ *pool.Device, e *pool.Entity) { e.ID += "x" },
		"entity name":   func(_ *pool.Device, e *pool.Entity) { e.Name += "x" },
		"entity area":   func(_ *pool.Device, e *pool.Entity) { e.AreaID = "b" },
		"domain":        func(_ *pool.Device, e *pool.Entity) { e.Domain = "light" },
		"entity device": func(_ *pool.Device, e *pool.Entity) { e.DeviceID = "x" },
		"stable":        func(_ *pool.Device, e *pool.Entity) { e.StableID = "x" },
		"feature":       func(_ *pool.Device, e *pool.Entity) { e.MainFeature = true },
		"availability":  func(_ *pool.Device, e *pool.Entity) { e.Available = false },
		"class":         func(_ *pool.Device, e *pool.Entity) { e.Attributes["device_class"] = "humidity" },
		"unit":          func(_ *pool.Device, e *pool.Entity) { e.Attributes["unit_of_measurement"] = "F" },
		"icon":          func(_ *pool.Device, e *pool.Entity) { e.Attributes["icon"] = "new" },
	} {
		v := fixtureSnapshot(2)
		change(&v.Devices[0], &v.Devices[0].Entities[0])
		if catalogStructureDigest(v) == base {
			t.Error("missed", name)
		}
	}
	a, b := fixtureSnapshot(2), fixtureSnapshot(2)
	a.Devices[0].Manufacturer, a.Devices[0].Model = "a", "bc"
	b.Devices[0].Manufacturer, b.Devices[0].Model = "ab", "c"
	if catalogStructureDigest(a) == catalogStructureDigest(b) {
		t.Fatal("field boundary collision")
	}
	a, b = fixtureSnapshot(2), fixtureSnapshot(2)
	a.Ready = false
	b.EngineVersion = "other"
	if catalogStructureDigest(a) == base || catalogStructureDigest(b) == base || catalogStructureDigest(fixtureSnapshot(1)) == base {
		t.Fatal("missed readiness, version or removal")
	}
	a, b = fixtureSnapshot(2), fixtureSnapshot(2)
	delete(a.Devices[0].Entities[0].Attributes, "icon")
	b.Devices[0].Entities[0].Attributes["icon"] = nil
	if catalogStructureDigest(a) == catalogStructureDigest(b) {
		t.Fatal("missing and null attributes conflated")
	}
}

// The test drives the production subscription and session workers. Only MQTT
// transport and the immutable pool snapshots are simulated.
type syncFixturePool struct {
	devicePool
	mu      sync.Mutex
	view    pool.Snapshot
	changed chan struct{}
}

func (p *syncFixturePool) View() (pool.Snapshot, <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.view, p.changed
}

func (p *syncFixturePool) replace(s pool.Snapshot) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.replaceLocked(s)
}
func (p *syncFixturePool) replaceLocked(s pool.Snapshot) {
	s.Generation = max(s.Generation, p.view.Generation)
	if p.view.Ready && !s.Ready {
		s.Generation++
	}
	close(p.changed)
	p.changed = make(chan struct{})
	p.view = s
}

func (p *syncFixturePool) Do(_ context.Context, action string, args object) (any, error) {
	v, _ := p.View()
	if action == "get" && v.Ready && args["id"] == v.Devices[0].Entities[0].ID {
		return v.Devices[0].Entities[0], nil
	}
	return nil, unavailable()
}

type syncToken struct {
	mqtt.Token
	done chan struct{}
	err  error
}

func (t *syncToken) Done() <-chan struct{}          { return t.done }
func (t *syncToken) Error() error                   { return t.err }
func (t *syncToken) WaitTimeout(time.Duration) bool { return true }
func completedToken() *syncToken {
	t := &syncToken{done: make(chan struct{})}
	close(t.done)
	return t
}

type syncMessage struct {
	mqtt.Message
	topic string
	data  []byte
	acked atomic.Bool
}

func (m *syncMessage) Topic() string   { return m.topic }
func (m *syncMessage) Payload() []byte { return m.data }
func (m *syncMessage) Retained() bool  { return false }
func (m *syncMessage) Ack()            { m.acked.Store(true) }

type publication struct {
	topic    string
	qos      byte
	retained bool
	data     object
}

type syncClient struct {
	mqtt.Client
	handler mqtt.MessageHandler
	base    string
	mu      sync.Mutex
	events  []publication
	hook    func(publication) mqtt.Token
	closed  atomic.Bool
}

func (m *syncClient) Connect() mqtt.Token    { return completedToken() }
func (m *syncClient) Disconnect(uint)        { m.closed.Store(true) }
func (m *syncClient) IsConnectionOpen() bool { return !m.closed.Load() }
func (m *syncClient) Subscribe(_ string, _ byte, h mqtt.MessageHandler) mqtt.Token {
	m.handler = h
	return completedToken()
}
func (m *syncClient) Publish(topic string, qos byte, retained bool, payload any) mqtt.Token {
	raw := payload.([]byte)
	event := publication{topic: strings.TrimPrefix(topic, m.base+"/"), qos: qos, retained: retained}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &event.data); err != nil {
			panic(err)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, event)
	if m.hook != nil {
		if token := m.hook(event); token != nil {
			return token
		}
	}
	return completedToken()
}
func (m *syncClient) setHook(hook func(publication) mqtt.Token) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hook = hook
}

func (m *syncClient) take() []publication {
	synctest.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	events := m.events
	m.events = nil
	return events
}
func (m *syncClient) get(id, path string) *syncMessage {
	raw, _ := json.Marshal(object{"method": "GET", "path": path, "msgId": id})
	msg := &syncMessage{topic: m.base + "/command/" + id, data: raw}
	m.handler(m, msg)
	synctest.Wait()
	return msg
}

func testSyncSession(t *testing.T, initial pool.Snapshot, test func(*testing.T, *syncClient, *syncFixturePool, *Connector)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		p := &syncFixturePool{view: initial, changed: make(chan struct{})}
		c := &Connector{pool: p}
		b := Binding{Broker: "mqtt://localhost", TopicRoot: "fixture", BridgeID: "fixture"}
		m := &syncClient{base: routes(b).base}
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.sessionWithClient(ctx, b, func(opts *mqtt.ClientOptions) mqtt.Client {
				if opts.WriteTimeout != 4*time.Second || opts.ConnectTimeout != 4*time.Second || opts.KeepAlive != 30 {
					t.Error("unexpected WAN options")
				}
				return m
			})
		}()
		defer func() {
			cancel()
			synctest.Wait()
			select {
			case <-done:
			default:
				t.Error("session workers did not drain")
			}
			if !m.closed.Load() {
				t.Error("client not disconnected")
			}
		}()
		synctest.Wait()
		test(t, m, p, c)
	})
}

func checkCatalog(t *testing.T, event publication, source, id string) {
	t.Helper()
	if event.topic != "catalog" || event.qos != 1 || !event.retained || event.data["source"] != source || str(event.data["correlationMsgId"]) != id || event.data["isComplete"] != true {
		t.Fatalf("expected retained %s catalog for %q, got %s source=%v", source, id, event.topic, event.data["source"])
	}
}

func checkStates(t *testing.T, events []publication, n int, qos byte, source, id string) {
	t.Helper()
	if len(events) != n {
		t.Fatalf("expected %d %s states, got %d events", n, source, len(events))
	}
	seen := map[string]bool{}
	for _, event := range events {
		entity := str(event.data["entityId"])
		if entity == "" || seen[entity] || event.topic != "state/"+entity || event.qos != qos || event.retained || event.data["source"] != source || str(event.data["correlationMsgId"]) != id {
			t.Fatalf("unexpected %s event for %q: topic=%s qos=%d source=%v", source, id, event.topic, event.qos, event.data["source"])
		}
		seen[entity] = true
	}
}

func TestMQTTCatalogFirstAndDiffs(t *testing.T) {
	testSyncSession(t, fixtureSnapshot(538), func(t *testing.T, m *syncClient, p *syncFixturePool, c *Connector) {
		first := m.take()
		if len(first) != 14 || first[0].topic != "presence" || c.synced.Load() != 14 {
			t.Fatal("expected presence, catalog, first batch", len(first))
		}
		checkCatalog(t, first[1], "startup_snapshot", "")
		all := first[2:]
		for i := 1; i <= 44; i++ {
			time.Sleep(74 * time.Millisecond)
			if len(m.take()) != 0 {
				t.Fatal("batch pause too short")
			}
			time.Sleep(time.Millisecond)
			batch := m.take()
			if len(batch) != min(12, 538-i*12) {
				t.Fatal("incorrect batch size", i, len(batch))
			}
			all = append(all, batch...)
		}
		checkStates(t, all, 538, 0, "startup_snapshot", "")
		v := fixtureSnapshot(538)
		v.Devices[0].Entities[0].State = "22"
		p.replace(v)
		events := m.take()
		checkStates(t, events, 1, 1, "ha_state_changed", "")
		if events[0].data["state"] != "22" {
			t.Fatal("missing changed value")
		}

		// Hold the first wave just before a scheduled heartbeat. No later
		// wave can start until the last token in this one has completed.
		time.Sleep(26*time.Second + 200*time.Millisecond)
		barrier := &syncToken{done: make(chan struct{})}
		m.setHook(func(e publication) mqtt.Token {
			if e.topic == "state/sensor.test003" {
				return barrier
			}
			return nil
		})
		v = fixtureSnapshot(538)
		for i := range v.Devices {
			for j := range v.Devices[i].Entities {
				v.Devices[i].Entities[j].State = "23"
			}
		}
		p.replace(v)
		wave := m.take()
		checkStates(t, wave, 4, 1, "ha_state_changed", "")
		time.Sleep(500 * time.Millisecond)
		beat := m.take()
		if len(beat) != 1 || beat[0].topic != "presence" || beat[0].data["status"] != "online" || !beat[0].retained || beat[0].qos != 1 {
			t.Fatal("heartbeat starved or exceeded window")
		}
		close(barrier.done)
		checkStates(t, append(wave, m.take()...), 538, 1, "ha_state_changed", "")
	})
}

func TestMQTTCatalogTransitions(t *testing.T) {
	initial := fixtureSnapshot(1)
	initial.Devices[0].Entities[0].State = "on"
	testSyncSession(t, initial, func(t *testing.T, m *syncClient, p *syncFixturePool, c *Connector) {
		m.take()
		for _, key := range []string{"availability", "restored", "add", "remove", "name", "device_class", "unit_of_measurement", "icon", "version"} {
			v := fixtureSnapshot(1)
			switch key {
			case "availability":
				v.Devices[0].Entities[0].State = "unavailable"
				v.Devices[0].Entities[0].Available = false
			case "restored":
				v.Devices[0].Entities[0].State = "on"
			case "add":
				v = fixtureSnapshot(2)
			case "name":
				v.Devices[0].Name = "new"
			case "device_class", "unit_of_measurement", "icon":
				v.Devices[0].Entities[0].Attributes[key] = "new"
			case "version":
				v.EngineVersion = "updated"
			}
			p.replace(v)
			events := m.take()
			if len(events) == 0 {
				t.Fatal("missing update", key)
			}
			checkCatalog(t, events[0], "registry_update", "")
			if events[0].data["entityCount"] != float64(len(v.Devices[0].Entities)) {
				t.Fatal("wrong topology", key)
			}
		}
		p.replace(pool.Snapshot{})
		events := m.take()
		if len(events) != 1 || events[0].topic != "catalog" || !events[0].retained || events[0].data != nil || events[0].qos != 1 || c.synced.Load() != 0 {
			t.Fatal("missing catalog tombstone")
		}
		p.replace(pool.Snapshot{})
		if len(m.take()) != 0 {
			t.Fatal("repeated tombstone")
		}
		p.replace(fixtureSnapshot(1))
		events = m.take()
		if len(events) != 2 || c.synced.Load() != 1 {
			t.Fatal("missing resnapshot")
		}
		checkCatalog(t, events[0], "startup_snapshot", "")
		checkStates(t, events[1:], 1, 0, "startup_snapshot", "")
	})
}

func TestMQTTCatalogCommandRevision(t *testing.T) {
	for _, path := range []string{"/api/seenzus/device-catalog", "/api/seenzus/devices"} {
		t.Run(path, func(t *testing.T) {
			testSyncSession(t, fixtureSnapshot(1), func(t *testing.T, m *syncClient, p *syncFixturePool, c *Connector) {
				m.take()
				for _, id := range []string{"one", "two"} {
					msg := m.get(id, path)
					events := m.take()
					if !msg.acked.Load() || len(events) != 2 || events[0].topic != "result/"+id || events[0].qos != 1 || events[0].data["success"] != true {
						t.Fatal("missing command result or receipt", id)
					}
					checkCatalog(t, events[1], "command", id)
					data := obj(events[0].data["data"])
					if data["eventId"] == nil || data["ts"] == nil || data["eventId"] != events[1].data["eventId"] || data["ts"] != events[1].data["ts"] {
						t.Fatal("rebuilt unchanged result")
					}
				}
				for _, id := range []string{"changed", "invalidated"} {
					hold := &syncToken{done: make(chan struct{})}
					m.setHook(func(e publication) mqtt.Token {
						if e.topic == "result/"+id {
							return hold
						}
						return nil
					})
					msg := m.get(id, path)
					result := m.take()
					if len(result) != 1 || msg.acked.Load() || result[0].topic != "result/"+id {
						t.Fatal("missing PUBACK barrier")
					}
					if id == "changed" {
						p.replace(fixtureSnapshot(2))
					} else {
						p.replace(pool.Snapshot{})
					}
					m.take() // pool notification publishes before the command resumes
					close(hold.done)
					receipt := m.take()
					if len(receipt) != 1 || !msg.acked.Load() || receipt[0].topic != "catalog" || !receipt[0].retained || receipt[0].qos != 1 {
						t.Fatal("lost command catalog", id)
					}
					if id == "changed" {
						checkCatalog(t, receipt[0], "command", id)
						if receipt[0].data["entityCount"] != float64(2) || obj(result[0].data["data"])["entityCount"] != float64(1) {
							t.Fatal("stale command view")
						}
					} else if receipt[0].data != nil || c.synced.Load() != 0 {
						t.Fatal("stale catalog resurrected")
					}
				}
			})
		})
	}
}

func TestMQTTFullSnapshotPreemption(t *testing.T) {
	testSyncSession(t, fixtureSnapshot(538), func(t *testing.T, m *syncClient, p *syncFixturePool, c *Connector) {
		time.Sleep(4 * time.Second)
		m.take()
		// The first result is delayed past the next one. Its late ACK must
		// not restart that older snapshot. Preempt between completed batches.
		late := &syncToken{done: make(chan struct{})}
		block := &syncToken{done: make(chan struct{})}
		m.setHook(func(e publication) mqtt.Token {
			if e.topic == "result/late" {
				return late
			}
			if e.data["source"] == "full_snapshot" && e.data["correlationMsgId"] == "final" {
				return block
			}
			return nil
		})
		// Only one large result can be unconfirmed. Use a small result
		// for the deliberately delayed ACK and restore the full inventory.
		p.replace(fixtureSnapshot(1))
		m.take()
		delayed := m.get("late", "/api/states")
		if delayed.acked.Load() || len(m.take()) != 1 {
			t.Fatal("stream started before result ACK")
		}
		p.replace(fixtureSnapshot(538))
		m.take()
		old := m.get("old", "/api/states")
		events := m.take()
		if !old.acked.Load() || len(events) != 1+snapshotBatchSize || events[0].topic != "result/old" || events[0].qos != 1 || len(events[0].data["data"].([]any)) != 538 {
			t.Fatal("missing full result")
		}
		checkStates(t, events[1:], snapshotBatchSize, 0, "full_snapshot", "old")
		close(late.done)
		if len(m.take()) != 0 || !delayed.acked.Load() {
			t.Fatal("late ACK replaced newer request")
		}
		next := m.get("new", "/api/states")
		events = m.take()
		if len(events) != 1 {
			t.Fatal("shared pacing bypassed")
		}
		time.Sleep(snapshotBatchPause)
		events = append(events, m.take()...)
		if !next.acked.Load() || len(events) != 13 || events[0].topic != "result/new" {
			t.Fatal("old stream did not yield", len(events))
		}
		states := events[1:]
		if !m.get("config", "/api/config").acked.Load() {
			t.Fatal("config blocked behind snapshot")
		}
		reply := m.take()
		if len(reply) != 1 || reply[0].topic != "result/config" || reply[0].data["status"] != float64(200) {
			t.Fatal("config result missing")
		}
		m.get("single", "/api/states/sensor.test000")
		reply = m.take()
		if len(reply) != 2 || reply[0].topic != "result/single" {
			t.Fatal("missing entity result")
		}
		checkStates(t, reply[1:], 1, 1, "command", "single")
		time.Sleep(4 * time.Second)
		checkStates(t, append(states, m.take()...), 538, 0, "full_snapshot", "new")
		// Leave an uncompleted write in flight. Cleanup must cancel it and
		// join the single stream worker without advancing the virtual clock.
		m.get("final", "/api/states")
		if len(m.take()) != 2 {
			t.Fatal("did not start final stream")
		}
	})
}

func TestMQTTSnapshotFailure(t *testing.T) {
	testSyncSession(t, pool.Snapshot{}, func(t *testing.T, m *syncClient, p *syncFixturePool, c *Connector) {
		m.take()
		m.setHook(func(e publication) mqtt.Token {
			if e.qos == 0 {
				failed := completedToken()
				failed.err = errors.New("fixture write failure")
				return failed
			}
			return nil
		})
		p.replace(fixtureSnapshot(100))
		events := m.take()
		if len(events) != 2 || m.closed.Load() || !c.connected.Load() {
			t.Fatal("failed snapshot disconnected or kept sending")
		}
		checkCatalog(t, events[0], "startup_snapshot", "")
		v := fixtureSnapshot(100)
		v.Devices[0].Entities[0].State = "22"
		p.replace(v)
		// The rejected startup candidate and all its unattempted siblings
		// must now be delivered, even if only one value changed.
		got := m.take()
		checkStates(t, got, 100, 1, "ha_state_changed", "")
		if got[0].data["state"] != "22" {
			t.Fatal("did not deliver newest state")
		}
	})
}

func TestMQTTSnapshotTimeout(t *testing.T) {
	testSyncSession(t, pool.Snapshot{}, func(t *testing.T, m *syncClient, p *syncFixturePool, c *Connector) {
		m.take()
		m.setHook(func(e publication) mqtt.Token {
			if e.qos == 0 {
				return &syncToken{done: make(chan struct{})}
			}
			return nil
		})
		p.replace(fixtureSnapshot(2))
		if len(m.take()) != 2 {
			t.Fatal("missing catalog or first state")
		}
		v := fixtureSnapshot(2)
		v.Devices[0].Entities[0].State = "22"
		p.replace(v)
		time.Sleep(9 * time.Second)
		if len(m.take()) != 0 {
			t.Fatal("publish timed out early")
		}
		time.Sleep(time.Second)
		if len(m.take()) != 0 || !m.closed.Load() {
			t.Fatal("unfinished QoS 0 write outlived its budget")
		}
	})
}

func TestMQTTHeartbeatFailure(t *testing.T) {
	testSyncSession(t, pool.Snapshot{}, func(t *testing.T, m *syncClient, _ *syncFixturePool, _ *Connector) {
		m.take()
		m.setHook(func(e publication) mqtt.Token {
			if e.data["status"] == "online" {
				return &syncToken{done: make(chan struct{})}
			}
			return nil
		})
		time.Sleep(30 * time.Second)
		events := m.take()
		if len(events) != 1 || events[0].data["status"] != "online" {
			t.Fatal("missing heartbeat")
		}
		time.Sleep(10 * time.Second)
		events = m.take()
		if !m.closed.Load() || len(events) != 0 {
			t.Fatal("heartbeat timeout did not close session")
		}
	})
}

func TestMQTTLocalStateAttribution(t *testing.T) {
	testSyncSession(t, pool.Snapshot{}, func(t *testing.T, m *syncClient, p *syncFixturePool, c *Connector) {
		m.take()
		local := newLocalServer(t.Context(), c, Binding{})
		c.local.Store(local)
		for i, updated := range []string{"first", "second"} {
			v := fixtureSnapshot(1)
			e := &v.Devices[0].Entities[0]
			e.LastUpdated = updated
			done := make(chan struct{})
			close(done)
			local.commands[updated] = &localAttempt{entity: e.ID, state: e.State, updated: updated, until: time.Now().Add(time.Minute), done: done}
			p.replace(v)
			events := m.take()
			if i == 0 {
				checkCatalog(t, events[0], "startup_snapshot", "")
				events = events[1:]
			}
			checkStates(t, events, 1, byte(i), "command", "")
		}
	})
}

func TestMQTTSnapshotFreshness(t *testing.T) {
	for _, source := range []string{"startup_snapshot", "full_snapshot"} {
		t.Run(source, func(t *testing.T) {
			testSyncSession(t, fixtureSnapshot(17), func(t *testing.T, m *syncClient, p *syncFixturePool, _ *Connector) {
				first := m.take()[2:]
				id := ""
				if source == "full_snapshot" {
					time.Sleep(2 * snapshotBatchPause)
					m.take()
					id = "full"
					m.get(id, "/api/states")
					first = m.take()[1:]
				}
				checkStates(t, first, 12, 0, source, id)
				captured := now()
				// Same instant as the capture. Neither the timestamp nor the first
				// revision check alone can distinguish these two versions.
				v := fixtureSnapshot(17)
				v.Devices[0].Entities[12].State = "22"
				v.Devices[0].Entities[13].Attributes["brightness"] = 123
				v.Devices[0].Entities = v.Devices[0].Entities[:16]
				p.replace(v)
				early := m.take()
				time.Sleep(snapshotBatchPause)
				events := append(early, m.take()...)
				if len(events) != 5 {
					t.Fatalf("want catalog, 2 diffs and 2 unchanged states, got %d", len(events))
				}
				var unchanged, diffs []publication
				for _, e := range events {
					switch e.data["source"] {
					case "registry_update":
						checkCatalog(t, e, "registry_update", "")
					case "ha_state_changed":
						diffs = append(diffs, e)
					case source:
						unchanged = append(unchanged, e)
						if e.data["ts"] != captured || (e.topic != "state/sensor.test014" && e.topic != "state/sensor.test015") {
							t.Fatal("stale entity or late timestamp", e.topic, e.data["ts"])
						}
					default:
						t.Fatal("unexpected publication", e.topic)
					}
				}
				checkStates(t, unchanged, 2, 0, source, id)
				checkStates(t, diffs, 2, 1, "ha_state_changed", "")
				if diffs[0].data["state"] != "22" || obj(diffs[1].data["attributes"])["brightness"] != float64(123) {
					t.Fatal("missing fresh values")
				}
				if source == "full_snapshot" && (len(early) != 3 || diffs[0].data["ts"] != captured) {
					t.Fatal("same-instant diff not sent before second batch")
				}
				if source == "startup_snapshot" && (len(early) != 0 || diffs[0].data["ts"] != now()) {
					t.Fatal("startup did not schedule immediate live diff")
				}
			})
		})
	}
}

func TestMQTTDelayedSnapshotCapture(t *testing.T) {
	testSyncSession(t, fixtureSnapshot(15), func(t *testing.T, m *syncClient, p *syncFixturePool, _ *Connector) {
		time.Sleep(2 * snapshotBatchPause)
		m.take()
		captured := now()
		hold := &syncToken{done: make(chan struct{})}
		m.setHook(func(e publication) mqtt.Token {
			if e.topic == "result/slow" {
				return hold
			}
			return nil
		})
		m.get("slow", "/api/states")
		m.take()
		time.Sleep(10 * time.Millisecond)
		v := fixtureSnapshot(15)
		v.Devices[0].Entities[0].State = "22"
		p.replace(v)
		diff := m.take()
		checkStates(t, diff, 1, 1, "ha_state_changed", "")
		if diff[0].data["ts"] != now() {
			t.Fatal("wrong live timestamp")
		}
		close(hold.done)
		first := m.take()
		checkStates(t, first, 12, 0, "full_snapshot", "slow")
		for _, e := range first {
			if e.data["ts"] != captured || e.topic == diff[0].topic {
				t.Fatal("late result revived old state")
			}
		}
		time.Sleep(10 * time.Millisecond)
		v = fixtureSnapshot(15)
		v.Devices[0].Entities[0].State = "22"
		v.Devices[0].Entities[13].State = "23"
		p.replace(v)
		checkStates(t, m.take(), 1, 1, "ha_state_changed", "")
		time.Sleep(65 * time.Millisecond)
		last := m.take()
		checkStates(t, last, 1, 0, "full_snapshot", "slow")

		if last[0].topic != "state/sensor.test014" || last[0].data["ts"] != captured {
			t.Fatal("stale state or wrong timestamp")
		}
		m.get("single", "/api/states/sensor.test000")
		if got := m.take(); len(got) != 2 || got[1].data["ts"] != now() {
			t.Fatal("single state did not use send time")
		}
	})
}

func TestMQTTStartupGeneration(t *testing.T) {
	for _, observable := range []bool{true, false} {
		t.Run(fmt.Sprintf("observable=%t", observable), func(t *testing.T) {
			testSyncSession(t, fixtureSnapshot(13), func(t *testing.T, m *syncClient, p *syncFixturePool, c *Connector) {
				checkStates(t, m.take()[2:], 12, 0, "startup_snapshot", "")
				time.Sleep(5 * time.Millisecond)
				next := fixtureSnapshot(13)
				next.Devices[0].Entities[12].State = "new"
				if observable {
					p.replace(pool.Snapshot{})
					got := m.take()
					if len(got) != 1 || got[0].topic != "catalog" || got[0].data != nil || !got[0].retained || c.synced.Load() != 0 {
						t.Fatal("did not clear catalog during batch pause")
					}
				} else {
					// Only the final ready view of a coalesced invalidation is visible.
					next.Generation++
				}
				p.replace(next)
				got := m.take()
				if len(got) != 1 {
					t.Fatal("replacement catalog was not immediate")
				}
				time.Sleep(70 * time.Millisecond)
				got = append(got, m.take()...)
				if len(got) != 13 {
					t.Fatalf("missing immediate restart, got %d publications", len(got))
				}
				checkCatalog(t, got[0], "startup_snapshot", "")
				checkStates(t, got[1:], 12, 0, "startup_snapshot", "")
				time.Sleep(70 * time.Millisecond)
				if len(m.take()) != 0 {
					t.Fatal("old batch timer survived")
				}
				time.Sleep(5 * time.Millisecond)
				last := m.take()
				checkStates(t, last, 1, 0, "startup_snapshot", "")
				if last[0].data["state"] != "new" {
					t.Fatal("old generation survived")
				}
			})
		})
	}
}

func TestMQTTEmptySnapshotPreemption(t *testing.T) {
	testSyncSession(t, fixtureSnapshot(13), func(t *testing.T, m *syncClient, p *syncFixturePool, _ *Connector) {
		time.Sleep(2 * snapshotBatchPause)
		m.take()
		hold := &syncToken{done: make(chan struct{})}
		m.setHook(func(e publication) mqtt.Token {
			if e.topic == "result/late" {
				return hold
			}
			return nil
		})
		m.get("old", "/api/states")
		checkStates(t, m.take()[1:], 12, 0, "full_snapshot", "old")
		late := m.get("late", "/api/states")
		m.take()
		p.replace(fixtureSnapshot(0))
		m.take()
		empty := m.get("empty", "/api/states")
		got := m.take()
		if !empty.acked.Load() || len(got) != 1 || got[0].data["status"] != float64(200) || len(got[0].data["data"].([]any)) != 0 {
			t.Fatal("missing successful empty snapshot")
		}
		// Restore identical entities so revision filtering alone cannot hide a
		// missing cancellation or an out-of-order ACK.
		p.replace(fixtureSnapshot(13))
		m.take()
		close(hold.done)
		time.Sleep(snapshotBatchPause)
		if len(m.take()) != 0 || !late.acked.Load() {
			t.Fatal("empty snapshot did not supersede both older requests")
		}
	})
}

func TestMQTTEmptySnapshotClearsQueue(t *testing.T) {
	stream := snapshotStream{pending: make(chan snapshotJob, 1)}
	v := stateSnapshot{entities: []pool.Entity{{ID: "fixture"}}}
	stream.replace(t.Context(), 1, "active", v)
	active := <-stream.pending
	stream.replace(t.Context(), 2, "pending", v)
	stream.replace(t.Context(), 4, "empty", stateSnapshot{})
	stream.replace(t.Context(), 3, "late", v)
	if active.ctx.Err() == nil || len(stream.pending) != 0 || stream.latest != 4 || stream.cancel != nil {
		t.Fatal("empty snapshot left an active or pending job")
	}
}

func TestMQTTStartupInvalidationDuringWrite(t *testing.T) {
	testSyncSession(t, pool.Snapshot{}, func(t *testing.T, m *syncClient, p *syncFixturePool, _ *Connector) {
		m.take()
		first := true
		m.setHook(func(e publication) mqtt.Token {
			if first && e.qos == 0 {
				first = false
				return &syncToken{done: make(chan struct{})}
			}
			return nil
		})
		p.replace(fixtureSnapshot(3))
		if len(m.take()) != 2 {
			t.Fatal("expected blocked initial write")
		}
		p.replace(pool.Snapshot{})
		if len(m.take()) != 0 || !m.closed.Load() {
			t.Fatal("reused a connection with an invalid pending write")
		}
	})
}

func TestMQTTGenerationChangedBeforeCatalogLock(t *testing.T) {
	p := &syncFixturePool{view: fixtureSnapshot(1), changed: make(chan struct{})}
	m := &syncClient{base: "fixture"}
	pub := sessionPublisher{connector: &Connector{pool: p}, client: m, topics: topics{base: m.base}}
	before := captureView(p)
	if _, ok := pub.retainCatalog(t.Context(), before, "startup_snapshot", "", false, nil); !ok {
		t.Fatal("initial catalog failed")
	}
	p.replace(pool.Snapshot{})
	p.replace(fixtureSnapshot(1))
	next, ok := pub.retainCatalog(t.Context(), before, "registry_update", "", false, nil)
	if !ok || next.Generation == before.Generation || len(m.events) != 2 {
		t.Fatal("coalesced invalidation was lost under catalog lock")
	}
	checkCatalog(t, m.events[1], "startup_snapshot", "")
}

func TestMQTTCancelWhileMatchingLocalCommand(t *testing.T) {
	testSyncSession(t, pool.Snapshot{}, func(t *testing.T, m *syncClient, p *syncFixturePool, c *Connector) {
		m.take()
		v := fixtureSnapshot(1)
		e := &v.Devices[0].Entities[0]
		e.LastUpdated = "pending"
		local := newLocalServer(context.Background(), c, Binding{})
		local.commands["pending"] = &localAttempt{entity: e.ID, state: e.State, until: time.Now().Add(time.Minute), done: make(chan struct{})}
		c.local.Store(local)
		p.replace(v)
		if len(m.take()) != 1 {
			t.Fatal("expected pending local state attribution")
		}
		// Session cleanup must join without a response from the LAN request.
	})
}

func TestMQTTInvalidationBeforeAdmission(t *testing.T) {
	for _, stage := range []string{"local", "gate"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				v := fixtureSnapshot(1)
				e := &v.Devices[0].Entities[0]
				e.LastUpdated = "pending"
				poolStub := &syncFixturePool{view: v, changed: make(chan struct{})}
				c := &Connector{pool: poolStub}
				client := &syncClient{base: "fixture"}
				pub := &sessionPublisher{connector: c, client: client, topics: topics{base: client.base}, stateGate: make(chan struct{}, 1)}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				attempt := &localAttempt{entity: e.ID, state: e.State, updated: e.LastUpdated, until: time.Now().Add(time.Minute), done: make(chan struct{})}
				if stage == "local" {
					local := newLocalServer(ctx, c, Binding{})
					local.commands["pending"] = attempt
					c.local.Store(local)
				} else {
					pub.stateGate <- struct{}{}
				}
				start := time.Now()
				go pub.syncPool(ctx)
				got := client.take()
				if len(got) != 1 {
					t.Fatal("startup did not block before admission")
				}
				checkCatalog(t, got[0], "startup_snapshot", "")
				if stage == "local" && len(pub.stateGate) != 0 {
					t.Fatal("LAN attribution held gate")
				}
				poolStub.replace(pool.Snapshot{})
				got = client.take()
				if len(got) != 1 || got[0].topic != "catalog" || !got[0].retained || got[0].data != nil || !time.Now().Equal(start) {
					t.Fatal("missing immediate tombstone during invalidation")
				}
				if stage == "local" {
					close(attempt.done)
				} else {
					<-pub.stateGate
				}
				if len(client.take()) != 0 || client.closed.Load() {
					t.Fatal("old startup survived or clean session was abandoned")
				}
			})
		})
	}
}

func TestMQTTLocalAttributionRevision(t *testing.T) {
	testSyncSession(t, pool.Snapshot{}, func(t *testing.T, m *syncClient, p *syncFixturePool, c *Connector) {
		m.take()
		v := fixtureSnapshot(1)
		e := &v.Devices[0].Entities[0]
		e.LastUpdated = "old"
		local := newLocalServer(t.Context(), c, Binding{})
		a := &localAttempt{entity: e.ID, state: e.State, until: time.Now().Add(time.Minute), done: make(chan struct{})}
		local.commands["pending"] = a
		c.local.Store(local)
		p.replace(v)
		if len(m.take()) != 1 {
			t.Fatal("expected LAN wait")
		}
		p.replace(v)
		if len(m.take()) != 0 {
			t.Fatal("matching state skipped LAN attribution")
		}
		next := fixtureSnapshot(1)
		next.Devices[0].Entities[0].State = "22"
		p.replace(next)
		events := m.take()
		checkStates(t, events, 1, 1, "ha_state_changed", "")
		if events[0].data["state"] != "22" {
			t.Fatal("outdated value survived")
		}
		close(a.done)
		if len(m.take()) != 0 {
			t.Fatal("late LAN response sent stale value")
		}
	})
}

func TestMQTTCommandReadbackFence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := fixtureSnapshot(1)
		old := v.Devices[0].Entities[0]
		p := &syncFixturePool{view: v, changed: make(chan struct{})}
		m := &syncClient{base: "fixture"}
		pub := sessionPublisher{connector: &Connector{pool: p}, client: m, topics: topics{base: m.base}, stateGate: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go pub.syncPool(ctx)
		m.take()
		before := captureView(p).states([]pool.Entity{old})
		confirmed := old
		confirmed.State = "22"
		if !pub.sendState(ctx, confirmed, "command", "service").wait(ctx) {
			t.Fatal("REST confirmation failed")
		}
		checkStates(t, m.take(), 1, 1, "command", "service")
		pub.snapshot(ctx, before, "full_snapshot", "same")
		time.Sleep(time.Millisecond)
		pub.snapshot(ctx, pub.captureView().states([]pool.Entity{old}), "full_snapshot", "later")
		if len(m.take()) != 0 {
			t.Fatal("stale pool covered command readback")
		}
		next := fixtureSnapshot(1)
		next.Devices[0].Entities[0] = confirmed
		p.replace(next)
		checkStates(t, m.take(), 1, 1, "ha_state_changed", "")
		pub.snapshot(ctx, pub.captureView().states([]pool.Entity{confirmed}), "full_snapshot", "current")
		checkStates(t, m.take(), 1, 0, "full_snapshot", "current")

		// Verify both ordering rules without a command or a revision to help.
		stale := pub.captureView().states([]pool.Entity{confirmed})
		if !pub.sendState(ctx, old, "ha_state_changed", "").wait(ctx) {
			t.Fatal("diff failed")
		}
		m.take()
		atSameMillisecond := stale
		atSameMillisecond.capturedSeq = 0
		pub.snapshot(ctx, atSameMillisecond, "full_snapshot", "same")
		stale.capturedAtMilli++ // Even after a backwards clock adjustment, sequence wins.
		pub.snapshot(ctx, stale, "full_snapshot", "seq")
		if len(m.take()) != 0 {
			t.Fatal("same millisecond or later sequence ignored")
		}

		// Keep the conflicting REST value while the next generation restores 21.
		pub.sendState(ctx, confirmed, "command", "service2").wait(ctx)
		m.take()
		v.Generation++
		p.replace(v)
		restart := m.take()
		if len(restart) != 2 {
			t.Fatal("previous generation suppressed restart")
		}
		checkCatalog(t, restart[0], "startup_snapshot", "")
		checkStates(t, restart[1:], 1, 0, "startup_snapshot", "")
		if restart[1].data["state"] != "21" || len(pub.committed) != 0 {
			t.Fatal("old command crossed generations")
		}
	})
}

func TestMQTTPreAdmissionCancellationKeepsSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := fixtureSnapshot(1)
		p := &syncFixturePool{view: v, changed: make(chan struct{})}
		m := &syncClient{base: "fixture"}
		pub := &sessionPublisher{connector: &Connector{pool: p}, client: m, topics: topics{base: m.base}, stateGate: make(chan struct{}, 1)}
		stream := snapshotStream{pending: make(chan snapshotJob, 1)}
		stream.replace(t.Context(), 1, "old", pub.captureView().states(v.Devices[0].Entities))
		old := <-stream.pending
		pub.stateGate <- struct{}{}
		go pub.snapshot(old.ctx, old.snapshot, "full_snapshot", old.id)
		synctest.Wait()
		stream.replace(t.Context(), 2, "empty", stateSnapshot{})
		synctest.Wait()
		<-pub.stateGate
		if len(m.take()) != 0 || pub.abandoned.Load() || m.closed.Load() {
			t.Fatal("clean cancellation poisoned the session")
		}
		pub.snapshot(t.Context(), old.snapshot, "full_snapshot", "new")
		checkStates(t, m.take(), 1, 0, "full_snapshot", "new")
	})
}

func TestMQTTReadbackDuringGenerationChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := fixtureSnapshot(2)
		p := &syncFixturePool{view: v, changed: make(chan struct{})}
		m := &syncClient{base: "fixture"}
		pub := sessionPublisher{connector: &Connector{pool: p}, client: m, topics: topics{base: m.base}, stateGate: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go pub.syncPool(ctx)
		m.take()
		send := func(index int) {
			e := v.Devices[0].Entities[index]
			e.State = "22"
			if !pub.sendState(ctx, e, "command", "service").wait(ctx) {
				t.Fatal("readback was not admitted")
			}
			checkStates(t, m.take(), 1, 1, "command", "service")
		}
		send(0)
		hold := &syncToken{done: make(chan struct{})}
		m.setHook(func(e publication) mqtt.Token {
			if e.topic == "catalog" {
				return hold
			}
			return nil
		})
		v.Generation++
		p.replace(v)
		got := m.take()
		if len(got) != 1 || got[0].topic != "catalog" {
			t.Fatal("missing generation change")
		}
		send(1)
		close(hold.done)
		got = m.take()
		checkStates(t, got, 1, 0, "startup_snapshot", "")
		if got[0].data["entityId"] != v.Devices[0].Entities[0].ID {
			t.Fatal("generation reset lost the post-capture command")
		}
	})
}

func TestMQTTTombstonePreservesNewReadback(t *testing.T) {
	testReadbackAcrossInvalidation(t, true)
}

func TestMQTTReplacementPreservesPreCaptureReadback(t *testing.T) {
	testReadbackAcrossInvalidation(t, false)
}

type pausedCapture struct {
	*syncFixturePool
	pause   atomic.Bool
	release chan struct{}
}

func (p *pausedCapture) View() (pool.Snapshot, <-chan struct{}) {
	v, rev := p.syncFixturePool.View()
	if p.pause.CompareAndSwap(true, false) {
		<-p.release
	}
	return v, rev
}

func testReadbackAcrossInvalidation(t *testing.T, tombstone bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		v := fixtureSnapshot(2)
		p := &pausedCapture{syncFixturePool: &syncFixturePool{view: v, changed: make(chan struct{})}, release: make(chan struct{})}
		m := &syncClient{base: "fixture"}
		pub := &sessionPublisher{connector: &Connector{pool: p}, client: m, topics: topics{base: m.base}, stateGate: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go pub.syncPool(ctx)
		m.take()
		readback := func(i int) {
			e := v.Devices[0].Entities[i]
			e.State = "22"
			if !pub.sendState(ctx, e, "command", "service").wait(ctx) {
				t.Fatal("readback failed")
			}
			checkStates(t, m.take(), 1, 1, "command", "service")
		}
		readback(0)
		hold := &syncToken{done: make(chan struct{})}
		m.setHook(func(e publication) mqtt.Token {
			if e.topic == "catalog" && (e.data == nil) == tombstone {
				return hold
			}
			return nil
		})
		if tombstone {
			p.replace(pool.Snapshot{})
			got := m.take()
			if len(got) != 1 || got[0].topic != "catalog" || got[0].data != nil {
				t.Fatal("missing tombstone")
			}
			p.replace(v)
			readback(1)
			close(hold.done)
		} else {
			// Pause the old sync pass before it acquires the catalog lock.
			// A *handed off* old catalog would require a hard fence on invalidation.
			p.pause.Store(true)
			changed := fixtureSnapshot(2)
			changed.Devices[0].Name = "Renamed"
			p.replace(changed)
			synctest.Wait()
			p.replace(pool.Snapshot{})
			p.replace(v)
			readback(1)
			close(hold.done)
			close(p.release)
		}
		got := m.take()
		if len(got) != 2 {
			t.Fatal("unexpected restart publications", len(got))
		}
		checkCatalog(t, got[0], "startup_snapshot", "")
		checkStates(t, got[1:], 1, 0, "startup_snapshot", "")
		confirmed := pub.committed["sensor.test001"]
		if got[1].topic != "state/sensor.test000" || len(pub.committed) != 1 || confirmed.entity.State != "22" || confirmed.generation != 1 {
			t.Fatal("generation reset retained old or lost new readback")
		}
	})
}

func TestMQTTDelayedDiffReadback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &syncFixturePool{view: fixtureSnapshot(1), changed: make(chan struct{})}
		m := &syncClient{base: "fixture"}
		pub := &sessionPublisher{connector: &Connector{pool: p}, client: m, topics: topics{base: m.base}, stateGate: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go pub.syncPool(ctx)
		m.take()
		first := pub.captureView()
		if !first.hasSeq || first.capturedSeq != 0 {
			t.Fatal("missing zero capture sequence")
		}
		hold := &syncToken{done: make(chan struct{})}
		m.setHook(func(e publication) mqtt.Token {
			if e.topic == "catalog" {
				return hold
			}
			return nil
		})
		change := func(name, state string) pool.Entity {
			v := fixtureSnapshot(1)
			e := &v.Devices[0].Entities[0]
			e.Name, e.State = name, state
			p.replace(v)
			return *e
		}
		e := change("changed", "20")
		got := m.take()
		if len(got) != 1 || got[0].topic != "catalog" {
			t.Fatal("missing delayed catalog")
		}
		e.State = "22"
		if !pub.sendState(ctx, e, "command", "service").wait(ctx) {
			t.Fatal("readback failed")
		}
		checkStates(t, m.take(), 1, 1, "command", "service")
		time.Sleep(time.Millisecond)
		close(hold.done)
		if len(m.take()) != 0 || pub.committed[e.ID].source != "command" {
			t.Fatal("old diff replaced command")
		}
		change("renamed", "20")
		got = m.take()
		if len(got) != 1 || got[0].topic != "catalog" || pub.committed[e.ID].entity.State != "22" {
			t.Fatal("metadata-only update defeated readback")
		}
		change("renamed", "23")
		got = m.take()
		checkStates(t, got, 1, 1, "ha_state_changed", "")
		if got[0].data["state"] != "23" || pub.committed[e.ID].source != "ha_state_changed" || pub.committed[e.ID].entity.State != "23" {
			t.Fatal("new WebSocket state suppressed")
		}
	})
}

func TestMQTTZeroCaptureSequence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := fixtureSnapshot(1)
		p := &syncFixturePool{view: v, changed: make(chan struct{})}
		m := &syncClient{base: "fixture"}
		pub := &sessionPublisher{connector: &Connector{pool: p}, client: m, topics: topics{base: m.base}, stateGate: make(chan struct{}, 1)}
		s := pub.captureView().states(v.Devices[0].Entities)
		s.capturedAtMilli++ // A clock adjustment must not defeat the sequence.
		e := v.Devices[0].Entities[0]
		e.State = "22"
		if !pub.sendState(t.Context(), e, "ha_state_changed", "").wait(t.Context()) {
			t.Fatal("initial diff failed")
		}
		m.take()
		pub.snapshot(t.Context(), s, "full_snapshot", "old")
		if len(m.take()) != 0 {
			t.Fatal("sequence zero treated as an absent sequence")
		}
	})
}

func TestMQTTDiffRevisionAfterCatalog(t *testing.T) {
	for _, kind := range []string{"changed", "removed", "generation", "offline"} {
		t.Run(kind, func(t *testing.T) {
			testSyncSession(t, fixtureSnapshot(1), func(t *testing.T, m *syncClient, p *syncFixturePool, c *Connector) {
				m.take()
				hold := &syncToken{done: make(chan struct{})}
				m.setHook(func(e publication) mqtt.Token {
					if e.topic == "catalog" {
						return hold
					}
					return nil
				})
				before := fixtureSnapshot(1)
				before.Devices[0].Name = "updated"
				before.Devices[0].Entities[0].State = "20"
				p.replace(before)
				got := m.take()
				if len(got) != 1 || got[0].topic != "catalog" {
					t.Fatal("expected delayed catalog")
				}
				next := fixtureSnapshot(1)
				next.Devices[0].Name = "updated"
				next.Devices[0].Entities[0].State = "23"
				switch kind {
				case "removed":
					next = fixtureSnapshot(0)
				case "generation":
					next.Generation++
				case "offline":
					next = pool.Snapshot{}
				}
				// Make the completed ACK and new view visible together. A
				// still unconfirmed publication is tested separately.
				p.mu.Lock()
				p.replaceLocked(next)
				close(hold.done)
				p.mu.Unlock()
				got = m.take()
				if m.closed.Load() || !c.connected.Load() {
					t.Fatal("clean revision disconnected session")
				}
				switch kind {
				case "changed":
					checkStates(t, got, 1, 1, "ha_state_changed", "")
					if got[0].data["state"] != "23" {
						t.Fatal("stale diff admitted")
					}
				case "generation":
					if len(got) != 2 {
						t.Fatal("unexpected cross-generation publications", len(got))
					}
					checkCatalog(t, got[0], "startup_snapshot", "")
					checkStates(t, got[1:], 1, 0, "startup_snapshot", "")
				default:
					if len(got) != 1 || got[0].topic != "catalog" || (got[0].data == nil) != (kind == "offline") {
						t.Fatal("removed or invalidated diff admitted")
					}
				}
			})
		})
	}
}

type readbackFixture struct {
	*syncFixturePool
	observed pool.Entity
}

func (p *readbackFixture) PrepareControl(string, string, object, bool) (func(context.Context) (any, error), error) {
	return func(context.Context) (any, error) {
		return object{"states": []object{p.observed.WireState()}}, nil
	}, nil
}

func TestMQTTServiceReadbackTimes(t *testing.T) {
	v := fixtureSnapshot(1)
	e := &v.Devices[0].Entities[0]
	e.ID, e.Domain, e.State = "switch.fixture", "switch", "off"
	e.LastChanged, e.LastUpdated = "2026-12-16T17:00:00Z", "2026-12-16T17:01:01Z"
	p := &readbackFixture{syncFixturePool: &syncFixturePool{view: v}, observed: *e}
	p.observed.State = "on"
	c := &Connector{root: t.TempDir(), pool: p}
	b := Binding{Broker: "mqtt://localhost", BridgeID: "fixture", TopicRoot: "fixture"}
	req := command{Method: "POST", Path: "/api/services/switch/turn_on", Body: object{"entity_id": e.ID}}
	for _, id := range []string{"observed", "missing"} {
		req.MsgID = id
		want := *e
		if id == "observed" {
			p.observed.LastChanged, p.observed.LastUpdated = "2026-12-16T17:01:02Z", "2026-12-16T17:01:02.123456Z"
			want = p.observed
		} else {
			p.observed.LastChanged, p.observed.LastUpdated = "", ""
			want.LastUpdated = ""
		}
		r := c.dispatch(t.Context(), b, req)
		if r.Status != 200 || len(r.states) != 1 || r.states[0].State != "on" || r.states[0].LastChanged != want.LastChanged || r.states[0].LastUpdated != want.LastUpdated {
			t.Fatalf("%s: service readback timestamps lost (status %d)", id, r.Status)
		}
	}
}

func TestMQTTBackloggedDiffAfterReadback(t *testing.T) {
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
		change := func(state, updated string) pool.Entity {
			v := fixtureSnapshot(1)
			v.Devices[0].Name = "Updated"
			e := &v.Devices[0].Entities[0]
			e.State, e.LastUpdated = state, updated
			p.replace(v)
			return *e
		}
		change("21", "")
		if events := m.take(); len(events) != 1 || events[0].topic != "catalog" {
			t.Fatal("expected a pending structural catalog")
		}
		// The older event is already in the pool, but the diff will be
		// captured only after the readback and catalog have both completed.
		e := change("20", "2026-12-16T17:01:01Z")
		e.State, e.LastUpdated = "22", "2026-12-16T17:01:02Z"
		if !pub.sendState(ctx, e, "command", "service").wait(ctx) {
			t.Fatal("readback failed")
		}
		checkStates(t, m.take(), 1, 1, "command", "service")
		time.Sleep(time.Millisecond)
		close(hold.done)
		if len(m.take()) != 0 || pub.committed[e.ID].entity.State != "22" {
			t.Fatal("backlogged event overwrote newer REST readback")
		}
		change("23", "2026-12-16T17:01:03Z")
		got := m.take()
		checkStates(t, got, 1, 1, "ha_state_changed", "")
		if got[0].data["state"] != "23" || pub.committed[e.ID].entity.State != "23" {
			t.Fatal("newer event lost")
		}
	})
}

func TestMQTTUpdatedOrder(t *testing.T) {
	const stamp = "2026-12-16T17:01:02.000000001Z"
	for _, tc := range []struct {
		a, b  string
		order int
		valid bool
	}{
		{"2026-12-17T01:01:02+08:00", stamp, -1, true},
		{stamp, "2026-12-17T01:01:02+08:00", 1, true},
		{stamp, stamp, 0, true},
		{stamp, "2026-12-17T01:01:02.000000001+08:00", 0, true},
		{"", stamp, 0, false},
		{"invalid", stamp, 0, false},
		{stamp, "invalid", 0, false},
	} {
		if cmp, valid := compareUpdated(tc.a, tc.b); cmp != tc.order || valid != tc.valid {
			t.Errorf("compareUpdated(%q, %q) = %d, %v", tc.a, tc.b, cmp, valid)
		}
	}
	e := pool.Entity{ID: "test", State: "21", LastUpdated: stamp}
	pub := &sessionPublisher{committed: map[string]committedState{e.ID: {entity: e, source: "ha_state_changed", tsMilli: 1}}}
	e.State, e.LastUpdated = "20", "2026-12-16T17:01:01Z"
	if !pub.superseded(&stateSnapshot{capturedAtMilli: 2}, stateDiff{entity: e}, false) {
		t.Fatal("late capture allowed an older snapshot")
	}
}

func TestMQTTReadbackResultAcrossRebuild(t *testing.T) {
	testSyncSession(t, fixtureSnapshot(1), func(t *testing.T, m *syncClient, p *syncFixturePool, _ *Connector) {
		m.take()
		hold := &syncToken{done: make(chan struct{})}
		m.setHook(func(e publication) mqtt.Token {
			if e.topic == "result/single" {
				return hold
			}
			return nil
		})
		req := m.get("single", "/api/states/sensor.test000")
		if events := m.take(); len(events) != 1 || events[0].topic != "result/single" || req.acked.Load() {
			t.Fatal("expected a pending command result")
		}
		next := fixtureSnapshot(1)
		next.Generation++
		next.Devices[0].Entities[0].State = "23"
		p.replace(next)
		got := m.take()
		if len(got) != 2 || got[1].data["state"] != "23" {
			t.Fatal("missing replacement snapshot")
		}
		close(hold.done)
		if len(m.take()) != 0 || !req.acked.Load() {
			t.Fatal("old result leaked a command state into a new generation")
		}
	})
}
