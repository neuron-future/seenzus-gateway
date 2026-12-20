package seenzus

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/gorilla/websocket"
)

const untrustedDetail = "wss://fixture:secret@invalid.example/mqtt?token=sensor.private"

func TestMQTTDiagnosticBoundary(t *testing.T) {
	c := &Connector{root: t.TempDir()}
	for i := range 35 {
		a := newAttempt(Binding{Broker: untrustedDetail})
		a.online()
		a.trigger("publish:result:token_error", "qos1_unconfirmed", "result", errors.New(untrustedDetail), &mqttJob{topic: untrustedDetail, raw: []byte(untrustedDetail), size: 128, queued: time.Now()})
		a.observe("read", &websocket.CloseError{Code: 1009, Text: untrustedDetail})
		a.closingNow()
		a.observe("write", net.ErrClosed)
		a.trigger("conn_lost", "connection", "session", io.EOF, nil)
		if i == 34 {
			c.history.finish(a, "shutdown")
		} else {
			c.history.finish(a, "retry")
		}
		c.history.finish(a, "retry")
	}
	remote, err := c.Do(t.Context(), "status", nil)
	if err != nil || obj(remote)["mqtt_diagnostics"] != nil {
		t.Fatal("unverified request received local diagnostics")
	}
	status, err := c.Do(WithLocalDiagnostics(t.Context()), "status", nil)
	if err != nil {
		t.Fatal("local status failed")
	}
	diag := obj(obj(status)["mqtt_diagnostics"])
	rows := diag["records"].([]mqttExit)
	if len(rows) != 32 || diag["sequence"] != uint64(35) || diag["reconnect_count"] != uint64(34) || diag["dropped"] != uint64(3) {
		t.Fatal("wrong history accounting")
	}
	for i, row := range rows {
		if _, err := time.Parse(time.RFC3339Nano, row.At); err != nil || !strings.HasSuffix(row.At, "Z") || row.Trigger != "publish:result:token_error" || row.IO != "read" || row.CloseCode != 1009 || row.Class != "ws_close" || row.TriggerClass != "unknown" || row.Sequence != uint64(i+4) || row.Transport != "wss" || !row.Online || row.Bytes != 128 {
			t.Fatal("unexpected recorded classification")
		}
	}
	encoded, _ := json.Marshal(diag)
	for _, forbidden := range []string{"fixture", "secret", "invalid.example", "mqtt?", "sensor.", "token="} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatal("untrusted text leaked")
		}
	}
	for _, v := range []object{c.presence(Binding{}, "offline"), c.presence(Binding{}, "online"), c.status(Binding{})} {
		if _, found := v["mqtt_diagnostics"]; found {
			t.Fatal("diagnostics outside local status")
		}
	}
	if reason, phase, op := diagnosticSite("publish:"+untrustedDetail+":token_error", untrustedDetail, untrustedDetail); reason != "unknown" || phase != "unknown" || op != "unknown" {
		t.Fatal("open-ended labels")
	}
}

