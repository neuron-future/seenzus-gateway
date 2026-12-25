package seenzus

import (
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
	"testing"
	"testing/synctest"
)

func TestCatalogStatusRequiresCurrentPublication(t *testing.T) {
	testSyncSession(t, fixtureSnapshot(1), func(t *testing.T, m *syncClient, p *syncFixturePool, c *Connector) {
		c.root = t.TempDir()
		check := func(ready bool, n int64) {
			t.Helper()
			s := c.status(Binding{Broker: "fixture.invalid"})
			if s["catalog_ready"] != ready || s["device_count"] != n {
				t.Errorf("want ready=%t count=%d, got ready=%v count=%v", ready, n, s["catalog_ready"], s["device_count"])
			}
		}
		m.take()
		check(true, 1)
		p.replace(pool.Snapshot{})
		m.take()
		check(false, 0)
		ack := make(chan struct{})
		m.setHook(func(e publication) mqtt.Token {
			if e.topic == "catalog" {
				return &syncToken{done: ack}
			}
			return nil
		})
		p.replace(fixtureSnapshot(0))
		synctest.Wait()
		check(false, 0)
		close(ack)
		synctest.Wait()
		check(true, 0)
		c.connected.Store(false)
		check(false, 0)
	})
}
