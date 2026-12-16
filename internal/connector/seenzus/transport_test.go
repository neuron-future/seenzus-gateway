package seenzus

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/gorilla/websocket"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

type pausedDisconnect struct {
	slog.Handler
	entered, release chan struct{}
}

func (*pausedDisconnect) Enabled(context.Context, slog.Level) bool { return true }
func (h *pausedDisconnect) Handle(_ context.Context, r slog.Record) error {
	switch r.Message {
	case "disconnecting":
		close(h.entered)
		<-h.release
	case "internalConnLost called":
		// Closing the pipe also wakes Paho's error path. Hold it before
		// ConnectionLost so the explicit Disconnect always wins that race.
		<-h.release
	}
	return nil
}

func fencedPipe(t *testing.T, logger *slog.Logger) (*observedClient, *transportFence, net.Conn, Binding) {
	t.Helper()
	wire, broker := net.Pipe()
	t.Cleanup(func() {
		wire.Close()
		broker.Close()
		// A blocked Publish can outlive the socket until Paho's admission timer.
		time.Sleep(4 * time.Second)
		synctest.Wait()
	})
	b := Binding{Broker: "mqtt://localhost", TopicRoot: "fixture", BridgeID: "pipe"}
	opts := clientOptions(b).SetKeepAlive(0).SetCustomOpenConnectionFn(func(*url.URL, mqtt.ClientOptions) (net.Conn, error) { return wire, nil })
	if logger != nil {
		opts.SetLogger(logger)
	}
	f := attachTransportFence(opts)
	go func() {
		if _, err := packets.ReadPacket(broker); err != nil {
			t.Error(err)
			return
		}
		if err := packets.NewControlPacket(packets.Connack).Write(broker); err != nil {
			t.Error(err)
		}
	}()
	client := &observedClient{Client: mqtt.NewClient(opts), disconnected: make(chan time.Time, 2)}
	if tok := client.Connect(); !tok.WaitTimeout(time.Second) || tok.Error() != nil {
		t.Fatal("pipe handshake failed")
	}
	return client, f, broker, b
}

func readPipePublish(t *testing.T, broker net.Conn) *packets.PublishPacket {
	t.Helper()
	_ = broker.SetReadDeadline(time.Now().Add(time.Second))
	packet, err := packets.ReadPacket(broker)
	if err != nil {
		t.Fatal(err)
	}
	msg, ok := packet.(*packets.PublishPacket)
	if !ok {
		t.Fatalf("unexpected packet %T", packet)
	}
	return msg
}

func ackPipe(t *testing.T, broker net.Conn, msg *packets.PublishPacket) {
	t.Helper()
	ack := packets.NewControlPacket(packets.Puback).(*packets.PubackPacket)
	ack.MessageID = msg.MessageID
	if err := ack.Write(broker); err != nil {
		t.Fatal(err)
	}
}

func fillPipe(client mqtt.Client) {
	client.Publish("fixture/first", 0, false, "a")
	client.Publish("fixture/second", 0, false, "b")
}

func checkFencedPipe(t *testing.T, f *transportFence, broker net.Conn) {
	t.Helper()
	_ = broker.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := broker.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("transport still writable after abort: %v", err)
	}
	if n, err := f.conn.Write([]byte("late")); n != 0 || !errors.Is(err, net.ErrClosed) {
		t.Fatal("fence did not reject late write")
	}
}

func TestMQTTDisconnectPausedBeforeSocketClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		barrier := &pausedDisconnect{entered: make(chan struct{}), release: make(chan struct{})}
		defer close(barrier.release)
		client, f, broker, b := fencedPipe(t, slog.New(barrier))
		v := fixtureSnapshot(1)
		p := &syncFixturePool{view: v, changed: make(chan struct{})}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pub := &sessionPublisher{connector: &Connector{pool: p}, client: client, binding: b, topics: routes(b), stateGate: make(chan struct{}, 1), sessionCtx: ctx, sessionCancel: cancel, fenceTransport: f.Fence}
		job, cancelJob := context.WithCancel(ctx)
		defer cancelJob()
		fillPipe(client.Client)
		done := make(chan struct{})
		go func() {
			defer close(done)
			pub.snapshot(job, pub.captureView().states(v.Devices[0].Entities), "full_snapshot", "replaced")
		}()
		synctest.Wait()
		if client.started.Load() != 1 || client.admitted.Load() != 0 {
			t.Fatal("not blocked on admission")
		}
		start := time.Now()
		cancel()
		synctest.Wait()
		// Assert the fence without waiting for the asynchronous Disconnect.
		if len(pub.stateGate) != 0 || !f.conn.fenced.Load() || ctx.Err() == nil {
			t.Fatal("gate released before synchronous fence")
		}
		<-barrier.entered
		checkFencedPipe(t, f, broker)
		if client.disconnects.Load() != 1 || client.quiesce.Load() != 0 || time.Now() != start {
			t.Fatal("abort did not immediately close transport")
		}
		<-done
		if time.Since(start) > 4*time.Second || client.admitted.Load() != client.started.Load() {
			t.Fatal("unjoined Publish after abort")
		}
	})
}

