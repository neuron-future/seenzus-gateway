package seenzus

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

// Model a slow reader with bounded chunks, independently delayed ACKs and
// actual Paho writes. Virtual time makes the 30-second heartbeat deterministic.
type chunkReader struct{ io.Reader }

func (r chunkReader) Read(b []byte) (int, error) {
	if len(b) > 1 {
		time.Sleep(25 * time.Millisecond)
	}
	return r.Reader.Read(b[:min(len(b), 8192)])
}

type meteredClient struct {
	mqtt.Client
	t               *testing.T
	active          atomic.Int32
	mu              sync.Mutex
	pending         map[string][]mqtt.Token
	peak            map[string]int
	frames, bytes   int
	last            time.Time
	large           []string
	singles, rounds int
}

func (m *meteredClient) Publish(topic string, qos byte, retain bool, value any) mqtt.Token {
	if m.active.Add(1) != 1 {
		m.t.Error("concurrent Publish")
	}
	defer m.active.Add(-1)
	n := mqttFrameBytes(topic, len(value.([]byte)), qos)
	m.mu.Lock()
	defer m.mu.Unlock()
	class := ""
	switch {
	case qos == 0:
		class = "snapshot"
		if time.Since(m.last) >= 75*time.Millisecond {
			m.frames, m.bytes = 0, 0
		}
		m.frames++
		m.bytes += n
		if m.frames > 12 || (m.frames > 1 && m.bytes > 16<<10) {
			m.t.Error("exceeded shared batch allowance")
		}
		if n > 16<<10 {
			m.singles++
		}
		if m.frames == 12 {
			m.rounds++
		}
		m.last = time.Now()
	case n > 64<<10:
		if n < 140000 || n > 200000 {
			m.t.Errorf("unexpected recovery frame size %d", n)
		}
		m.large = append(m.large, topic)
		class = "large"
	case strings.Contains(topic, "/state/"):
		class = "diff"
	}
	tok := m.Client.Publish(topic, qos, retain, value)
	if class != "" {
		outstanding := m.pending[class][:0]
		for _, prev := range m.pending[class] {
			select {
			case <-prev.Done():
			default:
				outstanding = append(outstanding, prev)
			}
		}
		m.pending[class] = append(outstanding, tok)
		m.peak[class] = max(m.peak[class], len(outstanding)+1)
	}
	return tok
}

