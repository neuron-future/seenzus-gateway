package seenzus

import (
	"context"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

type updateSpy struct{ calls atomic.Int32 }

func (s *updateSpy) Wake() { s.calls.Add(1) }
func (*updateSpy) Status() map[string]any {
	return object{"state": "ready", "latest_version": "2.0.0", "notes_summary": "private test note", "notes_url": "https://example.invalid/notes", "staged_sha256": "not-for-broker"}
}

const untrustedWake = `{"type":"update_check","url":"http://127.0.0.1:1/fake","version":"9.0.0","msgId":"attacker","operationKey":"inject","method":"POST","path":"/api/services/light/turn_on","body":{"sha256":"forged","apply":true}}`

func TestUpdateWakeIgnoresParametersAndThrottles(t *testing.T) {
	spy := new(updateSpy)
	c := NewWithUpdates(t.TempDir(), nil, spy)
	b := Binding{Broker: "mqtt://127.0.0.1:1", BridgeID: "fixture"}
	for id, raw := range map[string]string{
		"first":        untrustedWake,
		"second":       `{"event":"update_check","body":{"yes":true}}`,
		"third":        `{"method":"post","path":"/api/seenzus/update_check","msgId":"ignored"}`,
		"update_check": `{"version":"9.0.0","path":"ignored"}`,
	} {
		req, ok := parseCommand(id, []byte(raw))
		if !ok || req.MsgID != id || req.Method != "POST" || req.Path != "/api/seenzus/update_check" || req.Body != nil || req.OperationKey != "" {
			t.Fatalf("untrusted parameters survived: %+v", req)
		}
	}
	wake, _ := parseCommand("request", []byte(untrustedWake))
	for _, bad := range []Binding{{}, {Broker: b.Broker, BridgeID: b.BridgeID, Retiring: true}} {
		if c.dispatch(t.Context(), bad, wake).Status != 403 {
			t.Fatal("inactive binding accepted")
		}
	}
	c.pending.Store(true)
	if c.dispatch(t.Context(), b, wake).Status != 403 {
		t.Fatal("retiring session accepted a wake")
	}
	c.pending.Store(false)
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if c.dispatch(stopped, b, wake).Status != 403 || spy.calls.Load() != 0 {
		t.Fatal("stale session woke updater")
	}
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			if c.dispatch(t.Context(), b, wake).Status != 202 {
				t.Error("wake denied")
			}
		})
	}
	wg.Wait()
	if spy.calls.Load() != 1 {
		t.Fatal("wake burst was not throttled")
	}
	c.lastWake = time.Now().Add(-61 * time.Second)
	if c.dispatch(t.Context(), b, wake).Status != 202 || spy.calls.Load() != 2 {
		t.Fatal("wake never resumed")
	}
	p := c.presence(b, "online")
	if p["bridgeVersion"] != config.BuildVersion || p["latestVersion"] != "2.0.0" || p["updateAvailable"] != true {
		t.Fatal("bad update presence")
	}
	raw, _ := json.Marshal(p)
	for _, s := range []string{"example.invalid", "private test note", "not-for-broker", "9.0.0"} {
		if strings.Contains(string(raw), s) {
			t.Fatalf("unexpected presence content: %s", s)
		}
	}
}

func TestRealBrokerUpdateWake(t *testing.T) {
	raw := os.Getenv("SEENZUS_GATEWAY_TEST_BROKER")
	if raw == "" {
		t.Skip("set SEENZUS_GATEWAY_TEST_BROKER to a dedicated loopback mqtt:// address")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "mqtt" || !net.ParseIP(u.Hostname()).IsLoopback() {
		t.Fatal("test requires a dedicated loopback broker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	b, err := binding(object{"broker": raw, "bridge_id": "fixture", "topic_root": "seenzus-gateway-updates/" + uuid()})
	if err != nil {
		t.Fatal(err)
	}
	route := routes(b)
	peer := mqtt.NewClient(clientOptions(b).SetClientID("observe-" + uuid()))
	if !wait(ctx, peer.Connect()) {
		t.Fatal("connect failed")
	}
	defer peer.Disconnect(100)
	defer func() {
		for _, topic := range []string{"command/retained", "catalog", "presence"} {
			peer.Publish(route.path(topic), 1, true, []byte{}).WaitTimeout(time.Second)
		}
	}()
	replies := make(chan object, 8)
	if !wait(ctx, peer.Subscribe(route.path("result/+"), 1, func(_ mqtt.Client, m mqtt.Message) {
		var v object
		if json.Unmarshal(m.Payload(), &v) == nil {
			select {
			case replies <- v:
			case <-ctx.Done():
			}
		}
	})) {
		t.Fatal("subscribe failed")
	}
	send := func(id string, retain bool) {
		t.Helper()
		if !wait(ctx, peer.Publish(route.path("command/"+id), 1, retain, untrustedWake)) {
			t.Fatal("publish failed")
		}
	}
	expect := func(id string, status float64) {
		t.Helper()
		select {
		case got := <-replies:
			if got["msgId"] != id || got["status"] != status {
				t.Fatalf("unexpected wake result: %v", got)
			}
		case <-ctx.Done():
			t.Fatal("reply timed out")
		}
	}
	send("retained", true)
	spy := new(updateSpy)
	c := &Connector{root: t.TempDir(), pool: &pausedPool{changed: make(chan struct{})}, updates: spy}
	run, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); c.session(run, b) }()
	defer func() { stop(); <-done }()
	expect("retained", 403)
	if spy.calls.Load() != 0 {
		t.Fatal("retained message executed")
	}
	for _, id := range []string{"first", "again"} {
		send(id, false)
		expect(id, 202)
		if spy.calls.Load() != 1 {
			t.Fatalf("%s: wake count %d", id, spy.calls.Load())
		}
	}
}