func TestMQTTStartupAdmissionRevision(t *testing.T) {
	for _, kind := range []string{"not-ready", "generation", "changed", "unrelated"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, f, broker, b := fencedPipe(t, nil)
				p := &syncFixturePool{view: fixtureSnapshot(2), changed: make(chan struct{})}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				pub := &sessionPublisher{connector: &Connector{pool: p}, client: client, binding: b, topics: routes(b), stateGate: make(chan struct{}, 1), sessionCtx: ctx, sessionCancel: cancel, fenceTransport: f.Fence}
				defer pub.closeClient(0)
				done := make(chan struct{})
				go func() { defer close(done); pub.syncPool(ctx) }()
				cat := readPipePublish(t, broker)
				if cat.TopicName != pub.topics.path("catalog") || len(cat.Payload) == 0 {
					t.Fatal("missing startup catalog")
				}
				fillPipe(client.Client)
				ackPipe(t, broker, cat)
				synctest.Wait()
				if client.started.Load() != 2 || client.admitted.Load() != 1 {
					t.Fatal("startup not blocked on real Paho admission")
				}
				next := fixtureSnapshot(2)
				switch kind {
				case "not-ready":
					next = pool.Snapshot{}
				case "generation":
					next.Generation++
				case "changed":
					next.Devices[0].Entities[0].State = "22"
				case "unrelated":
					next.Devices[0].Entities[1].State = "22"
				}
				start := time.Now()
				p.replace(next)
				synctest.Wait()
				if kind == "unrelated" || kind == "changed" {
					if pub.abandoned.Load() || ctx.Err() != nil {
						t.Fatal("unrelated change poisoned session")
					}
					readPipePublish(t, broker)
					readPipePublish(t, broker)
					state := readPipePublish(t, broker)
					if state.Qos != 0 || state.TopicName != pub.topics.path("state/sensor.test000") {
						t.Fatal("unchanged startup state missing")
					}
					want := "state/sensor.test001"
					if kind == "changed" {
						if last := readPipePublish(t, broker); last.Qos != 0 || last.TopicName != pub.topics.path(want) {
							t.Fatal("unaffected startup entity missing")
						}
						want = "state/sensor.test000"
					}
					diff := readPipePublish(t, broker)
					if diff.Qos != 1 || diff.TopicName != pub.topics.path(want) || !bytes.Contains(diff.Payload, []byte(`"state":"22"`)) {
						t.Fatal("new diff missing")
					}
					ackPipe(t, broker, diff)
					synctest.Wait()
					if ctx.Err() != nil || pub.abandoned.Load() {
						t.Fatal("expected healthy transport")
					}
					cancel()
					<-done
					return
				}
				if !pub.abandoned.Load() || ctx.Err() == nil || len(pub.stateGate) != 0 || !time.Now().Equal(start) {
					t.Fatal("slow or incomplete abort")
				}
				checkFencedPipe(t, f, broker)
				<-done
				if time.Since(start) > 4*time.Second || client.admitted.Load() != client.started.Load() {
					t.Fatal("pending admission outlived sync loop")
				}
			})
		})
	}
}

func TestMQTTTransportFenceDuringDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wire, peer := net.Pipe()
		defer peer.Close()
		release := make(chan struct{})
		opts := mqtt.NewClientOptions().SetCustomOpenConnectionFn(func(*url.URL, mqtt.ClientOptions) (net.Conn, error) { <-release; return wire, nil })
		f := attachTransportFence(opts)
		finished := make(chan error, 1)
		go func() { _, err := opts.CustomOpenConnectionFn(nil, *opts); finished <- err }()
		synctest.Wait()
		f.Fence()
		close(release)
		if !errors.Is(<-finished, net.ErrClosed) {
			t.Fatal("late dial succeeded")
		}
		if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
			t.Fatal("late connection left open")
		}
		if _, err := opts.CustomOpenConnectionFn(nil, *opts); !errors.Is(err, net.ErrClosed) {
			t.Fatal("dial after fence accepted")
		}
	})
}

