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
}

func (c *observedClient) Publish(topic string, qos byte, retained bool, value any) mqtt.Token {
	c.started.Add(1)
	token := c.Client.Publish(topic, qos, retained, value)
	c.admitted.Add(1)
	return token
}

func (c *observedClient) Disconnect(ms uint) {
	c.disconnected <- time.Now()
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
	for _, phase := range []string{"admission", "token"} {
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
				client := &observedClient{disconnected: make(chan time.Time, 1)}
				done := make(chan struct{})
				go func() {
					defer close(done)
					c.sessionWithClient(ctx, b, func(opts *mqtt.ClientOptions) mqtt.Client {
						opts.SetKeepAlive(0).SetCustomOpenConnectionFn(func(*url.URL, mqtt.ClientOptions) (net.Conn, error) { return wire, nil })
						client.Client = mqtt.NewClient(opts)
						return client
					})
				}()
				synctest.Wait()
				if !c.connected.Load() || client.admitted.Load() != 2 {
					t.Fatal("session handshake incomplete")
				}
				if phase == "admission" {
					// Block one packet on net.Pipe and another in Paho's relay to the writer.
					client.Client.Publish("fixture/a", 0, false, []byte("a"))
					client.Client.Publish("fixture/b", 0, false, []byte("b"))
				}
				p.replace(fixtureSnapshot(1))
				synctest.Wait()
				if client.started.Load() != 3 || (client.admitted.Load() == 3) != (phase == "token") {
					t.Fatal("wrong initial blocking phase", client.started.Load(), client.admitted.Load())
				}
				start := time.Now()
				cancel()
				synctest.Wait()
				if client.started.Load() != 4 || (client.admitted.Load() == 4) != (phase == "token") {
					t.Fatal("session cancellation failed to start offline presence promptly", client.started.Load(), client.admitted.Load())
				}
				time.Sleep(time.Second)
				synctest.Wait()
				select {
				case at := <-client.disconnected:
					if at.Sub(start) != time.Second {
						t.Fatal("incorrect offline deadline", at.Sub(start))
					}
				default:
					t.Fatal("offline deadline exceeded")
				}
				broker.Close()
				time.Sleep(4 * time.Second)
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Fatal("session did not drain")
				}
				if client.admitted.Load() != 4 {
					t.Fatal("abandoned Paho calls did not exit")
				}
			})
		})
	}
}

func TestMQTTPublishSharedDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		pending := admit(t.Context(), func() mqtt.Token {
			time.Sleep(3 * time.Second)
			return &syncToken{done: make(chan struct{})}
		})
		if pending.wait(t.Context()) || time.Since(start) != 10*time.Second {
			t.Fatal("PUBACK reset the admission deadline", time.Since(start))
		}
	})
}
