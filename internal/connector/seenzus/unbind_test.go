package seenzus

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
)

// Count every CONNECT attempt, including any protocol fallback.
func unbindBroker(t *testing.T, serve func(net.Conn)) (Binding, *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			calls.Add(1)
			wg.Go(func() {
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(10 * time.Second))
				serve(conn)
			})
		}
	})
	t.Cleanup(func() { l.Close(); wg.Wait() })
	return Binding{Broker: "mqtt://" + l.Addr().String(), TopicRoot: "fixture", BridgeID: "retire"}, &calls
}

func checkUnbound(t *testing.T, c *Connector) {
	t.Helper()
	b, err := c.load()
	if err != nil || b != (Binding{}) {
		t.Fatal("private binding not cleared")
	}
	var p pairingSession
	if config.ReadPrivate(c.root, pairingFile, &p) != nil || p != (pairingSession{}) {
		t.Fatal("private pairing not cleared")
	}
	cfg, err := config.Load(c.root)
	if err != nil || len(cfg.Connectors) != 0 || c.pending.Load() || c.connected.Load() ||
		c.lastHeartbeat.Load() != 0 || c.synced.Load() != 0 || c.pairing != nil || c.lastOwner != "" || c.lastFailure != "" {
		t.Fatal("stale public index or session state")
	}
}

func storeUnbindFixture(t *testing.T, c *Connector, b Binding) Binding {
	t.Helper()
	out, err := c.storeBinding(Binding{}, b)
	if err != nil || obj(out)["binding_id"] != nil {
		t.Fatal("unexpected bind result")
	}
	got, err := c.load()
	if err != nil || !control.ValidUnbindOption("binding_id", got.BindingID) {
		t.Fatal("missing durable binding ID")
	}
	b.BindingID = got.BindingID
	if got != b {
		t.Fatal("unexpected stored binding")
	}
	return got
}

func TestUnbindCONNACK(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  byte
		clear bool
	}{
		{"bad-credentials", 4, true}, {"not-authorized", 5, true},
		{"unavailable", 3, false}, {"identifier-rejected", 2, false},
		{"eof", 0, false}, {"timeout", 0, false}, {"missing-puback", 0, false}, {"tls", 0, false},
		{"acknowledged", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var recovered atomic.Bool
			b, calls := unbindBroker(t, func(conn net.Conn) {
				if tc.name == "tls" {
					// Plain MQTT bytes before a successful TLS handshake are not a refusal.
					_, _ = conn.Write([]byte{0x20, 2, 0, 5})
					return
				}
				req, err := packets.ReadPacket(conn)
				if _, ok := req.(*packets.ConnectPacket); err != nil || !ok {
					t.Error("expected MQTT CONNECT")
					return
				}
				switch tc.name {
				case "eof":
					if !recovered.Load() {
						return
					}
				case "timeout":
					_, _ = conn.Read(make([]byte, 1))
					return
				}
				if _, err := conn.Write([]byte{0x20, 2, 0, tc.code}); err != nil || tc.code != 0 {
					return
				}
				for _, topic := range []string{"catalog", "presence"} {
					pkt, err := packets.ReadPacket(conn)
					p, ok := pkt.(*packets.PublishPacket)
					if err != nil || !ok || !p.Retain || p.Qos != 1 || len(p.Payload) != 0 || p.TopicName != "fixture/bridge/retire/"+topic {
						t.Error("invalid tombstone")
						return
					}
					if tc.name == "missing-puback" {
						return
					}
					ack := packets.NewControlPacket(packets.Puback).(*packets.PubackPacket)
					ack.MessageID = p.MessageID
					if err := ack.Write(conn); err != nil {
						t.Error(err)
					}
				}
				_, _ = packets.ReadPacket(conn)
			})
			c := testPairConnector(t)
			c.parent = nil
			if tc.name == "tls" {
				b.Broker = strings.Replace(b.Broker, "mqtt://", "mqtts://", 1)
			}
			b = storeUnbindFixture(t, c, b)
			if tc.code == 4 || tc.code == 5 {
				c.session(t.Context(), b)
				if got, err := c.load(); err != nil || got != b {
					t.Fatal("ordinary rejected CONNECT deleted binding")
				}
			}
			before := calls.Load()
			out, err := c.Do(t.Context(), "unbind", object{"yes": true, "force": false, "bridge_id": b.BridgeID, "binding_id": b.BindingID})
			if calls.Load()-before != 1 {
				t.Fatal("expected exactly one broker connection during retirement")
			}
			if tc.clear {
				if err != nil || obj(out)["bound"] != false {
					t.Fatal("retirement failed", err)
				}
				checkUnbound(t, c)
				return
			}
			var fault *config.Fault
			if !errors.As(err, &fault) || fault.Exit != 4 || fault.Code != "cleanup_pending" {
				t.Fatal("expected pending cleanup")
			}
			b.Retiring = true
			if got, err := c.load(); err != nil || got != b || !c.pending.Load() {
				t.Fatal("lost durable retirement")
			}
			if tc.name == "eof" {
				recovered.Store(true)
				restarted := New(c.root, nil)
				run, cancel := context.WithTimeout(t.Context(), 8*time.Second)
				done := make(chan struct{})
				go func() { defer close(done); restarted.Run(run) }()
				defer func() { cancel(); <-done }()
				for {
					status, err := restarted.Do(run, "status", nil)
					if err != nil || run.Err() != nil {
						t.Fatal("retirement did not resume")
					}
					if obj(status)["bound"] == false {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				restarted.life.Lock()
				defer restarted.life.Unlock()
				checkUnbound(t, restarted)
				return
			}
			before = calls.Load()
			if _, err := c.Do(t.Context(), "unbind", object{"force": true}); err != nil || calls.Load() != before {
				t.Fatal("local unbind retried remote cleanup", err)
			}
			checkUnbound(t, c)
		})
	}
}

func TestRetirementVersionNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		v4, v3   byte
		attempts int32
		clear    bool
	}{
		{"unavailable-then-denied", 3, 5, 1, false},
		{"identifier-then-denied", 2, 5, 1, false},
		{"unsupported-then-bad-credentials", 1, 4, 2, true},
		{"unsupported-then-denied", 1, 5, 2, true},
		{"unsupported-then-unavailable", 1, 3, 2, false},
		{"both-unsupported", 1, 1, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var handshakes atomic.Int32
			b, calls := unbindBroker(t, func(conn net.Conn) {
				packet, err := packets.ReadPacket(conn)
				cp, ok := packet.(*packets.ConnectPacket)
				n := handshakes.Add(1)
				if err != nil || !ok || n > tc.attempts || cp.ProtocolVersion != byte(5-n) {
					t.Error("unexpected retirement CONNECT")
					return
				}
				code := tc.v4
				if cp.ProtocolVersion == 3 {
					code = tc.v3
				}
				_, _ = conn.Write([]byte{0x20, 2, 0, code})
			})
			c := testPairConnector(t)
			c.parent = nil
			b = storeUnbindFixture(t, c, b)
			_, err := c.Do(t.Context(), "unbind", object{"yes": true, "bridge_id": b.BridgeID})
			if calls.Load() != tc.attempts || handshakes.Load() != tc.attempts {
				t.Fatal("wrong number of protocol attempts")
			}
			if tc.clear {
				if err != nil {
					t.Fatal(err)
				}
				checkUnbound(t, c)
				return
			}
			var fault *config.Fault
			b.Retiring = true
			if got, loadErr := c.load(); loadErr != nil || got != b || !errors.As(err, &fault) || fault.Code != "cleanup_pending" || fault.Exit != 4 {
				t.Fatal("transient refusal lost retryable retirement")
			}
		})
	}
}

