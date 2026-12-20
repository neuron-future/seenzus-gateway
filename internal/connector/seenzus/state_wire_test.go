package seenzus

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
)

type serviceTimePool struct {
	*syncFixturePool
	offUpdated any
}

func (p *serviceTimePool) PrepareControl(_, service string, body object, _ bool) (func(context.Context) (any, error), error) {
	row := object{"entity_id": body["entity_id"], "attributes": object{}, "state": "on", "last_updated": "2026-12-16T17:01:03Z"}
	if service == "turn_off" {
		row["state"] = "off"
		if p.offUpdated == nil {
			delete(row, "last_updated")
		} else {
			row["last_updated"] = p.offUpdated
		}
	}
	return func(context.Context) (any, error) { return object{"states": []object{row}}, nil }, nil
}

func TestMQTTServiceObservationOnWire(t *testing.T) {
	for _, tc := range []struct {
		name    string
		updated any
		publish bool
	}{
		{"absent", nil, true},
		{"empty", "", true},
		{"invalid", "unparseable", true},
		{"equal", "2026-12-17T01:01:03+08:00", true},
		{"older", "2026-12-16T17:01:02Z", false},
		{"newer", "2026-12-16T17:01:04Z", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				v := fixtureSnapshot(1)
				e := &v.Devices[0].Entities[0]
				e.ID, e.Domain, e.State, e.LastUpdated = "switch.fixture", "switch", "off", "2026-12-16T17:01:01Z"
				p := &serviceTimePool{&syncFixturePool{view: v, changed: make(chan struct{})}, tc.updated}
				c := &Connector{pool: p, root: root}
				b := Binding{Broker: "wss://localhost/mqtt", TopicRoot: "fixture", BridgeID: "time"}
				topics := routes(b)
				wire, broker := net.Pipe()
				ctx, cancel := context.WithCancel(t.Context())
				opts := clientOptions(b).SetCustomOpenConnectionFn(func(*url.URL, mqtt.ClientOptions) (net.Conn, error) { return wire, nil })
				done := make(chan struct{})
				go func() { defer close(done); c.sessionWithOptions(ctx, b, opts, mqtt.NewClient) }()
				defer func() { cancel(); broker.Close(); wire.Close(); <-done }()
				serveStartup(t, broker)
				if msg := readPipePublish(t, broker); msg.TopicName != topics.path("state/"+e.ID) || msg.Qos != 0 {
					t.Fatal("missing cached startup state")
				}
				silence := func() {
					t.Helper()
					_ = broker.SetReadDeadline(time.Now().Add(time.Millisecond))
					if pkt, err := packets.ReadPacket(broker); err == nil {
						t.Fatalf("unexpected publication %v", pkt)
					} else if n, ok := err.(net.Error); !ok || !n.Timeout() {
						t.Fatal(err)
					}
				}
				command := func(id, state string, publish bool) {
					t.Helper()
					cmd := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
					cmd.TopicName = topics.path("command/" + id)
					cmd.Payload, _ = json.Marshal(object{"method": "POST", "path": "/api/services/switch/turn_" + state, "msgId": id, "body": object{"entity_id": e.ID}})
					if err := cmd.Write(broker); err != nil {
						t.Fatal(err)
					}
					result := readPipePublish(t, broker)
					var data object
					if result.Qos != 1 || result.TopicName != topics.path("result/"+id) || json.Unmarshal(result.Payload, &data) != nil || data["status"] != float64(200) {
						t.Fatal("successful result must arrive first")
					}
					silence()
					ackPipe(t, broker, result)
					if publish {
						msg := readPipePublish(t, broker)
						var payload object
						if msg.Qos != 1 || msg.TopicName != topics.path("state/"+e.ID) || json.Unmarshal(msg.Payload, &payload) != nil || payload["state"] != state || payload["correlationMsgId"] != id {
							t.Fatal("wrong correlated state")
						}
						ackPipe(t, broker, msg)
					}
					silence()
				}
				command("first", "on", true)
				command("second", "off", tc.publish)
			})
		})
	}
}

func TestMQTTStateWindowOnWire(t *testing.T) {
	for _, tc := range []struct {
		name, op       string
		size, reserved int
	}{
		// Exercise the original three on-wire lengths at full precision.
		{"under", "readback", 65527, 65527}, {"at", "diff", 65536, 65536}, {"over", "diff", 65537, 65537},
		// At whole seconds these exact original reservations now stay
		// large across the boundary, or shrink without changing class.
		{"padded-first", "readback", 65537, 65537}, {"padded-last", "diff", 65546, 65546}, {"always-large", "diff", 65537, 65547},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, fence, broker, b := fencedPipe(t, nil)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				pub := &sessionPublisher{client: client, binding: b, topics: routes(b), ws: true, stateGate: make(chan struct{}, 1), sessionCtx: ctx, sessionCancel: cancel, fenceTransport: fence.Fence}
				defer pub.closeClient(0)
				big := pub.job(ctx, "catalog", pub.topics.path("catalog"), true, make([]byte, 70000))
				if pub.send(ctx, big) != admitted {
					t.Fatal("catalog rejected")
				}
				first := readPipePublish(t, broker)
				if tc.name == "under" || tc.name == "at" || tc.name == "over" {
					time.Sleep(time.Nanosecond)
				}
				j := boundaryStateJob(t, ctx, pub, tc.op, tc.reserved)
				sent := make(chan sendDecision, 1)
				go func() { sent <- pub.send(ctx, j) }()
				synctest.Wait()
				queue, wire := 20*time.Second, 12*time.Second
				if tc.size > 65536 {
					queue, wire = 45*time.Second, 20*time.Second
					time.Sleep(time.Second)
					if client.started.Load() != 1 {
						t.Fatal("two large frames in flight")
					}
					ackPipe(t, broker, first)
				}
				msg := readPipePublish(t, broker)
				var raw bytes.Buffer
				if err := msg.Write(&raw); err != nil {
					t.Fatal(err)
				}
				ackPipe(t, broker, msg)
				if <-sent != admitted || !j.wait(ctx) {
					t.Fatal("state unconfirmed")
				}
				var body object
				if json.Unmarshal(msg.Payload, &body) != nil || body["ts"] != j.stamp.Format(time.RFC3339Nano) {
					t.Fatal("wrong on-wire timestamp")
				}
				if raw.Len() != tc.size || msg.TopicName != j.topic || j.size != raw.Len() || j.queueDeadline.Sub(j.queued) != queue || j.wireDeadline.Sub(j.handoff) != wire {
					t.Fatalf("wire=%d job=%d queue=%s wire budget=%s", raw.Len(), j.size, j.queueDeadline.Sub(j.queued), j.wireDeadline.Sub(j.handoff))
				}
				if tc.size <= 65536 {
					if !pub.queue.large {
						t.Fatal("small PUBACK released catalog window")
					}
					ackPipe(t, broker, first)
				}
				if !big.wait(ctx) || pub.queue.large || pub.queue.busy || pub.queue.diffs != 0 || len(pub.queue.waiting) != 0 {
					t.Fatal("window leaked")
				}
			})
		})
	}
}
