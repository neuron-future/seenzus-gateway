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

// The subscriber can observe a state before its publisher has the PUBACK.
type observedPublisher struct {
	mqtt.Client
	topic  string
	sent   chan mqtt.Token
	cancel context.CancelFunc
}

func (m *observedPublisher) Publish(topic string, qos byte, retain bool, payload interface{}) mqtt.Token {
	token := m.Client.Publish(topic, qos, retain, payload)
	if topic == m.topic && qos == 1 {
		select {
		case m.sent <- token:
		default:
			m.cancel()
		}
	}
	return token
}

// A controlled pool keeps four ordinary GETs pending until the test releases
// them. The broker and both MQTT peers use the normal transport implementation.
type pausedPool struct {
	generation uint64
	mu         sync.Mutex
	ready      bool
	changed    chan struct{}
	entered    chan struct{}
	release    chan struct{}
	armed      bool
	done       <-chan struct{}
	entity     pool.Entity
}

func (p *pausedPool) View() (pool.Snapshot, <-chan struct{}) {
	p.mu.Lock()
	armed := p.armed
	p.mu.Unlock()
	if armed {
		select {
		case p.entered <- struct{}{}:
		default:
		}
		select {
		case <-p.release:
		case <-p.done:
		}
	}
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
func (p *pausedPool) Do(context.Context, string, object) (any, error) { return nil, unavailable() }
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
	// A stalled consumer must fail the test, not strand the MQTT callback.
	report := func(ch chan bool, value bool) {
		select {
		case ch <- value:
		case <-ctx.Done():
		default:
			cancel()
		}
	}
	states := make(chan string, 32)
	catalogs := make(chan bool, 16)
	replies := make(chan object, 64)
	if !wait(ctx, observer.SubscribeMultiple(map[string]byte{route.path("result/+"): 1, route.path("catalog"): 1, route.path("state/sensor.fixture"): 1}, func(_ mqtt.Client, msg mqtt.Message) {
		var payload object
		if msg.Topic() == route.path("catalog") && len(msg.Payload()) == 0 {
			report(catalogs, false)
			return
		}
		if json.Unmarshal(msg.Payload(), &payload) != nil {
			cancel()
			return
		}
		if msg.Topic() == route.path("state/sensor.fixture") {
			select {
			case states <- str(payload["correlationMsgId"]):
			case <-ctx.Done():
			default:
				cancel()
			}
			return
		}
		if msg.Topic() == route.path("catalog") {
			report(catalogs, payload["isComplete"] == true)
			return
		}
		if msg.Qos() != 1 || msg.Retained() || str(payload["msgId"]) != strings.TrimPrefix(msg.Topic(), route.path("result/")) {
			cancel()
			return
		}
		select {
		case replies <- payload:
		case <-ctx.Done():
		default:
			cancel()
		}
	})) {
		t.Fatal("subscribe failed")
	}
	p := &pausedPool{done: ctx.Done(), ready: true, changed: make(chan struct{}), entered: make(chan struct{}, 4), release: make(chan struct{}), entity: pool.Entity{ID: "sensor.fixture", Domain: "sensor", DeviceID: "fixture", State: "21", Available: true, Attributes: object{}}}
	c := &Connector{root: t.TempDir(), pool: p}
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	sent := make(chan mqtt.Token, 32)
	go func() {
		defer close(done)
		c.sessionWithClient(run, b, func(opts *mqtt.ClientOptions) mqtt.Client {
			return &observedPublisher{mqtt.NewClient(opts), route.path("state/sensor.fixture"), sent, cancel}
		})
	}()
	drain := sync.OnceFunc(func() {
		stop()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("session did not drain")
		}
	})
	defer drain()
	expectCatalog := func(want bool) {
		t.Helper()
		for {
			select {
			case <-ctx.Done():
				t.Fatal("catalog transition timeout", want, "session connected", c.connected.Load())
			case <-done:
				t.Fatal("early disconnect")
			case got := <-catalogs:
				if got == want {
					return
				}
			}
		}
	}
	defer func() {
		select {
		case <-p.release:
		default:
			close(p.release)
		}
	}()
	expectCatalog(true)
	select {
	case id := <-states:
		if id != "" {
			t.Fatal("unexpected initial state")
		}
	case <-ctx.Done():
		t.Fatal("initial state missing")
	}
	p.mu.Lock()
	p.armed = true
	p.mu.Unlock()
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
	// The first four occupy workers. The next sixteen fill the queue.
	// Match the echoed payload IDs, not just counts or the incoming topic.
	expected := make(map[string]int)
	for i := 0; i < 28; i++ {
		code := 200
		if i >= 20 {
			code = 429
		}
		expected["request-"+strconv.Itoa(i)] = code
	}
	checkReplies := func(count, code int) {
		t.Helper()
		for i := 0; i < count; i++ {
			select {
			case <-ctx.Done():
				t.Fatal("missing correlated result")
			case r := <-replies:
				id := str(r["msgId"])
				if expected[id] != code || r["success"] != (code == 200) || r["status"] != float64(code) {
					t.Fatalf("unexpected status for %s: %v", id, r["status"])
				}
				delete(expected, id)
			}
		}
	}
	checkReplies(8, 429)
	close(p.release)
	checkReplies(20, 200)
	// A 200 receipt precedes its state readback. Changing generation during
	// an in-flight readback can retire that transport by design.
	seenStates := map[string]bool{}
	for i := 0; i < 20; i++ {
		select {
		case <-ctx.Done():
			t.Fatal("missing state")
		case id := <-states:
			seenStates[id] = true
		}
	}
	for i := 0; i < 20; i++ {
		if !seenStates["request-"+strconv.Itoa(i)] {
			t.Fatal("missing correlated state", i)
		}
	}
	for range 20 {
		select {
		case <-ctx.Done():
			t.Fatal("missing publish")
		case token := <-sent:
			if !wait(ctx, token) {
				t.Fatal("missing PUBACK")
			}
		}
	}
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
			report(probe, false)
		}
		if m.Topic() == route.path("barrier") {
			report(probe, true)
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
	drain()
	if ctx.Err() != nil || len(expected) != 0 || len(replies) != 0 {
		t.Fatal("incomplete or extra responses")
	}
}

func (p *pausedPool) PrepareControl(domain, service string, body object, person bool) (func(context.Context) (any, error), error) {
	if _, err := p.Call(context.Background(), domain, service, body, true); err != nil {
		return nil, err
	}
	return func(ctx context.Context) (any, error) { return p.Call(ctx, domain, service, body, false) }, nil
}