func TestInterruptedLocalRetirement(t *testing.T) {
	for _, mode := range []string{"timer", "restart", "upgrade-restart", "ordinary-retry"} {
		t.Run(mode, func(t *testing.T) {
			b, calls := unbindBroker(t, func(net.Conn) { t.Error("local-only recovery contacted broker") })
			c := testPairConnector(t)
			c.parent = nil
			b = storeUnbindFixture(t, c, b)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			interrupt := func(force bool) {
				t.Helper()
				_, err := c.Do(ctx, "unbind", object{"yes": true, "force": force, "bridge_id": b.BridgeID})
				var fault *config.Fault
				if !errors.As(err, &fault) || fault.Code != "cleanup_pending" || !c.pending.Load() {
					t.Fatal("expected interrupted retirement")
				}
				b.Retiring, b.RetireLocalOnly = true, force
				if got, err := c.load(); err != nil || got != b {
					t.Fatal("wrong durable retirement scope")
				}
			}
			if mode == "upgrade-restart" {
				interrupt(false)
			}
			interrupt(true)
			if mode == "ordinary-retry" {
				out, err := c.Do(t.Context(), "unbind", object{"yes": true})
				if err != nil || obj(out)["local_only"] != true {
					t.Fatal("retry widened cleanup scope")
				}
			} else {
				if mode != "timer" {
					c = New(c.root, nil)
				}
				run, stop := context.WithTimeout(t.Context(), 8*time.Second)
				done := make(chan struct{})
				go func() { defer close(done); c.Run(run) }()
				for run.Err() == nil {
					if status, err := c.Do(run, "status", nil); err == nil && obj(status)["bound"] == false {
						break
					}
					time.Sleep(20 * time.Millisecond)
				}
				stop()
				<-done
			}
			checkUnbound(t, c)
			if calls.Load() != 0 {
				t.Fatal("unexpected broker connection")
			}
		})
	}
}

func TestUnbindRequiresMatchingBridge(t *testing.T) {
	b, calls := unbindBroker(t, func(net.Conn) { t.Error("stale request contacted broker") })
	c := testPairConnector(t)
	c.parent = nil
	b = storeUnbindFixture(t, c, b)
	old := b.BridgeID
	if _, err := c.Do(t.Context(), "unbind", object{"bridge_id": old, "force": true}); err != nil {
		t.Fatal(err)
	}
	checkStale := func(want Binding) {
		t.Helper()
		for _, force := range []bool{false, true} {
			_, err := c.Do(t.Context(), "unbind", object{"bridge_id": old, "force": force})
			var fault *config.Fault
			if !errors.As(err, &fault) || fault.Code != "binding_changed" || fault.Exit != 3 {
				t.Fatal("stale confirmation accepted")
			}
			if got, err := c.load(); err != nil || got != want || calls.Load() != 0 || c.pending.Load() {
				t.Fatal("stale confirmation changed binding")
			}
		}
	}
	checkStale(Binding{})
	b.BridgeID = "new-bridge"
	prior := b.BindingID
	b = storeUnbindFixture(t, c, b)
	if b.BindingID == prior {
		t.Fatal("reused replacement identity")
	}
	checkStale(b)
}