func TestMQTTErrorClasses(t *testing.T) {
	for _, tc := range []struct {
		err   error
		class string
		code  int
	}{
		{io.EOF, "eof", 0}, {io.ErrUnexpectedEOF, "unexpected_eof", 0}, {net.ErrClosed, "closed", 0}, {syscall.ECONNRESET, "reset", 0}, {syscall.EPIPE, "broken_pipe", 0},
		{&net.DNSError{Name: untrustedDetail}, "dns", 0}, {x509.UnknownAuthorityError{}, "tls_verify", 0}, {mqtt.ErrNotConnected, "not_connected", 0}, {packets.ConnErrors[4], "connack_refused", 0},
		{context.DeadlineExceeded, "timeout", 0}, {&websocket.CloseError{Code: 1006, Text: untrustedDetail}, "ws_close", 1006}, {&websocket.CloseError{Code: 4001, Text: untrustedDetail}, "ws_close", 0},
	} {
		// A wrapper must be classified by type without rendering its text.
		err := &net.OpError{Op: untrustedDetail, Err: tc.err}
		if class, code := mqttError(err); class != tc.class || code != tc.code {
			t.Errorf("expected %s, got %s", tc.class, class)
		}
	}
	for detail, want := range map[string]string{"publish was broken by timeout": "admission_timeout", "pingresp not received, disconnecting": "keepalive", "publish was broken by timeout" + untrustedDetail: "unknown"} {
		if class, _ := mqttError(errors.New(detail)); class != want {
			t.Error("non-exact Paho classification")
		}
	}
	for _, scheme := range []string{"ws", "wss", "mqtt", "mqtts", "tcp", "tls"} {
		b := Binding{Broker: scheme + "://localhost"}
		opts := clientOptions(b)
		write, queue, wire := 4*time.Second, 15*time.Second, 10*time.Second
		ws := scheme == "ws" || scheme == "wss"
		if ws {
			write, queue, wire = 10*time.Second, 20*time.Second, 12*time.Second
		}
		if opts.Logger == nil || opts.Logger.Enabled(t.Context(), slog.LevelError) || opts.WriteTimeout != write || opts.ConnectTimeout != 4*time.Second || opts.KeepAlive != 30 {
			t.Error("wrong client policy", scheme)
		}
		pub := &sessionPublisher{ws: ws}
		check := func(op string, payload []byte, q, w time.Duration) {
			t.Helper()
			j := pub.job(t.Context(), op, "fixture", false, payload)
			if j.queueDeadline.Sub(j.queued) != q || j.wireTimeout != w {
				t.Error("wrong publish budget", scheme, op, j.size)
			}
		}
		check("offline", nil, time.Second, 0)
		check("startup", nil, wire, 0)
		check("full", make([]byte, 70<<10), wire, 0)
		// At 64 KiB the fixed header takes four bytes, plus two bytes
		// each for topic length and packet ID. Include all of them.
		payload := make([]byte, (64<<10)-8-len("fixture")+1)
		check("result", payload[:len(payload)-1], queue, wire)
		if ws {
			queue, wire = 45*time.Second, 20*time.Second
		}
		check("result", payload, queue, wire)
	}
}

func TestMQTTTransportObservation(t *testing.T) {
	for _, op := range []string{"read", "write"} {
		a := newAttempt(Binding{})
		wire, peer := net.Pipe()
		conn := &fencedConn{Conn: wire, owner: &transportFence{attempt: a}}
		want := "eof"
		if op == "write" {
			want = "timeout"
			_ = wire.SetWriteDeadline(time.Now().Add(-time.Second))
			_, _ = conn.Write([]byte("test"))
		}
		peer.Close()
		_, _ = conn.Read(make([]byte, 1))
		wire.Close()
		if a.row.IO != op || a.row.Class != want {
			t.Error("transport observation lost", op)
		}
	}
}

type handshakeClient struct {
	*syncClient
	connect, subscribe mqtt.Token
}

func (m handshakeClient) Connect() mqtt.Token { return m.connect }
func (m handshakeClient) Subscribe(_ string, _ byte, h mqtt.MessageHandler) mqtt.Token {
	m.handler = h
	return m.subscribe
}

