package seenzus

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

// A controlled pool keeps four ordinary GETs pending until the test releases
// them. The broker and both MQTT peers use the normal transport implementation.
type pausedPool struct {
	generation uint64
	mu         sync.Mutex
	ready      bool
	changed    chan struct{}
	entered    chan struct{}
	release    chan struct{}
	entity     pool.Entity
}

func (p *pausedPool) View() (pool.Snapshot, <-chan struct{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := pool.Snapshot{Generation: p.generation, Ready: p.ready, EngineVersion: "fixture"}
	if p.ready {
		s.Devices = []pool.Device{{ID: "fixture", Name: "room", Entities: []pool.Entity{p.entity}}}
	}
	return s, p.changed
}
func (p *pausedPool) setReady(v bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ready && !v {
		p.generation++
	}
	p.ready = v
	close(p.changed)
	p.changed = make(chan struct{})
}
func (p *pausedPool) Do(ctx context.Context, _ string, _ object) (any, error) {
	select {
	case p.entered <- struct{}{}:
	default:
	}
	select {
	case <-p.release:
		return p.entity, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (p *pausedPool) Call(context.Context, string, string, object, bool) (any, error) {
	return nil, unavailable()
}

func TestRealBrokerBoundedAdmissionAndCatalogValidity(t *testing.T) {
	raw := os.Getenv("SEENZUS_GATEWAY_TEST_BROKER")
	if raw == "" {
		t.Skip("set SEENZUS_GATEWAY_TEST_BROKER to a dedicated loopback mqtt:// address")
	}
	u, e := url.Parse(raw)
	if e != nil || u.Scheme != "mqtt" || !net.ParseIP(u.Hostname()).IsLoopback() {
		t.Fatal("test requires a dedicated loopback broker")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	b, err := binding(object{"broker": raw, "bridge_id": "fixture", "topic_root": "seenzus-gateway-contract/" + uuid()})
	if err != nil {
		t.Fatal(err)
	}
	route := routes(b)
	observer := mqtt.NewClient(clientOptions(b).SetClientID("observe-" + uuid()))
	if !wait(ctx, observer.Connect()) {
		t.Fatal("broker connection failed")
	}
	defer observer.Disconnect(100)
	defer func() {
		for _, topic := range []string{"catalog", "presence"} {
			observer.Publish(route.path(topic), 1, true, []byte{}).WaitTimeout(time.Second)
		}
	}()
	catalogs := make(chan bool, 16)
	replies := make(chan object, 64)
	if !wait(ctx, observer.SubscribeMultiple(map[string]byte{route.path("result/+"): 1, route.path("catalog"): 1}, func(_ mqtt.Client, msg mqtt.Message) {
		var payload object
		_ = json.Unmarshal(msg.Payload(), &payload)
		if msg.Topic() == route.path("catalog") {
			catalogs <- payload["isComplete"] == true
			return
		}
		if str(payload["msgId"]) == strings.TrimPrefix(msg.Topic(), route.path("result/")) {
			replies <- payload
		}
	})) {
		t.Fatal("subscribe failed")
	}
	p := &pausedPool{ready: true, changed: make(chan struct{}), entered: make(chan struct{}, 4), release: make(chan struct{}), entity: pool.Entity{ID: "sensor.fixture", Domain: "sensor", DeviceID: "fixture", State: "21", Available: true, Attributes: object{}}}
	c := &Connector{root: t.TempDir(), pool: p}
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { c.session(run, b); close(done) }()
	defer func() { stop(); <-done }()
	expectCatalog := func(want bool) {
		t.Helper()
		for {
			select {
			case <-ctx.Done():
				t.Fatal("catalog transition timeout")
			case got := <-catalogs:
				if got == want {
					return
				}
			}
		}
	}
	expectCatalog(true)
	send := func(n int, qos byte) {
		t.Helper()
		id := strconv.Itoa(n)
		req, _ := json.Marshal(object{"method": "GET", "path": "/api/states/sensor.fixture", "msgId": "request-" + id})
		if !wait(ctx, observer.Publish(route.path("command/"+id), qos, false, req)) {
			t.Fatal("could not publish normal sensor read")
		}
	}
	for i := 0; i < 4; i++ {
		send(i, 0)
	}
	for i := 0; i < 4; i++ {
		select {
		case <-p.entered:
		case <-ctx.Done():
			t.Fatal("read workers unavailable")
		}
	}
	for i := 4; i < 20; i++ {
		send(i, 0)
	}
	// These eight normal QoS-1 reads arrive with every execution slot occupied.
	for i := 20; i < 28; i++ {
		send(i, 1)
	}
	seen := map[string]bool{}
	checkReplies := func(count, code int) {
		t.Helper()
		for i := 0; i < count; i++ {
			select {
			case <-ctx.Done():
				t.Fatal("missing correlated result")
			case r := <-replies:
				id := str(r["msgId"])
				if seen[id] || r["status"] != float64(code) {
					t.Fatalf("unexpected status for %s: %v", id, r["status"])
				}
				seen[id] = true
			}
		}
	}
	checkReplies(8, 429)
	close(p.release)
	checkReplies(20, 200)
	p.setReady(false)
	expectCatalog(false)
	// A new subscription must also see no retained complete catalog. A subsequent
	// QoS-1 barrier provides an ordered end to retained deliveries on that session.
	fresh := mqtt.NewClient(clientOptions(b).SetClientID("fresh-" + uuid()))
	if !wait(ctx, fresh.Connect()) {
		t.Fatal("subscriber connection failed")
	}
	defer fresh.Disconnect(100)
	probe := make(chan bool, 4)
	if !wait(ctx, fresh.Subscribe(route.path("#"), 1, func(_ mqtt.Client, m mqtt.Message) {
		if m.Topic() == route.path("catalog") && m.Retained() {
			probe <- false
		}
		if m.Topic() == route.path("barrier") {
			probe <- true
		}
	})) {
		t.Fatal("fresh subscription failed")
	}
	if !wait(ctx, observer.Publish(route.path("barrier"), 1, false, "ready")) {
		t.Fatal("barrier publish failed")
	}
	select {
	case ok := <-probe:
		if !ok {
			t.Fatal("unavailable pool still had a retained catalog")
		}
	case <-ctx.Done():
		t.Fatal("missing barrier")
	}
	p.setReady(true)
	expectCatalog(true)
}

func (p *pausedPool) PrepareControl(domain, service string, body object, person bool) (func(context.Context) (any, error), error) {
	if _, err := p.Call(context.Background(), domain, service, body, true); err != nil {
		return nil, err
	}
	return func(ctx context.Context) (any, error) { return p.Call(ctx, domain, service, body, false) }, nil
}