func TestMQTTCongestedTransport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, f, broker, b := fencedPipe(t, nil)
		m := &meteredClient{Client: client, t: t, pending: map[string][]mqtt.Token{}, peak: map[string]int{}}
		v := fixtureSnapshot(538)
		for _, d := range v.Devices {
			for i := range d.Entities {
				e := &d.Entities[i]
				e.Name += strings.Repeat("n", 113)
				e.Attributes["padding"] = strings.Repeat("a", 65)
			}
		}
		v.Devices[0].Entities[5].Attributes["padding"] = strings.Repeat("b", 17<<10)
		p := &syncFixturePool{view: v, changed: make(chan struct{})}
		c := &Connector{pool: p}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		pub := &sessionPublisher{client: m, binding: b, connector: c, topics: routes(b), stateGate: make(chan struct{}, 1), sessionCtx: ctx, sessionCancel: stop, fenceTransport: f.Fence}
		defer pub.closeClient(0)
		view := pub.captureView()
		get := func(id, path string) response {
			return c.dispatch(ctx, b, command{MsgID: id, Method: "GET", Path: path})
		}
		cat, states := get("catalog", "/api/seenzus/device-catalog"), get("states", "/api/states")
		// Delay the first large PUBACK. Small interactive messages must get
		// through while both another result and a forced catalog are waiting.
		hold := make(chan struct{})
		var counts [2]atomic.Int32
		var peer sync.WaitGroup
		peer.Go(func() {
			for {
				pkt, err := packets.ReadPacket(chunkReader{broker})
				if err != nil {
					return
				}
				msg, ok := pkt.(*packets.PublishPacket)
				if !ok {
					return
				}
				if msg.Qos == 0 {
					var frame struct{ Source string }
					if json.Unmarshal(msg.Payload, &frame) != nil {
						t.Error("invalid snapshot")
					}
					switch frame.Source {
					case "startup_snapshot":
						counts[0].Add(1)
					case "full_snapshot":
						counts[1].Add(1)
					default:
						t.Error("wrong source")
					}
					continue
				}
				peer.Go(func() {
					if msg.TopicName == pub.topics.path("result/catalog") {
						<-hold
					}
					time.Sleep(150 * time.Millisecond)
					ack := packets.NewControlPacket(packets.Puback).(*packets.PubackPacket)
					ack.MessageID = msg.MessageID
					if ack.Write(broker) != nil {
						t.Error("PUBACK failed")
					}
				})
			}
		})
		var senders sync.WaitGroup
		issue := func(fn func() bool) {
			senders.Go(func() {
				if !fn() {
					t.Error("publication failed")
				}
			})
		}
		issue(func() bool { return pub.sendResult(ctx, "catalog", 1, cat) })
		synctest.Wait()
		issue(func() bool {
			_, ok := pub.retainCatalog(ctx, cat.catalogSnapshot, "command", "catalog", true, cat.catalog)
			return ok
		})
		for i := range 3 {
			seq := uint64(i + 2)
			issue(func() bool { return pub.sendResult(ctx, "states", seq, states) })
		}
		heartbeat := func() bool {
			return pub.publish(ctx, "heartbeat", pub.topics.path("presence"), true, c.presence(b, "online"), 0)
		}
		if !heartbeat() {
			t.Fatal("heartbeat blocked by large result")
		}
		close(hold)
		start := time.Now()
		snapshot := states.fullSnapshot
		snapshot.sequence = 4
		senders.Go(func() { pub.snapshot(ctx, snapshot, "startup_snapshot", "") })
		var diffs []stateDiff
		for _, e := range snapshot.entities[:40] {
			diffs = append(diffs, stateDiff{e, true})
		}
		issue(func() bool { return pub.publishDiffs(ctx, view, diffs, nil) })
		// Start the full stream after the result barrier has been acknowledged.
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if len(m.large) != 5 || m.large[4] != pub.topics.path("catalog") || time.Since(start) > 3*time.Second {
			t.Fatal("recovery stalled or retained catalog cut ahead of a result", len(m.large))
		}
		senders.Go(func() { pub.snapshot(ctx, snapshot, "full_snapshot", "states") })
		time.Sleep(27 * time.Second)
		if !heartbeat() || counts[0].Load()+counts[1].Load() >= 1076 {
			t.Fatal("heartbeat missed overlap")
		}
		senders.Wait()
		pub.acks.Wait()
		synctest.Wait()
		if counts[0].Load() != 538 || counts[1].Load() != 538 || m.peak["diff"] != 4 || m.peak["snapshot"] != 1 || m.peak["large"] != 1 || m.rounds == 0 || m.singles != 2 {
			t.Fatal("incomplete or unbounded sending", counts[0].Load(), counts[1].Load(), m.peak, m.singles, m.rounds)
		}
		broker.Close()
		peer.Wait()
	})
}

