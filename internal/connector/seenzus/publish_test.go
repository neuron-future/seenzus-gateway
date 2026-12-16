package seenzus

import (
	"bytes"
	"context"
	"net"
	"net/url"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
)

// Exercise actual Paho admission and PUBACK handling without an external broker.
// After the initial catalog the broker stops reading, backing up the writer.
type observedClient struct {
	mqtt.Client
	started, admitted atomic.Int32
	disconnected      chan time.Time
	disconnects       atomic.Int32
	quiesce           atomic.Uint32
}

func (c *observedClient) Publish(topic string, qos byte, retained bool, value any) mqtt.Token {
	c.started.Add(1)
	token := c.Client.Publish(topic, qos, retained, value)
	c.admitted.Add(1)
	return token
}

func (c *observedClient) Disconnect(ms uint) {
	c.quiesce.Store(uint32(ms))
	c.disconnects.Add(1)
	select {
	case c.disconnected <- time.Now():
	default:
	}
	c.Client.Disconnect(ms)
}

func serveStartup(t *testing.T, broker net.Conn) {
	t.Helper()
	for _, kind := range []byte{packets.Connect, packets.Subscribe, packets.Publish, packets.Publish} {
		req, err := packets.ReadPacket(broker)
		if err != nil {
			t.Error(err)
			return
		}
		var reply packets.ControlPacket
		switch v := req.(type) {
		case *packets.ConnectPacket:
			reply = packets.NewControlPacket(packets.Connack)
		case *packets.SubscribePacket:
			ack := packets.NewControlPacket(packets.Suback).(*packets.SubackPacket)
			ack.MessageID, ack.ReturnCodes = v.MessageID, []byte{1}
			reply = ack
		case *packets.PublishPacket:
			ack := packets.NewControlPacket(packets.Puback).(*packets.PubackPacket)
			ack.MessageID = v.MessageID
			reply = ack
		default:
			t.Errorf("expected startup packet %d, got %T", kind, req)
			return
		}
		if err := reply.Write(broker); err != nil {
			t.Error(err)
			return
		}
	}
}

func TestMQTTPahoShutdownBudget(t *testing.T) {
	for _, phase := range []string{"admission", "offlineAdmission", "token", "offlineWritten", "offlineUnwritten"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				wire, broker := net.Pipe()
				defer wire.Close()
				defer broker.Close()
				go serveStartup(t, broker)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				p := &syncFixturePool{view: fixtureSnapshot(0), changed: make(chan struct{})}
				c := &Connector{pool: p}
				b := Binding{Broker: "mqtt://localhost", TopicRoot: "fixture", BridgeID: "pipe"}
				client := &observedClient{disconnected: make(chan time.Time, 2)}
				done := make(chan struct{})
				go func() {
					defer close(done)
					opts := clientOptions(b).SetKeepAlive(0).SetCustomOpenConnectionFn(func(*url.URL, mqtt.ClientOptions) (net.Conn, error) { return wire, nil })
					c.sessionWithOptions(ctx, b, opts, func(opts *mqtt.ClientOptions) mqtt.Client {
						client.Client = mqtt.NewClient(opts)
						return client
					})
				}()
				synctest.Wait()
				if !c.connected.Load() || client.admitted.Load() != 2 {
					t.Fatal("session handshake incomplete")
				}
				if phase == "admission" || phase == "offlineAdmission" {
					// Block one packet on net.Pipe and another in Paho's relay to the writer.
					client.Client.Publish("fixture/a", 0, false, []byte("a"))
					client.Client.Publish("fixture/b", 0, false, []byte("b"))
				}
				if phase == "admission" || phase == "token" {
					p.replace(fixtureSnapshot(1))
					synctest.Wait()
					if client.started.Load() != 3 || (client.admitted.Load() == 3) != (phase == "token") {
						t.Fatal("wrong initial blocking phase")
					}
				}
				start := time.Now()
				cancel()
				synctest.Wait()
				wantCalls := int32(3)
				wait := time.Second
				var quiesce uint32
				switch phase {
				case "admission":
					wait = 0 // The contaminated session cannot publish an offline packet.
				case "token":
					wait = 0
				case "offlineWritten":
					if m := readPipePublish(t, broker); m.Qos != 1 {
						t.Fatal("missing offline frame")
					}
					synctest.Wait()
					quiesce = 100
				}
				// A synchronous fence can also wake the blocked Publish before
				// the observer runs. Its return does not mean a packet was written.
				if client.started.Load() != wantCalls || (phase != "admission" && (client.admitted.Load() == 3) != (phase != "offlineAdmission")) {
					t.Fatal("unexpected offline admission", client.started.Load(), client.admitted.Load())
				}
				if phase == "admission" || phase == "token" {
					if _, err := packets.ReadPacket(broker); err == nil {
						t.Fatal("packet after shutdown fence")
					}
				}
				time.Sleep(wait)
				synctest.Wait()
				select {
				case at := <-client.disconnected:
					if at.Sub(start) != wait || client.quiesce.Load() != quiesce {
						t.Fatal("incorrect shutdown deadline or quiesce", at.Sub(start), client.quiesce.Load())
					}
				default:
					t.Fatal("did not disconnect on time")
				}
				broker.Close()
				time.Sleep(4 * time.Second)
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Fatal("session did not drain")
				}
				if client.admitted.Load() != wantCalls || client.disconnects.Load() != 1 {
					t.Fatal("abandoned Paho calls did not exit")
				}
			})
		})
	}
}

func TestMQTTPublishSharedDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		client := &syncClient{}
		client.setHook(func(publication) mqtt.Token {
			time.Sleep(3 * time.Second)
			return &syncToken{done: make(chan struct{})}
		})
		pub := sessionPublisher{client: client}
		if pub.publish(t.Context(), "result", "result/test", false, object{}, 0) || time.Since(start) != 10*time.Second {
			t.Fatal("PUBACK reset the admission deadline", time.Since(start))
		}
	})
}

func TestMQTTPahoAbandonedAdmission(t *testing.T) {

	t.Run("retirement", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			client, f, broker, b := fencedPipe(t, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pub := &sessionPublisher{client: client, topics: routes(b), fenceTransport: f.Fence, sessionCtx: ctx}
			fillPipe(client.Client)
			done := make(chan bool, 1)
			go func() { done <- pub.retire(ctx) }()
			synctest.Wait()
			if client.started.Load() != 1 || client.admitted.Load() != 0 {
				t.Fatal("retirement admission did not block")
			}
			start := time.Now()
			cancel()
			synctest.Wait()
			if time.Now() != start || !pub.abandoned.Load() || client.disconnects.Load() != 1 || client.quiesce.Load() != 0 {
				t.Fatal("retirement failed to fence")
			}
			checkFencedPipe(t, f, broker)
			if <-done || time.Since(start) > 4*time.Second {
				t.Fatal("retirement failed to join within admission timeout")
			}
			if client.admitted.Load() != 1 || client.disconnects.Load() != 1 {
				t.Fatal("retirement did not drain")
			}
		})
	})
	for _, phase := range []string{"queued", "gate", "handing_off", "admitted"} {
		t.Run("empty/"+phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, f, broker, b := fencedPipe(t, nil)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				v := fixtureSnapshot(2)
				pool := &syncFixturePool{view: v, changed: make(chan struct{})}
				pub := &sessionPublisher{client: client, connector: &Connector{pool: pool}, binding: b, topics: routes(b), fenceTransport: f.Fence, sessionCtx: ctx, sessionCancel: cancel, stateGate: make(chan struct{}, 1)}
				defer pub.closeClient(0)
				stream := snapshotStream{pending: make(chan snapshotJob, 1)}
				stream.replace(ctx, 2, "old", pub.captureView().states(v.Devices[0].Entities))
				old := <-stream.pending
				if phase == "gate" {
					pub.stateGate <- struct{}{}
					defer func() { <-pub.stateGate }()
				}
				if phase == "queued" {
					pub.queue.batchFrames = snapshotBatchSize
					pub.queue.lastFrame = time.Now()
				}
				if phase == "handing_off" {
					fillPipe(client.Client)
				}
				go pub.snapshot(old.ctx, old.snapshot, "full_snapshot", old.id)
				synctest.Wait()
				if (client.started.Load() == 0) != (phase == "queued" || phase == "gate") || (client.admitted.Load() == 1) != (phase == "admitted") {
					t.Fatal("wrong phase")
				}
				empty := response{outcome: outcome{Status: 200, Data: []object{}}, fullSnapshotReady: true}
				done := make(chan bool, 1)
				go func() {
					ok := pub.sendResult(ctx, "empty", 3, empty)
					if ok {
						stream.replace(ctx, 3, "empty", empty.fullSnapshot)
					}
					done <- ok
				}()
				synctest.Wait()
				if phase == "handing_off" {
					readPipePublish(t, broker)
					readPipePublish(t, broker)
				}
				if phase != "queued" && phase != "gate" {
					msg := readPipePublish(t, broker)
					if msg.Qos != 0 || !bytes.Contains(msg.Payload, []byte(`"correlationMsgId":"old"`)) {
						t.Fatal("in-flight state not completed first")
					}
				}
				msg := readPipePublish(t, broker)
				if msg.TopicName != pub.topics.path("result/empty") || !bytes.Contains(msg.Payload, []byte(`"data":[]`)) {
					t.Fatal("expected empty result next")
				}
				ackPipe(t, broker, msg)
				if !<-done {
					t.Fatal("result failed")
				}
				stream.replace(ctx, 1, "late", old.snapshot)
				time.Sleep(2 * snapshotBatchPause)
				synctest.Wait()
				if len(stream.pending) != 0 || stream.latest != 3 || stream.cancel != nil {
					t.Fatal("late ACK restored old stream")
				}
				go func() { done <- pub.publish(ctx, "heartbeat", pub.topics.path("presence"), true, object{}, 0) }()
				msg = readPipePublish(t, broker)
				if msg.TopicName != pub.topics.path("presence") {
					t.Fatal("old frame after result")
				}
				ackPipe(t, broker, msg)
				if !<-done || client.disconnects.Load() != 0 || f.conn.fenced.Load() {
					t.Fatal("empty result broke healthy transport")
				}
			})
		})
	}
}

