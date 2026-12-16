package seenzus

import (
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
	for _, phase := range []string{"admission", "offlineAdmission", "token"} {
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
				if phase != "token" {
					// Block one packet on net.Pipe and another in Paho's relay to the writer.
					client.Client.Publish("fixture/a", 0, false, []byte("a"))
					client.Client.Publish("fixture/b", 0, false, []byte("b"))
				}
				if phase != "offlineAdmission" {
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
					wantCalls = 4
					quiesce = 100
				}
				if client.started.Load() != wantCalls || (client.admitted.Load() == 4) != (phase == "token") {
					t.Fatal("unexpected offline admission", client.started.Load(), client.admitted.Load())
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
		pending := (&sessionPublisher{}).admit(t.Context(), nil, func() mqtt.Token {
			time.Sleep(3 * time.Second)
			return &syncToken{done: make(chan struct{})}
		})
		if pending.wait(t.Context()) || time.Since(start) != 10*time.Second {
			t.Fatal("PUBACK reset the admission deadline", time.Since(start))
		}
	})
}

func TestMQTTPahoAbandonedAdmission(t *testing.T) {
	for _, op := range []string{"empty", "retirement"} {
		t.Run(op, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				wire, broker := net.Pipe()
				defer wire.Close()
				defer broker.Close()
				b := Binding{Broker: "mqtt://localhost", TopicRoot: "fixture", BridgeID: "abandon"}
				opts := clientOptions(b).SetKeepAlive(0).SetCustomOpenConnectionFn(func(*url.URL, mqtt.ClientOptions) (net.Conn, error) { return wire, nil })
				fence := attachTransportFence(opts)
				client := &observedClient{Client: mqtt.NewClient(opts), disconnected: make(chan time.Time, 2)}
				go func() {
					if _, err := packets.ReadPacket(broker); err != nil {
						t.Error(err)
						return
					}
					if err := packets.NewControlPacket(packets.Connack).Write(broker); err != nil {
						t.Error(err)
					}
				}()
				if tok := client.Connect(); !tok.WaitTimeout(time.Second) || tok.Error() != nil {
					t.Fatal("handshake failed")
				}
				v := fixtureSnapshot(1)
				p := &syncFixturePool{view: v, changed: make(chan struct{})}
				pub := &sessionPublisher{connector: &Connector{pool: p}, client: client, binding: b, topics: routes(b), stateGate: make(chan struct{}, 1), fenceTransport: fence.Fence}
				defer pub.closeClient(100)
				stream := snapshotStream{pending: make(chan snapshotJob, 1)}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var result mqtt.Token
				var empty stateSnapshot
				var ack *packets.PubackPacket
				if op == "empty" {
					stream.replace(ctx, 1, "old", pub.captureView().states(v.Devices[0].Entities))
					p.replace(fixtureSnapshot(0))
					empty = pub.captureView().states(nil)
					result = client.Client.Publish(pub.topics.path("result/empty"), 1, false, []byte(`{"msgId":"empty","success":true,"status":200,"data":[]}`))
					packet, err := packets.ReadPacket(broker)
					if err != nil {
						t.Fatal(err)
					}
					ack = packets.NewControlPacket(packets.Puback).(*packets.PubackPacket)
					ack.MessageID = packet.(*packets.PublishPacket).MessageID
					p.replace(fixtureSnapshot(1))
				}
				// Fill the writer and its relay. Neither can progress until the broker reads.
				for _, topic := range []string{"fixture/first", "fixture/second"} {
					client.Client.Publish(topic, 0, false, []byte("fixture"))
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					if op == "empty" {
						old := <-stream.pending
						pub.snapshot(old.ctx, old.snapshot, "full_snapshot", old.id)
					} else if pub.retire(ctx) {
						t.Error("unconfirmed retirement succeeded")
					}
				}()
				synctest.Wait()
				if client.started.Load() != 1 || client.admitted.Load() != 0 {
					t.Fatal("expected blocked Paho admission")
				}
				start := time.Now()
				if op == "empty" {
					if err := ack.Write(broker); err != nil {
						t.Fatal(err)
					}
					if !result.WaitTimeout(time.Second) || result.Error() != nil {
						t.Fatal("empty result not acknowledged")
					}
					stream.replace(ctx, 2, "empty", empty)
				} else {
					cancel()
				}
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Fatal("worker stuck on Paho admission")
				}
				if !pub.abandoned.Load() || client.disconnects.Load() != 1 || client.quiesce.Load() != 0 || len(pub.stateGate) != 0 || !start.Equal(time.Now()) {
					t.Fatal("expected immediate abort with gate released")
				}
				// Disconnect(0) is asynchronous. The peer must see the pipe close,
				// not a late state or tombstone when backpressure is released.
				_ = broker.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
				for {
					packet, err := packets.ReadPacket(broker)
					if err != nil {
						if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
							t.Fatal("transport still open")
						}
						break
					}
					msg, ok := packet.(*packets.PublishPacket)
					if !ok || (msg.TopicName != "fixture/first" && msg.TopicName != "fixture/second") {
						t.Fatal("late packet reached broker after cancellation")
					}
				}
				time.Sleep(4 * time.Second)
				synctest.Wait()
				if client.admitted.Load() != 1 || client.disconnects.Load() != 1 {
					t.Fatal("admission leaked or duplicate disconnect")
				}
			})
		})
	}
}