// Reproduce the WAN recovery burst with the real session, scheduler and Paho.
// Only the WSS socket is replaced. Each large PUBACK costs nine virtual seconds.
func TestMQTTWSSRecoveryBudgets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wire, broker := net.Pipe()
		defer broker.Close()
		defer wire.Close()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := &syncFixturePool{changed: make(chan struct{})}
		c := &Connector{pool: p}
		b := Binding{Broker: "wss://localhost/mqtt", TopicRoot: "fixture", BridgeID: "pipe"}
		topics := routes(b)
		opts := clientOptions(b).SetCustomOpenConnectionFn(func(*url.URL, mqtt.ClientOptions) (net.Conn, error) { return wire, nil })
		m := &meteredClient{t: t, pending: map[string][]mqtt.Token{}, peak: map[string]int{}}
		done := make(chan bool, 1)
		go func() {
			done <- c.sessionWithOptions(ctx, b, opts, func(o *mqtt.ClientOptions) mqtt.Client {
				m.Client = mqtt.NewClient(o)
				return m
			})
		}()
		serveStartup(t, broker)
		synctest.Wait()
		if !c.connected.Load() {
			t.Fatal("session did not come online")
		}
		request := func(id, path string) {
			msg := packets.NewControlPacket(packets.Publish).(*packets.PublishPacket)
			msg.TopicName = topics.path("command/" + id)
			msg.Payload, _ = json.Marshal(object{"method": "GET", "path": path, "msgId": id})
			if err := msg.Write(broker); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		// Drain writes immediately. Only the large PUBACKs are slow.
		frames := make(chan *packets.PublishPacket, 8)
		var lastSnapshot atomic.Bool
		go func() {
			for {
				packet, err := packets.ReadPacket(broker)
				if err != nil {
					return
				}
				msg, ok := packet.(*packets.PublishPacket)
				if !ok {
					return
				}
				if msg.Qos == 0 {
					var payload struct{ CorrelationMsgID string }
					if json.Unmarshal(msg.Payload, &payload) == nil && payload.CorrelationMsgID == "two" {
						lastSnapshot.Store(true)
					}
					continue
				}
				frames <- msg
			}
		}()
		read := func(topic string, large bool) *packets.PublishPacket {
			t.Helper()
			synctest.Wait()
			select {
			case msg := <-frames:
				n := mqttFrameBytes(msg.TopicName, len(msg.Payload), msg.Qos)
				if msg.TopicName != topics.path(topic) || msg.Qos != 1 || (large && (n < 160000 || n > 164000)) || (!large && n > 64<<10) {
					t.Fatal("unexpected recovery packet", msg.TopicName, n)
				}
				return msg
			default:
				t.Fatalf("missing %s, diagnostics %v", topic, c.history.status())
				return nil
			}
		}
		// Start the burst six seconds into the heartbeat period, so the
		// third large frame is awaiting confirmation at the first tick.
		time.Sleep(6 * time.Second)
		v := fixtureSnapshot(1)
		v.Devices[0].Model = strings.Repeat("n", 161500)
		v.Devices[0].Entities[0].Attributes["padding"] = strings.Repeat("p", 161500)
		p.replace(v)
		first := read("catalog", true)
		request("one", "/api/states")
		request("two", "/api/states")
		request("small", "/api/config")
		ackPipe(t, broker, read("result/small", false))
		time.Sleep(9 * time.Second)
		ackPipe(t, broker, first)
		second := read("result/one", true)
		time.Sleep(9 * time.Second)
		ackPipe(t, broker, second)
		third := read("result/two", true)
		time.Sleep(6 * time.Second)
		ackPipe(t, broker, read("presence", false))
		time.Sleep(3 * time.Second)
		ackPipe(t, broker, third)
		synctest.Wait()
		if !lastSnapshot.Load() {
			t.Fatal("last states result was not confirmed")
		}
		if !m.IsConnectionOpen() || !c.connected.Load() || c.errors.Load() != 0 || m.peak["large"] != 1 || len(m.large) != 3 {
			t.Fatal("unhealthy or unbounded recovery")
		}
		cancel()
		ackPipe(t, broker, read("presence", false))
		if <-done || c.history.status()["reconnect_count"] != uint64(0) {
			t.Fatal("unexpected abandon or retry")
		}
	})
}