func TestMQTTAttemptExit(t *testing.T) {
	for _, kind := range []string{"connect_error", "subscribe_error", "subscribe_timeout", "conn_lost", "admission", "unconfirmed", "blocked", "write_error", "shutdown", "overflow"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &syncFixturePool{view: fixtureSnapshot(0), changed: make(chan struct{})}
				c := &Connector{pool: p}
				b := Binding{Broker: "wss://localhost", TopicRoot: "fixture", BridgeID: "fixture"}
				m := handshakeClient{&syncClient{base: routes(b).base}, completedToken(), completedToken()}
				failed := completedToken()
				failed.err = fmt.Errorf("invalid %s", untrustedDetail)
				stalled := &syncToken{done: make(chan struct{})}
				release := make(chan struct{})

				switch kind {
				case "connect_error":
					m.connect = failed
				case "subscribe_error":
					m.subscribe = failed
				case "subscribe_timeout":
					m.subscribe = stalled
				}
				m.setHook(func(e publication) mqtt.Token {
					if kind == "overflow" && strings.HasPrefix(e.topic, "result/") {
						return stalled
					}
					if e.topic != "catalog" {
						return nil
					}
					switch kind {
					case "admission":
						tok := completedToken()
						tok.err = errors.New("publish was broken by timeout")
						return tok
					case "unconfirmed":
						return stalled
					case "blocked":
						<-release
					case "write_error":
						return failed
					}
					return nil
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var lost mqtt.ConnectionLostHandler
				done := make(chan struct{})
				go func() {
					defer close(done)
					c.sessionWithClient(ctx, b, func(opts *mqtt.ClientOptions) mqtt.Client { lost = opts.OnConnectionLost; return m })
				}()
				synctest.Wait()
				want := kind
				switch kind {
				case "shutdown":
					cancel()
				case "conn_lost":
					lost(m, errors.New("pingresp not received, disconnecting"))
				case "admission", "write_error":
					want = "publish:catalog:admit_error"
				case "unconfirmed":
					want = "abandon:publish_deadline:write_pending"
				case "blocked":
					want = "abandon:publish_deadline:admit"
					time.Sleep(12 * time.Second)
					synctest.Wait()
					if !m.closed.Load() {
						t.Fatal("handoff delayed fence")
					}
					select {
					case <-done:
						t.Fatal("unjoined publication")
					default:
					}
					close(release)
				case "overflow":
					want = "publish:refusal:queue_full"
					data := make([]byte, maxCommandBytes+1)
					var last *syncMessage
					for i := range 26 {
						last = &syncMessage{topic: m.base + "/command/reject", data: data}
						m.handler(m, last)
						synctest.Wait()
						if i < 8 && !last.acked.Load() {
							t.Fatal("admitted refusal not ACKed")
						}
					}
					if last.acked.Load() {
						t.Fatal("overflow ACKed")
					}
				}
				<-done
				rows := c.history.status()["records"].([]mqttExit)
				if len(rows) != 1 || rows[0].Trigger != want {
					t.Fatal("wrong terminal trigger", rows)
				}
				row := rows[0]
				switch kind {
				case "conn_lost":
					if row.LostClass != "keepalive" || !row.Online {
						t.Fatal("keepalive not attributed")
					}
				case "admission":
					if row.TriggerClass != "admission_timeout" {
						t.Fatal("admission classification")
					}
				case "blocked":
					if row.Phase != "admit" || row.Admit != 12000 || row.Bytes == 0 {
						t.Fatal("admission timing")
					}
				case "unconfirmed":
					if row.Phase != "qos1_unconfirmed" || row.Token != 12000 || row.Bytes == 0 {
						t.Fatal("PUBACK timing")
					}
				case "shutdown":
					if row.Kind != "shutdown" || c.history.reconnects != 0 {
						t.Fatal("shutdown counted as retry")
					}
				}
				newer := newAttempt(b)
				c.history.finish(newer, "retire")
				lost(m, net.ErrClosed)
				lost(m, &websocket.CloseError{Code: 1001, Text: untrustedDetail})
				rows = c.history.status()["records"].([]mqttExit)
				if len(rows) != 2 || rows[1].LostClass != "none" || rows[1].Attempt <= row.Attempt || rows[0].Trigger != row.Trigger || (kind != "conn_lost" && rows[0].LostClass != "ws_close") {
					t.Fatal("late connection callback crossed attempt or replaced first failure")
				}
			})
		})
	}
}