func TestMQTTTransportLoopback(t *testing.T) {
	for _, scheme := range []string{"tcp", "ssl", "ws", "wss"} {
		t.Run(scheme, func(t *testing.T) {
			isWS := scheme == "ws" || scheme == "wss"
			secure := scheme == "ssl" || scheme == "wss"
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !isWS {
					w.WriteHeader(http.StatusOK)
					return
				}
				if r.URL.Path != "/mqtt" || r.Header.Get("X-Fixture") != "ok" {
					t.Error("missing WebSocket path or headers")
				}
				upgrader := websocket.Upgrader{Subprotocols: []string{"mqtt"}}
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				kind, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				_ = conn.WriteMessage(kind, data)
			}))
			if secure {
				server.StartTLS()
			} else {
				server.Start()
			}
			defer server.Close()
			u, err := url.Parse(server.URL + "/mqtt")
			if err != nil {
				t.Fatal(err)
			}
			u.Scheme = scheme
			opts := mqtt.NewClientOptions().SetConnectTimeout(3 * time.Second)
			opts.HTTPHeaders = http.Header{"X-Fixture": []string{"ok"}}
			if secure {
				roots := x509.NewCertPool()
				roots.AddCert(server.Certificate())
				opts.SetTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots})
			}
			f := attachTransportFence(opts)
			conn, err := opts.CustomOpenConnectionFn(u, *opts)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if _, ok := conn.(*fencedConn); !ok {
				t.Fatal("unwrapped connection")
			}
			if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				t.Fatal(err)
			}
			req := "GET /mqtt HTTP/1.1\r\nHost: localhost\r\n\r\n"
			want := "HTTP/1.1 200"
			if isWS {
				req = "echo"
				want = req
			}
			if _, err := conn.Write([]byte(req)); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, len(want))
			if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != want {
				t.Fatal("incorrect loopback response", err)
			}
			f.Fence()
			if n, err := conn.Write([]byte("late")); n != 0 || !errors.Is(err, net.ErrClosed) {
				t.Fatal("transport still writable")
			}
		})
	}
}

func TestMQTTSnapshotPendingSocketWrite(t *testing.T) {
	for _, cause := range []string{"unready", "replacement", "cancelFull"} {
		t.Run(cause, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, fence, broker, b := fencedPipe(t, nil)
				p := &syncFixturePool{view: fixtureSnapshot(1), changed: make(chan struct{})}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				pub := &sessionPublisher{connector: &Connector{pool: p}, client: client, binding: b, topics: routes(b),
					stateGate: make(chan struct{}, 1), sessionCtx: ctx, sessionCancel: cancel, fenceTransport: fence.Fence}
				defer pub.closeClient(0)
				job, stop := context.WithCancel(ctx)
				defer stop()
				want := int32(1)
				if cause == "cancelFull" {
					v := pub.captureView()
					go pub.snapshot(job, v.states(v.Devices[0].Entities), "full_snapshot", "old")
				} else {
					go pub.syncPool(ctx)
					cat := readPipePublish(t, broker)
					if cat.TopicName != pub.topics.path("catalog") || len(cat.Payload) == 0 {
						t.Fatal("expected startup catalog")
					}
					ackPipe(t, broker, cat)
					want++
				}
				// Accept the state into Paho but leave the pipe unread.
				synctest.Wait()
				if client.started.Load() != want || client.admitted.Load() != want || fence.conn.fenced.Load() {
					t.Fatal("expected an admitted QoS 0 state blocked in the socket")
				}
				switch cause {
				case "unready":
					p.replace(pool.Snapshot{})
				case "replacement":
					v := fixtureSnapshot(1)
					v.Generation++
					p.replace(v)
				case "cancelFull":
					stop()
					synctest.Wait()
					if client.disconnects.Load() != 0 || fence.conn.fenced.Load() {
						t.Fatal("soft cancellation fenced a pending full state")
					}
					if msg := readPipePublish(t, broker); msg.Qos != 0 {
						t.Fatal("missing last full state")
					}
					synctest.Wait()
					if client.disconnects.Load() != 0 || ctx.Err() != nil || pub.queue.snapshot {
						t.Fatal("pending full state not drained")
					}
					return
				}
				synctest.Wait()
				if !fence.conn.fenced.Load() || ctx.Err() == nil || client.disconnects.Load() != 1 || client.quiesce.Load() != 0 {
					t.Fatal("pending state did not synchronously retire the transport")
				}
				checkFencedPipe(t, fence, broker)
			})
		})
	}
}

