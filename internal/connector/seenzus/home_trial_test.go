package seenzus

import (
	"context"
	"encoding/json"
	"errors"
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
	"testing"
	"testing/synctest"
	"time"
)

type homeTrialLamp struct {
	*syncFixturePool
	calls int
}

func lampSnapshot(state string) pool.Snapshot {
	v := fixtureSnapshot(1)
	d := &v.Devices[0]
	d.ID = "lamp"
	d.Sources = []pool.Source{{ID: "entry", Domain: "xiaomi_home", Title: "Fixture"}}
	d.Entities = []pool.Entity{{ID: "light.trial", DeviceID: d.ID, Domain: "light", Name: "Lamp", State: state, Available: true}}
	return v
}
func (p *homeTrialLamp) PrepareControl(domain, service string, body object, person bool) (func(context.Context) (any, error), error) {
	if person || domain != "light" || body["entity_id"] != "light.trial" || (service != "turn_on" && service != "turn_off") {
		return nil, unavailable()
	}
	return func(context.Context) (any, error) {
		p.calls++
		if service == "turn_off" {
			p.replace(lampSnapshot("off"))
			return nil, errors.New("simulated lost response")
		}
		p.replace(lampSnapshot("on"))
		return object{"states": []object{{"entity_id": "light.trial", "state": "on"}}}, nil
	}, nil
}