func TestMQTTWSSLargeFrameDeadline(t *testing.T) {
	for _, stage := range []string{"queue", "wire", "caller"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, fence, broker, b := fencedPipe(t, nil)
				b.Broker = "wss://localhost/mqtt"
				session, stop := context.WithCancel(t.Context())
				defer stop()
				ctx := session
				if stage == "caller" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(session, 47*time.Second)
					defer cancel()
				}
				pub := &sessionPublisher{client: client, ws: true, sessionCtx: session, sessionCancel: stop, attempt: newAttempt(b), fenceTransport: fence.Fence}
				defer pub.closeClient(0)
				// Model a continuously occupied large-frame window. Release it
				// one second before expiry to test crossing the queue deadline.
				pub.queue.large = true
				job := pub.job(ctx, "catalog", routes(b).path("catalog"), true, make([]byte, 162000))
				done := make(chan bool, 1)
				go func() { done <- pub.send(ctx, job) == admitted && job.wait(ctx) }()
				time.Sleep(44 * time.Second)
				synctest.Wait()
				pub.queue.mu.Lock()
				waiting := len(pub.queue.waiting)
				pub.queue.mu.Unlock()
				if session.Err() != nil || client.started.Load() != 0 || waiting != 1 {
					t.Fatal("did not wait for the large-frame slot")
				}
				if stage == "queue" {
					time.Sleep(time.Second)
					if <-done || len(pub.queue.waiting) != 0 || client.started.Load() != 0 || pub.abandoned.Load() || fence.conn.fenced.Load() || client.disconnects.Load() != 0 {
						t.Fatal("ungranted timeout touched the transport")
					}
					row := pub.attempt.row
					if row.Trigger != "publish:catalog:queue_timeout" || row.Queue != 45000 || row.Admit != 0 || row.Token != 0 {
						t.Fatal("wrong queue timing", row)
					}
					return
				}
				pub.queue.mu.Lock()
				pub.queue.large = false
				pub.queue.notify()
				pub.queue.mu.Unlock()
				msg := readPipePublish(t, broker)
				wait := 20 * time.Second
				if stage == "caller" {
					wait = 3 * time.Second
				}
				time.Sleep(wait - time.Millisecond)
				synctest.Wait()
				if session.Err() != nil || pub.abandoned.Load() || !client.IsConnectionOpen() {
					t.Fatal("queue time consumed the confirmation budget")
				}
				time.Sleep(time.Millisecond)
				if <-done || !pub.abandoned.Load() || client.disconnects.Load() != 1 || client.quiesce.Load() != 0 {
					t.Fatal("unconfirmed packet escaped the fence")
				}
				checkFencedPipe(t, fence, broker)
				pub.acks.Wait()
				pub.handoffs.Wait()
				row := pub.attempt.row
				if stage == "wire" && row.Trigger != "abandon:publish_deadline:write_pending" {
					t.Fatal("wrong hard timeout", row)
				}
				if row.Phase != "qos1_unconfirmed" || row.Queue != 44000 || row.Admit != 0 || row.Token != wait.Milliseconds() || row.Bytes != mqttFrameBytes(msg.TopicName, len(msg.Payload), 1) {
					t.Fatal("wrong queue or wire timing", row)
				}
			})
		})
	}
}

func TestMQTTReadbackGenerationWatch(t *testing.T) {
	for _, phase := range []string{"queued", "handing_off", "admitted"} {
		for _, change := range []string{"generation", "unready"} {
			t.Run(phase+"/"+change, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					client, f, broker, b := fencedPipe(t, nil)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					p := &syncFixturePool{view: fixtureSnapshot(1), changed: make(chan struct{})}
					pub := &sessionPublisher{client: client, connector: &Connector{pool: p}, topics: routes(b), stateGate: make(chan struct{}, 1), sessionCtx: ctx, sessionCancel: cancel, fenceTransport: f.Fence}
					defer pub.closeClient(0)
					if phase == "queued" {
						pub.stateGate <- struct{}{}
					}
					if phase == "handing_off" {
						fillPipe(client.Client)
					}
					v, _ := p.View()
					done := make(chan bool, 1)
					go func() {
						done <- pub.sendStateInGeneration(ctx, v.Devices[0].Entities[0], "command", "service", &v.Generation).wait(ctx)
					}()
					synctest.Wait()
					if (client.started.Load() == 0) != (phase == "queued") || (client.admitted.Load() == 1) != (phase == "admitted") {
						t.Fatal("unexpected phase")
					}
					next := fixtureSnapshot(1)
					next.Generation++
					if change == "unready" {
						next = pool.Snapshot{}
					}
					p.replace(next)
					if <-done {
						t.Fatal("stale readback accepted")
					}
					if phase == "queued" {
						<-pub.stateGate
						if client.started.Load() != 0 || f.conn.fenced.Load() || ctx.Err() != nil {
							t.Fatal("queued invalidation touched transport")
						}
					} else {
						checkFencedPipe(t, f, broker)
						if ctx.Err() == nil || client.disconnects.Load() != 1 {
							t.Fatal("missing hard abort")
						}
					}
				})
			})
		}
	}
}

