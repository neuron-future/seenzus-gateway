package seenzus

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/gorilla/websocket"
)

func boundaryReadWS(broker *websocket.Conn) (packets.ControlPacket, error) {
	kind, data, err := broker.ReadMessage()
	if err != nil {
		return nil, err
	}
	if kind != websocket.BinaryMessage {
		return nil, fmt.Errorf("nonbinary WebSocket packet")
	}
	return packets.ReadPacket(bytes.NewReader(data))
}

func boundaryWriteWS(broker *websocket.Conn, packet packets.ControlPacket) error {
	var raw bytes.Buffer
	if err := packet.Write(&raw); err != nil {
		return err
	}
	return broker.WriteMessage(websocket.BinaryMessage, raw.Bytes())
}

func boundaryWSS(t *testing.T) (*sessionPublisher, *observedClient, *websocket.Conn, context.Context) {
	t.Helper()
	stopped := make(chan struct{})
	ready := make(chan *websocket.Conn, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrade := websocket.Upgrader{Subprotocols: []string{"mqtt"}}
		broker, err := upgrade.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer broker.Close()
		broker.SetReadDeadline(time.Now().Add(3 * time.Second))
		packet, err := boundaryReadWS(broker)
		if _, ok := packet.(*packets.ConnectPacket); err != nil || !ok {
			t.Error("missing MQTT CONNECT", err)
			return
		}
		if err = boundaryWriteWS(broker, packets.NewControlPacket(packets.Connack)); err != nil {
			t.Error(err)
			return
		}
		broker.SetReadDeadline(time.Time{})
		ready <- broker
		<-stopped
	}))
	t.Cleanup(func() { close(stopped); server.Close() })
	b := Binding{Broker: strings.Replace(server.URL, "https://", "wss://", 1) + "/mqtt", TopicRoot: "fixture", BridgeID: "boundary"}
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	opts := clientOptions(b).SetTLSConfig(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}).SetKeepAlive(0)
	opts.SetHTTPHeaders(http.Header{})
	fence := attachTransportFence(opts)
	client := &observedClient{Client: mqtt.NewClient(opts), disconnected: make(chan time.Time, 2)}
	ctx, cancel := context.WithCancel(t.Context())
	pub := &sessionPublisher{client: client, binding: b, topics: routes(b), ws: true,
		stateGate: make(chan struct{}, 1), sessionCtx: ctx, sessionCancel: cancel,
		fenceTransport: fence.Fence, attempt: newAttempt(b)}
	t.Cleanup(func() { cancel(); fence.Fence(); pub.closeClient(0); pub.handoffs.Wait(); pub.acks.Wait() })
	tok := client.Connect()
	if !tok.WaitTimeout(4*time.Second) || tok.Error() != nil {
		t.Fatal("local TLS/WebSocket MQTT handshake failed", tok.Error())
	}
	return pub, client, <-ready, ctx
}

func boundaryPublishPacket(t *testing.T, broker *websocket.Conn) *packets.PublishPacket {
	t.Helper()
	broker.SetReadDeadline(time.Now().Add(3 * time.Second))
	p, err := boundaryReadWS(broker)
	v, ok := p.(*packets.PublishPacket)
	if err != nil || !ok {
		t.Fatalf("wanted PUBLISH, got %T, %v", p, err)
	}
	return v
}

func boundaryACK(t *testing.T, broker *websocket.Conn, msg *packets.PublishPacket) {
	t.Helper()
	ack := packets.NewControlPacket(packets.Puback).(*packets.PubackPacket)
	ack.MessageID = msg.MessageID
	if err := boundaryWriteWS(broker, ack); err != nil {
		t.Fatal(err)
	}
}