// Inspect gateway publications only. Receiver-side binding and freshness
// checks require the application. This session never retries a write.
func TestHomeTrialLamp(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		p := &homeTrialLamp{syncFixturePool: &syncFixturePool{changed: make(chan struct{})}}
		c := &Connector{pool: p, root: root}
		b := Binding{Broker: "mqtt://localhost", BridgeID: "bridge", SourceID: "source", BindingID: "A", TopicRoot: "fixture"}

		for round := 0; round < 2; round++ {
			func() {
				ctx, stop := context.WithCancel(t.Context())
				m := &syncClient{base: routes(b).base}
				var lost mqtt.ConnectionLostHandler
				go c.sessionWithClient(ctx, b, func(opts *mqtt.ClientOptions) mqtt.Client { lost = opts.OnConnectionLost; return m })
				defer func() {
					stop()
					synctest.Wait()
					if !m.closed.Load() {
						t.Error("disconnect")
					}
				}()
				startup := m.take()
				commands, results, acks := 0, 0, 0
				request := func(id, path string, status int, wantState string) []publication {
					t.Helper()
					raw := object{"msgId": id, "method": "GET", "path": path}
					if path == "turn_on" || path == "turn_off" {
						raw = object{"msgId": id, "method": "POST", "path": "/api/services/light/" + path, "body": object{"entity_id": "light.trial"}, "operationKey": id}
					}
					data, _ := json.Marshal(raw)
					msg := &syncMessage{topic: m.base + "/command/" + id, data: data}
					commands++
					m.handler(m, msg)
					synctest.Wait()
					if !msg.acked.Load() {
						t.Fatal("missing ACK", id)
					}
					acks++
					events := m.take()
					before := results
					for _, e := range events {
						if e.topic == "result/"+id {
							if id == "lost" && (e.data["error"] != nil || obj(e.data["data"])["message"] != "Service execution could not be confirmed") {
								t.Fatal("unexpected write outcome")
							}
							results++
							if e.data["bridgeId"] != b.BridgeID || e.data["msgId"] != id || e.data["status"] != float64(status) || e.data["success"] != (status == 200) {
								t.Fatal("result", id, e.data["status"])
							}
							if wantState != "" && obj(e.data["data"])["state"] != wantState {
								t.Fatal("readback", id)
							}
						}
					}
					if results != before+1 {
						t.Fatal("result count", id)
					}
					return events
				}
				const catalogPath = "/api/seenzus/device-catalog"
				const read = "/api/states/light.trial"
				refresh := func(id string, n int) {
					t.Helper()
					ev := request(id, catalogPath, 200, "")
					if len(ev) != 2 {
						t.Fatal("refresh events", len(ev))
					}
					checkCatalog(t, ev[1], "command", id)
					j := ev[1].data
					if j["bridgeId"] != b.BridgeID || j["deviceCount"] != float64(n) || j["entityCount"] != float64(n) || j["eventId"] == nil || j["eventId"] != obj(ev[0].data["data"])["eventId"] {
						t.Fatal("catalog mismatch")
					}

				}
				if round == 0 {
					for _, ev := range startup {
						if ev.topic == "catalog" && ev.data != nil {
							t.Fatal("premature snapshot")
						}
					}
					if ev := request("pending", catalogPath, 503, ""); len(ev) != 1 || p.calls != 0 {
						t.Fatal("unready refresh published data or wrote device")
					}
					p.replace(fixtureSnapshot(0))
					m.take()
					refresh("empty", 0)
					p.replace(pool.Snapshot{})
					tomb := m.take()
					if len(tomb) != 1 || tomb[0].topic != "catalog" || tomb[0].data != nil || !tomb[0].retained || tomb[0].qos != 1 || c.synced.Load() != 0 {
						t.Fatal("missing clear")
					}

					p.replace(lampSnapshot("off"))
					m.take()
					refresh("before", 1)
					request("initial", read, 200, "off")
					if p.calls != 0 {
						t.Fatal("write before command")
					}
					request("on", "turn_on", 200, "")
					if p.calls != 1 {
						t.Fatal("expected one switch-on call")
					}
					request("confirmed", read, 200, "on")
					if p.calls != 1 {
						t.Fatal("first write count")
					}
					request("lost", "turn_off", 503, "")
					if p.calls != 2 {
						t.Fatal("unknown write count")
					}
					request("observe", read, 200, "off")
					t.Log("A: pending 503 -> empty complete 0 -> clear -> before complete 1; reads off/on/off, writes confirmed=1 unknown=1")
				} else {
					if len(startup) != 3 || startup[2].data["state"] != "off" {
						t.Fatal("reconnect snapshot", len(startup))
					}
					checkCatalog(t, startup[1], "startup_snapshot", "")
					if _, ok := startup[1].data["correlationMsgId"]; ok {
						t.Fatal("startup borrowed a refresh ID")
					}
					refresh("after", 1)
					if p.calls != 2 {
						t.Fatal("unexpected write on reconnect")
					}
					request("observeagain", read, 200, "off")
					t.Log("A reconnect: after complete 1; startup uncorrelated; read off")
				}
				time.Sleep(2 * time.Second)
				if commands != []int{8, 2}[round] || p.calls != 2 || commands != results || commands != acks || len(m.take()) != 0 {
					t.Fatal("unexpected work", p.calls)
				}
				if round == 0 {
					lost(m, errors.New("simulated disconnect"))
					synctest.Wait()
					if !m.closed.Load() {
						t.Fatal("old session still open")
					}
				}
				t.Logf("round=%d requests=%d results=%d ACKs=%d cumulative calls=%d", round, commands, results, acks, p.calls)
			}()
		}
	})
}

// Deliberately inject a duplicate into the gateway, separately from the
// read-only reconnect trace. This does not test client retry policy.
func TestHomeTrialUnknownReplay(t *testing.T) {
	root := t.TempDir()
	p := &homeTrialLamp{syncFixturePool: &syncFixturePool{view: lampSnapshot("on"), changed: make(chan struct{})}}
	b := Binding{Broker: "mqtt://localhost", BridgeID: "bridge", SourceID: "source", BindingID: "A", TopicRoot: "fixture"}
	for _, id := range []string{"first", "duplicate"} {
		c := &Connector{pool: p, root: root}
		req := command{Method: "POST", Path: "/api/services/light/turn_off", MsgID: id, OperationKey: "lost", Body: object{"entity_id": "light.trial"}}
		reply := c.dispatch(t.Context(), b, req)
		wire := result(b, id, reply.outcome)
		if wire["success"] != false || reply.Status != 503 || wire["error"] != nil || obj(wire["data"])["message"] != "Service execution could not be confirmed" || p.calls != 1 {
			t.Fatal("unknown result not preserved", id, reply.Status, p.calls)
		}
		t.Logf("%s status=%d cumulative calls=%d", id, reply.Status, p.calls)
	}
}