func TestMQTTFailedStatesResultHasNoBarrier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &syncClient{base: "fixture"}
		pub := sessionPublisher{client: m, topics: topics{base: m.base}}
		if !pub.sendResult(t.Context(), "failed", 10, denied(503, "unavailable")) || pub.queue.barrier != 0 {
			t.Fatal("failed result superseded healthy snapshot")
		}
	})
}

func TestMQTTRevokedCandidateNotInBaseline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &syncFixturePool{view: fixtureSnapshot(2), changed: make(chan struct{})}
		m := &syncClient{base: "fixture"}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pub := sessionPublisher{connector: &Connector{pool: p}, client: m, topics: topics{base: m.base}, sessionCtx: ctx, stateGate: make(chan struct{}, 1)}
		pub.stateGate <- struct{}{}
		go pub.syncPool(ctx)
		m.take()
		next := fixtureSnapshot(2)
		next.Devices[0].Entities[0].State = "22"
		p.replace(next)
		synctest.Wait() // First candidate revoked. Second still queued at stateGate.
		p.replace(fixtureSnapshot(2))
		<-pub.stateGate
		got := m.take()
		if len(got) != 2 || got[0].topic != "state/sensor.test001" || got[0].qos != 0 || got[1].topic != "state/sensor.test000" || got[1].qos != 1 || got[1].data["state"] != "21" {
			t.Fatal("revoked candidate lost from follow-up diff")
		}
	})
}

func TestMQTTPendingCatalogGenerationFence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, f, broker, b := fencedPipe(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		p := &syncFixturePool{view: fixtureSnapshot(1), changed: make(chan struct{})}
		pub := &sessionPublisher{client: client, connector: &Connector{pool: p}, topics: routes(b), stateGate: make(chan struct{}, 1), sessionCtx: ctx, sessionCancel: cancel, fenceTransport: f.Fence}
		done := make(chan struct{})
		go func() { defer close(done); pub.syncPool(ctx) }()
		cat := readPipePublish(t, broker)
		if cat.TopicName != pub.topics.path("catalog") {
			t.Fatal("catalog missing")
		}
		p.replace(pool.Snapshot{})
		<-done
		if !pub.abandoned.Load() || client.disconnects.Load() != 1 {
			t.Fatal("catalog escaped generation watch")
		}
		checkFencedPipe(t, f, broker)
	})
}