func TestLegacyBindingIdentity(t *testing.T) {
	b, calls := unbindBroker(t, func(net.Conn) { t.Error("unexpected broker connection") })
	c := testPairConnector(t)
	c.parent = nil
	b.Retiring = true
	if err := config.WritePrivate(c.root, bindingFile, b); err != nil {
		t.Fatal(err)
	}
	if out, err := c.Do(t.Context(), "status", nil); err != nil || obj(out)["binding_id"] != nil {
		t.Fatal("unscoped status exposed local identity")
	}
	if got, err := c.load(); err != nil || got != b {
		t.Fatal("unscoped read mutated legacy binding")
	}
	ctx := WithLocalBindingID(t.Context())
	out, err := c.Do(ctx, "status", nil)
	if err != nil || !control.ValidUnbindOption("binding_id", obj(out)["binding_id"]) {
		t.Fatal("legacy binding not upgraded")
	}
	b.BindingID = str(obj(out)["binding_id"])
	c = New(c.root, nil)
	out, err = c.Do(ctx, "status", nil)
	if err != nil || obj(out)["binding_id"] != b.BindingID || obj(out)["pending_cleanup"] != true {
		t.Fatal("restart lost legacy identity or retirement")
	}
	for _, id := range []any{nil, 1, "", strings.Repeat("a", 63), strings.Repeat("f", 65), strings.Repeat("A", 64), strings.Repeat("g", 64)} {
		_, err := c.Do(ctx, "unbind", object{"binding_id": id, "force": true})
		var fault *config.Fault
		if !errors.As(err, &fault) || fault.Code != "invalid_request" {
			t.Fatal("accepted malformed binding ID")
		}
	}
	if got, err := c.load(); err != nil || got != b {
		t.Fatal("invalid requests changed binding")
	}
	if _, err := c.Do(ctx, "unbind", object{"binding_id": b.BindingID, "bridge_id": b.BridgeID, "force": true}); err != nil || calls.Load() != 0 {
		t.Fatal("matching local confirmation failed")
	}
	checkUnbound(t, c)
}

func TestForceUnbindOnline(t *testing.T) {
	b, calls := unbindBroker(t, func(conn net.Conn) {
		serveStartup(t, conn)
		packet, err := packets.ReadPacket(conn)
		p, ok := packet.(*packets.PublishPacket)
		if err != nil || !ok || len(p.Payload) == 0 || p.TopicName != "fixture/bridge/retire/presence" {
			t.Error("expected graceful offline presence")
			return
		}
		ack := packets.NewControlPacket(packets.Puback).(*packets.PubackPacket)
		ack.MessageID = p.MessageID
		_ = ack.Write(conn)
		_, _ = packets.ReadPacket(conn)
	})
	c := testPairConnector(t)
	c.pool = &syncFixturePool{changed: make(chan struct{})}
	if _, err := c.storeBinding(Binding{}, b); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !c.connected.Load() {
		if time.Now().After(deadline) {
			t.Fatal("startup failed")
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.pairing = &directPair{cancel: cancel}
	c.lastOwner, c.lastFailure = "fixture", "pairing_failed"
	c.synced.Store(14)
	changed := make(chan struct{})
	c.changed = changed
	if err := config.WritePrivate(c.root, pairingFile, pairingSession{ID: "fixture"}); err != nil {
		t.Fatal(err)
	}
	for _, args := range []object{nil, {"yes": false}, {"force": false, "bridge_id": b.BridgeID}} {
		_, err := c.Do(t.Context(), "unbind", args)
		var fault *config.Fault
		if !errors.As(err, &fault) || fault.Code != "confirmation_required" || !c.connected.Load() || ctx.Err() != nil || c.pending.Load() {
			t.Fatal("unconfirmed legacy removal", err)
		}
	}
	for _, args := range []object{{"force": nil}, {"force": "true"}, {"force": 1}, {"force": true, "extra": true}, {"yes": "true"}, {"bridge_id": nil}, {"bridge_id": 42}, {"bridge_id": ""}, {"bridge_id": "bad/id"}, {"bridge_id": " retire "}, {"bridge_id": strings.Repeat("a", 161)}} {
		if _, err := c.Do(t.Context(), "unbind", args); err == nil || !c.connected.Load() || ctx.Err() != nil || c.pending.Load() {
			t.Fatal("invalid args changed state")
		}
	}
	out, err := c.Do(t.Context(), "unbind", object{"force": true})
	if err != nil || obj(out)["local_only"] != true || calls.Load() != 1 || ctx.Err() == nil {
		t.Fatal("expected local-only unbind", err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("waiters not notified")
	}
	checkUnbound(t, c)
}