func TestMQTTBoundaryWSSCatalog(t *testing.T) {
	pub, client, broker, ctx := boundaryWSS(t)
	big := pub.job(ctx, "catalog", pub.topics.path("catalog"), true, make([]byte, 74000))
	if pub.send(ctx, big) != admitted {
		t.Fatal("catalog rejected")
	}
	first := boundaryPublishPacket(t, broker)
	j := boundaryStateJob(t, ctx, pub, "diff", 65546)
	w := j.watch
	for ns, want := range map[int64]int{0: 65536, 100: 65544} {
		raw, err := json.Marshal(stateAt(pub.binding, w.entity, w.source, w.id, time.Unix(1800000000, ns).UTC().Format(time.RFC3339Nano)))
		if err != nil || mqttFrameBytes(j.topic, len(raw), 1) != want {
			t.Fatal("incorrect boundary fixture")
		}
	}
	sent := make(chan sendDecision, 1)
	go func() { sent <- pub.send(ctx, j) }()
	boundary := time.Now().Truncate(time.Second).Add(3100 * time.Millisecond)
	time.Sleep(time.Until(boundary))
	pub.queue.mu.Lock()
	waiting := len(pub.queue.waiting) == 1 && pub.queue.waiting[0] == j && !pub.queue.busy && pub.queue.large
	pub.queue.mu.Unlock()
	if !waiting || client.started.Load() != 1 {
		t.Fatal("lost queue position or concurrent large frames")
	}
	other := fixtureSnapshot(2).Devices[0].Entities[1]
	small := pub.stateJob(ctx, "readback", stateSnapshot{}, stateDiff{entity: other}, "command", "test")
	if pub.send(ctx, small) != admitted {
		t.Fatal("small state blocked")
	}
	msg := boundaryPublishPacket(t, broker)
	if msg.TopicName != small.topic || mqttFrameBytes(msg.TopicName, len(msg.Payload), msg.Qos) > 65536 {
		t.Fatal("wrong bypass frame")
	}
	boundaryACK(t, broker, msg)
	if !small.wait(ctx) || client.started.Load() != 2 {
		t.Fatal("small ACK released large window")
	}
	released := time.Now()
	boundaryACK(t, broker, first)
	state := boundaryPublishPacket(t, broker)
	boundaryACK(t, broker, state)
	if <-sent != admitted || !big.wait(ctx) || !j.wait(ctx) {
		t.Fatal("queue failed to drain")
	}
	var wire bytes.Buffer
	var body object
	if state.Write(&wire) != nil || wire.Len() != 65546 || state.TopicName != j.topic || json.Unmarshal(state.Payload, &body) != nil || body["ts"] != j.stamp.Format(time.RFC3339Nano) || j.stamp.Before(released) || j.stamp.After(j.handoff) || j.handoff.Sub(released) > time.Second || j.wireDeadline.Sub(j.handoff) != 20*time.Second {
		t.Fatal("wrong admission or timestamp")
	}
	t.Logf("whole=65536 +100ns=65544 wire=%d queued=%s afterACK=%s", wire.Len(), j.handoff.Sub(j.queued), j.handoff.Sub(released))
}

func TestMQTTBoundaryWSSGate(t *testing.T) {
	pub, client, _, ctx := boundaryWSS(t)
	pub.stateGate <- struct{}{}
	defer func() { <-pub.stateGate }()
	j := boundaryStateJob(t, ctx, pub, "diff", 65546)
	sent := make(chan sendDecision, 1)
	go func() { sent <- pub.send(ctx, j) }()
	select {
	case decision := <-sent:
		if decision != stopped || time.Since(j.queued) < 20*time.Second || !j.handoff.IsZero() || client.started.Load() != 0 || pub.queue.busy {
			t.Fatal("incorrect gate expiry")
		}
		t.Logf("gate elapsed=%s publishes=%d", time.Since(j.queued), client.started.Load())
	case <-time.After(20200 * time.Millisecond):
		pub.sessionCancel()
		<-sent
		t.Fatalf("gate still blocked at %s queue=%s publishes=%d", time.Since(j.queued), j.queueDeadline.Sub(j.queued), client.started.Load())
	}
}
