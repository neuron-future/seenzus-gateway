package seenzus

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

type countedSwitch struct{ calls int }

func (p *countedSwitch) View() (pool.Snapshot, <-chan struct{}) {
	return pool.Snapshot{Ready: true}, nil
}
func (p *countedSwitch) Do(context.Context, string, object) (any, error) { return nil, nil }
func (p *countedSwitch) Call(_ context.Context, _, _ string, _ object, dry bool) (any, error) {
	if !dry {
		p.calls++
	}
	return object{"states": []map[string]any{}}, nil
}

func TestHistoricalBrokerIdentityAcrossRebindAndRestore(t *testing.T) {
	cases := []struct{ name, old, new string }{
		{"implicit-to-explicit", "mqtt://Room.Gateway", "mqtt://room.gateway:1883"},
		{"explicit-to-implicit", "mqtt://Room.Gateway:1883", "mqtt://room.gateway"},
		{"secure", "mqtts://Room.Gateway:8883", "mqtts://room.gateway"},
		{"ws", "ws://Room.Gateway/custom", "ws://room.gateway:80/custom"},
		{"wss", "wss://Room.Gateway:443/custom", "wss://room.gateway/custom"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			err := config.Init(root, config.Settings{Listen: "127.0.0.1:1", EnginePort: 2, BrokerPort: 3})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			device := &countedSwitch{}
			c := &Connector{root: root, pool: device}
			bind := func(raw string) Binding {
				t.Helper()
				_, err := c.Do(ctx, "bind", object{"manual": true, "broker": raw, "bridge_id": "fixture"})
				if err != nil {
					t.Fatal(err)
				}
				b, err := c.load()
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
			old := bind(tc.old)
			q := command{MsgID: "delivery-1", OperationKey: "operation-1", Method: "POST", Path: "/api/services/switch/toggle", Body: object{"entity_id": "switch.fixture"}}
			legacyID := digest([]string{old.Broker, old.TopicRoot, old.BridgeID, old.SourceID, q.OperationKey})
			fp := digest([]any{q.Method, q.Path, q.Body})
			history := map[string]record{legacyID: {Fingerprint: fp, Completed: &outcome{Status: 200, Data: []any{}}}}
			if e := config.WritePrivate(root, operationsFile, history); e != nil {
				t.Fatal(e)
			}
			current := bind(tc.new)
			// Saving an alternate form of the same endpoint must not change the WS request path.
			if !sameBinding(old, current) || mqttURL(old) != mqttURL(current) {
				t.Fatal("equivalent binding changed transport")
			}
			q.MsgID = "redelivery"
			if r := c.dispatch(ctx, current, q); r.Status != 200 || device.calls != 0 {
				t.Fatal("redelivered legacy toggle issued a second call")
			}
			if e := SyncOperations(root); e != nil {
				t.Fatal(e)
			}
			path := filepath.Join(root, "private", operationDB)
			snapshot, e := os.ReadFile(path)
			if e != nil {
				t.Fatal(e)
			}
			q.OperationKey = "after-snapshot"
			if r := c.dispatch(ctx, current, q); r.Status != 200 || device.calls != 1 {
				t.Fatal("new toggle did not execute exactly once")
			}
			if e = os.WriteFile(path, snapshot, 0600); e != nil {
				t.Fatal(e)
			}
			if e = config.WritePrivate(root, bindingFile, old); e != nil {
				t.Fatal(e)
			}
			if e = SyncOperations(root); e != nil {
				t.Fatal(e)
			}
			c = &Connector{root: root, pool: device}
			restored, e := c.load()
			if e != nil {
				t.Fatal(e)
			}
			if r := c.dispatch(ctx, restored, q); r.Status != 200 || device.calls != 1 {
				t.Fatal("restore rewound equivalent-broker operation")
			}
			q.OperationKey = "operation-1"
			if r := c.dispatch(ctx, restored, q); r.Status != 200 || device.calls != 1 {
				t.Fatal("restore lost legacy operation")
			}
		})
	}
}

func TestBrokerIdentitySeparatesAuthoritiesAndPreservesLegacyConflicts(t *testing.T) {
	if brokerIdentity("ws://LOCALHOST/first") != brokerIdentity("ws://localhost:80/second") ||
		brokerIdentity("mqtts://LOCALHOST:8883") == brokerIdentity("mqtt://localhost:1883") ||
		brokerIdentity("mqtt://localhost:1884") == brokerIdentity("mqtt://localhost") ||
		brokerIdentity("mqtt://[::1]") != "mqtt://[::1]:1883" {
		t.Fatal("incorrect broker authority scope")
	}
	root := t.TempDir()
	c := New(root, nil)
	b := Binding{Broker: "mqtt://localhost", BridgeID: "fixture"}
	req := command{Method: "POST", Path: "/api/services/switch/toggle", OperationKey: "key", Body: object{"entity_id": "switch.fixture"}}
	fp := digest([]any{req.Method, req.Path, req.Body})
	key := func(raw string) string {
		return digest([]string{raw, b.TopicRoot, b.BridgeID, b.SourceID, req.OperationKey})
	}
	old := map[string]record{key("mqtt://localhost"): {Fingerprint: fp, Completed: &outcome{Status: 200}}, key("mqtt://localhost:1883"): {Fingerprint: "different"}}
	if e := config.WritePrivate(root, operationsFile, old); e != nil {
		t.Fatal(e)
	}
	if _, reply := c.claim(b, req); reply == nil || reply.Error != "idempotency_conflict" {
		t.Fatal("inconsistent historical fingerprints allowed execution")
	}
	other := b
	other.Broker = "mqtt://localhost:1884"
	if id, r := c.claim(other, req); id == "" || r != nil {
		t.Fatal("unrelated broker was fenced")
	}
}

func (p *countedSwitch) PrepareControl(domain, service string, body object, person bool) (func(context.Context) (any, error), error) {
	if _, err := p.Call(context.Background(), domain, service, body, true); err != nil {
		return nil, err
	}
	return func(ctx context.Context) (any, error) { return p.Call(ctx, domain, service, body, false) }, nil
}

func TestIPv6ZoneCaseInDialAndOperationIdentity(t *testing.T) {
	c := New(t.TempDir(), nil)
	q := command{MsgID: "same-message", Method: "POST", Path: "/api/services/switch/toggle"}
	for _, zone := range []string{"UPLINK", "uplink"} {
		b, err := binding(object{"bridge_id": "fixture", "broker": "mqtt://[FE80::1%25" + zone + "]"})
		if err != nil {
			t.Fatal(err)
		}
		addr := "[fe80::1%25" + zone + "]:1883"
		if mqttURL(b) != "tcp://"+addr || brokerIdentity(b.Broker) != "mqtt://"+addr {
			t.Fatal("lost zone on MQTT endpoint", zone)
		}
		key, replay := c.claim(b, q)
		if key == "" || replay != nil {
			t.Fatal("different interfaces shared a command claim", zone)
		}
		_, replay = c.claim(b, q)
		if replay == nil {
			t.Fatal("same-interface redelivery escaped its command claim", zone)
		}
	}
}