func TestMQTTStartupQueueTimeoutRecovery(t *testing.T) {
	for _, mode := range []string{"idle", "revision"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &syncFixturePool{view: fixtureSnapshot(3), changed: make(chan struct{})}
				m := &syncClient{base: "fixture"}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				pub := sessionPublisher{client: m, topics: topics{base: m.base}, connector: &Connector{pool: p}, sessionCtx: ctx, sessionCancel: cancel, stateGate: make(chan struct{}, 1)}
				first := &syncToken{done: make(chan struct{})}
				held := map[string]*syncToken{"state/sensor.test000": first}
				for _, id := range []string{"a", "b", "c", "d"} {
					held["result/"+id] = &syncToken{done: make(chan struct{})}
				}
				m.setHook(func(e publication) mqtt.Token {
					if tok := held[e.topic]; tok != nil {
						return tok
					}
					return nil
				})
				go pub.syncPool(ctx)
				if got := m.take(); len(got) != 2 || got[1].topic != "state/sensor.test000" {
					t.Fatal("first state not in flight")
				}
				// Keep a second large result queued at every handoff, while each
				// individual ACK still beats its own ten-second deadline.
				var requests sync.WaitGroup
				send := func(id string) {
					requests.Go(func() {
						if !pub.publish(ctx, "result", pub.topics.path("result/"+id), false, object{"data": strings.Repeat("x", 70<<10)}, 0) {
							t.Error("urgent publication failed")
						}
					})
					synctest.Wait()
				}
				send("a")
				send("b")
				close(first.done)
				synctest.Wait()
				time.Sleep(4 * time.Second)
				send("c")
				send("d")
				time.Sleep(4 * time.Second)
				close(held["result/a"].done)
				time.Sleep(time.Second)
				close(held["result/b"].done)
				time.Sleep(1200 * time.Millisecond)
				close(held["result/c"].done)
				synctest.Wait()
				close(held["result/d"].done)
				requests.Wait()
				got := m.take()
				if len(got) != 4 || ctx.Err() != nil || pub.abandoned.Load() {
					t.Fatal("unhealthy session or premature snapshot retry", len(got))
				}
				for i, e := range got {
					if e.topic != "result/"+string("abcd"[i]) {
						t.Fatal("incorrect urgent ordering")
					}
				}
				if mode == "revision" {
					p.replace(fixtureSnapshot(3))
					got = m.take()
					checkStates(t, got, 2, 1, "ha_state_changed", "")
				} else {
					time.Sleep(700 * time.Millisecond)
					if len(m.take()) != 0 {
						t.Fatal("busy retry")
					}
					time.Sleep(100 * time.Millisecond)
					got = m.take()
					checkStates(t, got, 2, 0, "startup_snapshot", "")
				}
				if got[0].topic != "state/sensor.test001" || got[1].topic != "state/sensor.test002" {
					t.Fatal("did not resume only missing tail")
				}
				p.replace(fixtureSnapshot(3))
				if len(m.take()) != 0 {
					t.Fatal("confirmed states duplicated")
				}
			})
		})
	}
}

func TestMQTTReadbackMembershipBeforeAndDuringHandoff(t *testing.T) {
	for _, phase := range []string{"before", "queued", "handing_off", "admitted"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &syncFixturePool{view: fixtureSnapshot(2), changed: make(chan struct{})}
				m := &syncClient{base: "fixture"}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var fenced atomic.Bool
				pub := sessionPublisher{client: m, topics: topics{base: m.base}, connector: &Connector{pool: p}, sessionCtx: ctx, sessionCancel: cancel, stateGate: make(chan struct{}, 1), fenceTransport: func() { fenced.Store(true) }}
				v, _ := p.View()
				e := v.Devices[0].Entities[1]
				release := make(chan struct{})
				var entered, exited atomic.Bool
				m.setHook(func(e publication) mqtt.Token {
					entered.Store(true)
					defer exited.Store(true)
					if phase == "handing_off" {
						<-release
					}
					return &syncToken{done: make(chan struct{})}
				})
				if phase == "before" {
					p.replace(fixtureSnapshot(1))
				}
				if phase == "queued" {
					pub.stateGate <- struct{}{}
				}
				done := make(chan bool, 1)
				go func() { done <- pub.sendStateInGeneration(ctx, e, "command", "read", &v.Generation).wait(ctx) }()
				synctest.Wait()
				if phase != "before" {
					p.replace(fixtureSnapshot(1))
				}
				synctest.Wait()
				hard := phase == "handing_off" || phase == "admitted"
				if entered.Load() != hard || fenced.Load() != hard || m.closed.Load() != hard {
					t.Fatal("wrong membership revocation phase")
				}
				if phase == "queued" {
					<-pub.stateGate
				}
				if phase == "handing_off" {
					if len(pub.stateGate) != 0 {
						t.Fatal("state gate held during join")
					}
					select {
					case <-done:
						t.Fatal("producer returned before Publish")
					default:
					}
				}
				close(release)
				if <-done || exited.Load() != hard {
					t.Fatal("removed entity delivered or Publish still running")
				}
			})
		})
	}
}