func TestMQTTConnectTimeoutFencesFallback(t *testing.T) {
	for _, path := range []string{"session", "retirement"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := Binding{Broker: "mqtt://localhost", TopicRoot: "fixture", BridgeID: "timeout"}
				peers := make(chan net.Conn, 2)
				opts := clientOptions(b).SetKeepAlive(0).SetCustomOpenConnectionFn(func(*url.URL, mqtt.ClientOptions) (net.Conn, error) {
					conn, peer := net.Pipe()
					peers <- peer
					return conn, nil
				})
				c := new(Connector)
				var client *observedClient
				newClient := func(o *mqtt.ClientOptions) mqtt.Client {
					client = &observedClient{Client: mqtt.NewClient(o)}
					return client
				}
				start := time.Now()
				done := make(chan struct{})
				go func() {
					defer close(done)
					if path == "retirement" {
						if c.retireWithOptions(t.Context(), b, opts, newClient) {
							t.Error("retirement succeeded without a handshake")
						}
					} else {
						c.sessionWithOptions(t.Context(), b, opts, newClient)
					}
				}()
				// Ordinary sessions retain Paho's implicit retry after four
				// seconds. Retirement requires an explicit version refusal.
				var peer net.Conn
				for _, version := range []byte{4, 3} {
					peer = <-peers
					defer peer.Close()
					packet, err := packets.ReadPacket(peer)
					if cp, ok := packet.(*packets.ConnectPacket); err != nil || !ok || cp.ProtocolVersion != version {
						t.Fatalf("expected CONNECT protocol %d, got %T (%v)", version, packet, err)
					}
					if path == "retirement" && version == 4 {
						time.Sleep(3 * time.Second)
						if _, err := peer.Write([]byte{0x20, 2, 0, packets.ErrRefusedBadProtocolVersion}); err != nil {
							t.Fatal(err)
						}
					}
				}
				<-done
				if rows := c.history.status()["records"].([]mqttExit); len(rows) != 1 || rows[0].Trigger != "connect_timeout" || rows[0].Elapsed != 6000 || rows[0].Online {
					t.Fatal("missing connect timeout diagnosis")
				}
				if time.Since(start) != 6*time.Second || client.disconnects.Load() != 1 || client.quiesce.Load() != 0 {
					t.Fatal("handshake budget did not trigger immediate disconnect")
				}
				if err := packets.NewControlPacket(packets.Connack).Write(peer); err == nil {
					t.Fatal("fallback accepted a late CONNACK")
				}
				synctest.Wait()
				if client.IsConnectionOpen() {
					t.Fatal("orphaned MQTT session")
				}
			})
		})
	}
}

func TestRetirementFencesLateFallbackDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := Binding{Broker: "mqtt://localhost", TopicRoot: "fixture", BridgeID: "timeout", Retiring: true}
		first, broker := net.Pipe()
		defer broker.Close()
		late, peer := net.Pipe()
		defer peer.Close()
		release := make(chan struct{})
		dialing := make(chan struct{})
		opts := clientOptions(b).SetCustomOpenConnectionFn(func(_ *url.URL, o mqtt.ClientOptions) (net.Conn, error) {
			if o.ProtocolVersion == 4 {
				return first, nil
			}
			close(dialing)
			<-release
			return late, nil
		})
		c := new(Connector)
		start := time.Now()
		done := make(chan bool, 1)
		go func() { done <- c.retireWithOptions(t.Context(), b, opts, mqtt.NewClient) }()
		if _, err := packets.ReadPacket(broker); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		if _, err := broker.Write([]byte{0x20, 2, 0, packets.ErrRefusedBadProtocolVersion}); err != nil {
			t.Fatal(err)
		}
		<-dialing
		if <-done || time.Since(start) != 6*time.Second {
			t.Fatal("late dial exceeded shared handshake budget")
		}
		close(release)
		if n, err := peer.Read(make([]byte, 1)); n != 0 || err != io.EOF {
			t.Fatal("late fallback dial escaped the transport fence")
		}
	})
}

// Observe Paho's synchronous rejection separately from an admitted token's
// later socket write error. Only the former is safe to retry on this session.
type startupAdmissionProbe struct {
	mqtt.Client
	rejected chan string
}