func TestMQTTOfflineDeadlinePrecedesHandoffJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &syncFixturePool{view: fixtureSnapshot(0), changed: make(chan struct{})}
		c := &Connector{pool: p}
		b := Binding{Broker: "mqtt://localhost", TopicRoot: "fixture", BridgeID: "fixture"}
		m := &syncClient{base: routes(b).base}
		release := make(chan struct{})
		var entered, exited atomic.Bool
		m.setHook(func(e publication) mqtt.Token {
			if e.topic == "presence" && e.data["status"] == "offline" {
				entered.Store(true)
				<-release
				exited.Store(true)
			}
			return nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.sessionWithClient(ctx, b, func(*mqtt.ClientOptions) mqtt.Client { return m })
		}()
		synctest.Wait()
		cancel()
		time.Sleep(time.Second - time.Millisecond)
		synctest.Wait()
		if !entered.Load() || m.closed.Load() {
			t.Fatal("offline budget ended early")
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if !m.closed.Load() {
			t.Fatal("offline fence missed deadline")
		}
		select {
		case <-done:
			t.Fatal("session left a live Publish")
		default:
		}
		close(release)
		<-done
		if !exited.Load() {
			t.Fatal("handoff not joined")
		}
		rows := c.history.status()["records"].([]mqttExit)
		if len(rows) != 1 || rows[0].Trigger != "abandon:offline:deadline" || rows[0].Admit != 1000 || rows[0].Kind != "shutdown" {
			t.Fatal("wrong offline decision")
		}
	})
}
