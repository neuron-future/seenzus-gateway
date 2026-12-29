package seenzus

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

func TestTrialCatalogRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &syncFixturePool{view: fixtureSnapshot(538), changed: make(chan struct{})}
		c := &Connector{pool: p}
		b := Binding{Broker: "mqtt://localhost", TopicRoot: "fixture", BridgeID: "fixture"}
		var previous string
		for _, id := range []string{"first", "reconnected"} {
			start := time.Now()
			m := &syncClient{base: routes(b).base}
			var catalogAt, lastState time.Duration
			m.setHook(func(e publication) mqtt.Token {
				switch e.topic {
				case "catalog":
					catalogAt = time.Since(start)
				case "presence":
				default:
					lastState = time.Since(start)
				}
				return nil
			})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.sessionWithClient(ctx, b, func(*mqtt.ClientOptions) mqtt.Client { return m })
			}()
			synctest.Wait()
			time.Sleep(44 * 75 * time.Millisecond)
			events := m.take()
			if len(events) != 540 || events[0].topic != "presence" || c.synced.Load() != 14 {
				t.Fatalf("%s: got %d publications", id, len(events))
			}
			checkCatalog(t, events[1], "startup_snapshot", "")
			rev := str(events[1].data["eventId"])
			if rev == "" || rev == previous || events[1].data["deviceCount"] != float64(14) || events[1].data["entityCount"] != float64(538) {
				t.Fatal("stale or incomplete catalog")
			}
			previous = rev
			checkStates(t, events[2:], 538, 0, "startup_snapshot", "")
			t.Log(id, "virtual catalog", catalogAt, "last state", lastState)
			m.setHook(nil)
			msg := m.get(id, "/api/seenzus/device-catalog")
			result := m.take()
			if !msg.acked.Load() || len(result) != 2 || result[0].topic != "result/"+id || result[0].data["success"] != true || result[0].qos != 1 {
				t.Fatal("missing refresh receipt")
			}
			checkCatalog(t, result[1], "command", id)
			time.Sleep(30 * time.Second)
			beat := m.take()
			if len(beat) != 1 || beat[0].topic != "presence" || beat[0].data["status"] != "online" {
				t.Fatal("missing heartbeat")
			}
			if id == "first" {
				m.setHook(func(e publication) mqtt.Token {
					if e.topic == "presence" {
						return &syncToken{done: make(chan struct{})}
					}
					return nil
				})
				time.Sleep(40 * time.Second)
				synctest.Wait()
				if !m.closed.Load() {
					t.Fatal("missed heartbeat did not close session")
				}
			}
			cancel()
			<-done
		}
	})
}

func TestTrialEmptyCatalog(t *testing.T) {
	testSyncSession(t, fixtureSnapshot(1), func(t *testing.T, m *syncClient, p *syncFixturePool, c *Connector) {
		m.take()
		p.replace(pool.Snapshot{})
		clear := m.take()
		if len(clear) != 1 || clear[0].topic != "catalog" || !clear[0].retained || clear[0].data != nil || c.synced.Load() != 0 {
			t.Fatal("old retained catalog not cleared")
		}
		p.replace(fixtureSnapshot(0))
		empty := m.take()
		if len(empty) != 1 {
			t.Fatal("missing empty catalog")
		}
		checkCatalog(t, empty[0], "startup_snapshot", "")
		data := empty[0].data
		devices, ok := data["devices"].([]any)
		if !ok || len(devices) != 0 || data["deviceCount"] != float64(0) || data["entityCount"] != float64(0) || c.synced.Load() != 0 {
			t.Fatal("expected complete empty inventory")
		}
	})
}

func TestTrialRetireAndRebind(t *testing.T) {
	c := testPairConnector(t)
	c.parent = nil
	b := Binding{Broker: "mqtt://localhost", TopicRoot: "fixture", BridgeID: "retire"}
	old := storeUnbindFixture(t, c, b)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Do(ctx, "unbind", object{"force": true, "bridge_id": b.BridgeID}); err == nil || !c.pending.Load() {
		t.Fatal("interruption not persisted")
	}
	out, err := c.Do(t.Context(), "unbind", object{"yes": true})
	if err != nil || obj(out)["local_only"] != true {
		t.Fatal("retry widened retirement")
	}
	checkUnbound(t, c)
	fresh := storeUnbindFixture(t, c, b)
	if fresh.BindingID == old.BindingID {
		t.Fatal("reused binding identity")
	}
	if _, err := c.Do(t.Context(), "unbind", object{"force": true, "bridge_id": b.BridgeID, "binding_id": old.BindingID}); err == nil {
		t.Fatal("stale confirmation accepted")
	}
	if current, err := c.load(); err != nil || current != fresh {
		t.Fatal("new binding changed")
	}
}