func (m *startupAdmissionProbe) Publish(topic string, qos byte, retained bool, v any) mqtt.Token {
	tok := m.Client.Publish(topic, qos, retained, v)
	if err := tok.Error(); err != nil {
		class, _ := mqttError(err)
		m.rejected <- class
	}
	return tok
}

func TestMQTTStartupPahoAdmissionRecovery(t *testing.T) {
	for _, mode := range []string{"idle", "revision", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, f, broker, b := fencedPipe(t, nil)
				m := &startupAdmissionProbe{Client: client, rejected: make(chan string, 1)}
				p := &syncFixturePool{view: fixtureSnapshot(3), changed: make(chan struct{})}
				ctx, cancel := context.WithCancel(t.Context())
				pub := &sessionPublisher{connector: &Connector{pool: p}, client: m, binding: b, topics: routes(b), stateGate: make(chan struct{}, 1), sessionCtx: ctx, sessionCancel: cancel, fenceTransport: f.Fence}
				done := make(chan struct{})
				go func() { defer close(done); pub.syncPool(ctx) }()
				defer func() { cancel(); <-done; pub.closeClient(0) }()
				cat := readPipePublish(t, broker)
				check := func(suffix string, qos byte) *packets.PublishPacket {
					t.Helper()
					msg := readPipePublish(t, broker)
					if msg.TopicName != pub.topics.path(suffix) || msg.Qos != qos {
						t.Fatal("unexpected publication order or QoS")
					}
					return msg
				}
				if cat.TopicName != pub.topics.path("catalog") {
					t.Fatal("missing catalog")
				}
				ackPipe(t, broker, cat)
				synctest.Wait()
				// Hold the next state before handoff, then complete just the prefix.
				pub.stateGate <- struct{}{}
				check("state/sensor.test000", 0)
				synctest.Wait()
				// Occupy the real writer and forwarder. Extend only the test pipe's
				// current write deadline so that Paho's obound timer wins first.
				fillPipe(client.Client)
				synctest.Wait()
				if err := f.conn.SetWriteDeadline(time.Now().Add(8 * time.Second)); err != nil {
					t.Fatal(err)
				}
				<-pub.stateGate
				synctest.Wait()
				time.Sleep(4 * time.Second)
				synctest.Wait()
				select {
				case class := <-m.rejected:
					if class != "admission_timeout" {
						t.Fatal("unexpected rejection class", class)
					}
				default:
					t.Fatal("Paho did not reject admission")
				}
				for _, topic := range []string{"fixture/first", "fixture/second"} {
					if msg := readPipePublish(t, broker); msg.TopicName != topic {
						t.Fatal("unexpected packet while releasing backpressure")
					}
				}
				synctest.Wait()
				if ctx.Err() != nil || !client.IsConnectionOpen() || f.conn.fenced.Load() {
					t.Fatal("admission rejection broke the connection")
				}
				start := time.Now()
				var qos byte
				switch mode {
				case "idle":
					time.Sleep(999 * time.Millisecond)
					synctest.Wait()
					if client.started.Load() != 3 {
						t.Fatal("retried before one second")
					}
					time.Sleep(time.Millisecond)
				case "revision":
					next := fixtureSnapshot(3)
					next.Devices[0].Entities[1].State = "22"
					p.replace(next)
					qos = 1
				case "cancel":
					cancel()
					<-done
					if time.Now() != start || client.started.Load() != 3 || f.conn.fenced.Load() {
						t.Fatal("cancellation failed to interrupt clean retry")
					}
					return
				}
				for _, suffix := range []string{"state/sensor.test001", "state/sensor.test002"} {
					msg := check(suffix, qos)
					if qos == 1 {
						if suffix == "state/sensor.test001" && !bytes.Contains(msg.Payload, []byte(`"state":"22"`)) {
							t.Fatal("sent obsolete value")
						}
						ackPipe(t, broker, msg)
					}
				}
				synctest.Wait()
				elapsed := time.Since(start)
				if (mode == "idle" && elapsed != time.Second) || (mode == "revision" && elapsed != 0) {
					t.Fatal("incorrect recovery delay", elapsed)
				}
				// Re-observing the recovered view must not resend the prefix or tail.
				live, _ := p.View()
				p.replace(live)
				synctest.Wait()
				if ctx.Err() != nil || client.started.Load() != 5 || client.disconnects.Load() != 0 || f.conn.fenced.Load() {
					t.Fatal("incomplete, duplicated, or disconnected recovery")
				}
			})
		})
	}
}
