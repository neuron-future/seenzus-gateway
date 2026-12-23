package seenzus

import (
	"bytes"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/gorilla/websocket"
)

func wsLoopback(t *testing.T, scheme string, serve func(*websocket.Conn)) (Binding, *mqtt.ClientOptions) {
	t.Helper()
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := websocket.Upgrader{Subprotocols: []string{"mqtt"}}
		ws, err := u.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		serve(ws)
	}))
	if scheme == "wss" {
		s.StartTLS()
	} else {
		s.Start()
	}
	t.Cleanup(s.Close)
	b := Binding{Broker: scheme + "://" + s.Listener.Addr().String() + "/mqtt", TopicRoot: "fixture", BridgeID: "test"}
	opts := clientOptions(b)
	if scheme == "wss" {
		roots := x509.NewCertPool()
		roots.AddCert(s.Certificate())
		opts.TLSConfig.RootCAs = roots
	}
	opts.WebsocketOptions = &mqtt.WebsocketOptions{Proxy: func(*http.Request) (*url.URL, error) { return nil, nil }}
	return b, opts
}

func dialWSLoopback(t *testing.T, scheme string) (net.Conn, *transportFence, *websocket.Conn) {
	t.Helper()
	peer := make(chan *websocket.Conn, 1)
	done := make(chan struct{})
	b, opts := wsLoopback(t, scheme, func(ws *websocket.Conn) { peer <- ws; <-done })
	t.Cleanup(func() { close(done) })
	f := attachTransportFence(opts)
	f.attempt = newAttempt(b)
	t.Cleanup(f.Fence)
	conn, err := opts.CustomOpenConnectionFn(opts.Servers[0], *opts)
	if err != nil {
		t.Fatal("loopback handshake failed")
	}
	return conn, f, <-peer
}

// Paho's keepalive writes independently of the publisher setting and
// clearing its deadline. Exercise the actual WebSocket connector under -race.
func TestMQTTWebsocketPingDeadline(t *testing.T) {
	for _, scheme := range []string{"ws", "wss"} {
		t.Run(scheme, func(t *testing.T) {
			conn, f, peer := dialWSLoopback(t, scheme)
			until := time.Now().Add(5 * time.Second)
			if err := peer.SetReadDeadline(until); err != nil {
				t.Fatal(err)
			}
			for _, set := range []func(time.Time) error{conn.SetWriteDeadline, conn.SetDeadline} {
				for _, d := range []time.Time{until, {}} {
					start := make(chan struct{})
					result := make(chan error, 2)
					go func() { <-start; result <- set(d) }()
					go func() { <-start; result <- packets.NewControlPacket(packets.Pingreq).Write(conn) }()
					close(start)
					for range 2 {
						if err := <-result; err != nil {
							t.Fatal("concurrent update or ping failed")
						}
					}
					kind, r, err := peer.NextReader()
					if err != nil || kind != websocket.BinaryMessage {
						t.Fatal("missing binary message")
					}
					msg, err := packets.ReadPacket(r)
					if _, ok := msg.(*packets.PingreqPacket); err != nil || !ok {
						t.Fatal("invalid ping")
					}
				}
			}
			f.Fence()
			if n, err := conn.Write(nil); n != 0 || !errors.Is(err, net.ErrClosed) {
				t.Fatal("fenced write")
			}
		})
	}
}

// Wait for the first fragment, then stop draining. Both a publisher and a
// ping can be inside Write, one waiting on Paho's writer lock. No deadline
// update or shutdown operation may require that lock.
func TestMQTTWebsocketBlockedWriter(t *testing.T) {
	for _, scheme := range []string{"ws", "wss"} {
		for _, stop := range []string{"deadline", "fence", "close"} {
			t.Run(scheme+"/"+stop, func(t *testing.T) {
				conn, f, peer := dialWSLoopback(t, scheme)
				client := transportSocket(f.conn.Conn).(*net.TCPConn)
				server := transportSocket(peer.UnderlyingConn()).(*net.TCPConn)
				if client.SetWriteBuffer(4096) != nil || server.SetReadBuffer(4096) != nil {
					t.Fatal("socket buffers")
				}
				if err := peer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
					t.Fatal(err)
				}
				result := make(chan error, 2)
				go func() { _, err := conn.Write(make([]byte, 4<<20)); result <- err }()
				if kind, _, err := peer.NextReader(); err != nil || kind != websocket.BinaryMessage {
					t.Fatal("writer did not start")
				}
				go func() { result <- packets.NewControlPacket(packets.Pingreq).Write(conn) }()
				completed := make(chan error, 1)
				go func() {
					if err := conn.SetDeadline(time.Now().Add(time.Minute)); err != nil {
						completed <- err
						return
					}
					completed <- conn.SetWriteDeadline(time.Time{})
				}()
				select {
				case err := <-completed:
					if err != nil {
						t.Fatal("deadline update failed")
					}
				case <-time.After(2 * time.Second):
					t.Fatal("deadline update waited for writer")
				}
				select {
				case <-result:
					t.Fatal("expected backpressure")
				default:
				}
				go func() {
					switch stop {
					case "deadline":
						completed <- conn.SetWriteDeadline(time.Now())
					case "fence":
						f.Fence()
						completed <- nil
					case "close":
						completed <- conn.Close()
					}
				}()
				timeout := time.After(2 * time.Second)
				select {
				case err := <-completed:
					if err != nil {
						t.Fatal("interrupt failed")
					}
				case <-timeout:
					t.Fatal("interrupt waited for writer")
				}
				for range 2 {
					select {
					case err := <-result:
						if err == nil || stop == "deadline" && !errors.Is(err, os.ErrDeadlineExceeded) {
							t.Fatal("unexpected blocked write result")
						}
					case <-timeout:
						t.Fatal("write did not exit")
					}
				}
				if n, err := conn.Write(nil); n != 0 || err == nil {
					t.Fatal("late write accepted")
				}
			})
		}
	}
}

// Advance beyond a superseded deadline and a cleared one, then check that
// intervening writes cannot consume or renew a connection-wide deadline.
func TestMQTTWebsocketDeadlineLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		c, _ := boundaryClient(t, a, &boundaryFrames{})
		start := time.Now()
		result := make(chan error, 1)
		send := func() {
			go func() { result <- packets.NewControlPacket(packets.Pingreq).Write(c) }()
			synctest.Wait()
		}
		send()
		if c.SetDeadline(start.Add(time.Second)) != nil || c.SetWriteDeadline(start.Add(3*time.Second)) != nil {
			t.Fatal("set")
		}
		time.Sleep(2 * time.Second)
		if c.SetDeadline(time.Time{}) != nil {
			t.Fatal("clear")
		}
		time.Sleep(2 * time.Second)
		if _, err := packets.ReadPacket(b); err != nil || <-result != nil {
			t.Fatal("superseded deadline interrupted write")
		}
		if c.SetWriteDeadline(start.Add(6*time.Second)) != nil {
			t.Fatal("set")
		}
		send()
		if _, err := packets.ReadPacket(b); err != nil || <-result != nil {
			t.Fatal("ping failed")
		}
		time.Sleep(time.Second)
		send()
		time.Sleep(time.Second - time.Millisecond)
		synctest.Wait()
		select {
		case <-result:
			t.Fatal("early timeout")
		default:
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		select {
		case err := <-result:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal("missing timeout")
			}
		default:
			t.Fatal("intervening write restarted deadline")
		}
	})
}

func readWSPacket(ws *websocket.Conn) packets.ControlPacket {
	kind, r, err := ws.NextReader()
	if err != nil || kind != websocket.BinaryMessage {
		return nil
	}
	p, _ := packets.ReadPacket(r)
	return p
}

func replyWSPacket(ws *websocket.Conn, p packets.ControlPacket) bool {
	var buf bytes.Buffer
	return p.Write(&buf) == nil && ws.WriteMessage(websocket.BinaryMessage, buf.Bytes()) == nil
}

func TestMQTTWebsocketReconnect(t *testing.T) {
	// Lose both the first CONNECT and its implicit 3.1 fallback. The next
	// ordinary client must start fresh and the old socket must stay fenced.
	var opens atomic.Int32
	b, options := wsLoopback(t, "wss", func(ws *websocket.Conn) {
		cp, ok := readWSPacket(ws).(*packets.ConnectPacket)
		n := opens.Add(1)
		if !ok || n > 3 || cp.ProtocolVersion != []byte{4, 3, 4}[n-1] {
			t.Error("unexpected protocol sequence")
			return
		}
		if n == 3 && replyWSPacket(ws, packets.NewControlPacket(packets.Connack)) {
			readWSPacket(ws)
		}
	})
	connect := func() (mqtt.Client, *transportFence, error) {
		o := *options
		f := attachTransportFence(&o)
		t.Cleanup(f.Fence)
		f.attempt = newAttempt(b)
		m := mqtt.NewClient(&o)
		return m, f, connectMQTT(m, f, time.Now().Add(6*time.Second))
	}
	_, first, err := connect()
	if err == nil || opens.Load() != 2 {
		t.Fatal("expected both protocol attempts to fail")
	}
	m, _, err := connect()
	if err != nil || !m.IsConnectionOpen() || opens.Load() != 3 {
		t.Fatal("failed to reconnect")
	}
	defer m.Disconnect(100)
	if n, err := first.conn.Write(nil); n != 0 || !errors.Is(err, net.ErrClosed) {
		t.Fatal("old connection still writable")
	}
}

func TestMQTTWebsocketRetirementFallback(t *testing.T) {
	var opens, clears atomic.Int32
	b, opts := wsLoopback(t, "wss", func(ws *websocket.Conn) {
		n := opens.Add(1)
		cp, ok := readWSPacket(ws).(*packets.ConnectPacket)
		if !ok || cp.ProtocolVersion != byte(5-n) {
			return
		}
		ack := packets.NewControlPacket(packets.Connack).(*packets.ConnackPacket)
		if n == 1 {
			ack.ReturnCode = packets.ErrRefusedBadProtocolVersion
		}
		if !replyWSPacket(ws, ack) || n != 2 {
			return
		}
		for range 2 {
			m, ok := readWSPacket(ws).(*packets.PublishPacket)
			if !ok || m.Qos != 1 || !m.Retain || len(m.Payload) != 0 {
				return
			}
			a := packets.NewControlPacket(packets.Puback).(*packets.PubackPacket)
			a.MessageID = m.MessageID
			clears.Add(1)
			if !replyWSPacket(ws, a) {
				return
			}
		}
		readWSPacket(ws)
	})
	b.Retiring = true
	if !new(Connector).retireWithOptions(t.Context(), b, opts, mqtt.NewClient) || opens.Load() != 2 || clears.Load() != 2 {
		t.Fatal("retirement did not negotiate and clear both retained messages")
	}
}

// Pause after TCP accepted the first write, while the caller still owns
// Gorilla's writer. Count actual socket calls, including any late fragments.
type heldSocketResult struct {
	net.Conn
	accepted, release chan struct{}
	calls             atomic.Int32
}

func (s *heldSocketResult) Write(p []byte) (int, error) {
	n, err := s.Conn.Write(p)
	if s.calls.Add(1) == 1 {
		close(s.accepted)
		<-s.release
	}
	return n, err
}

func TestMQTTWebsocketSocketCutoff(t *testing.T) {
	for _, tc := range []struct {
		scheme, stage string
		size          int
	}{
		{"ws", "queued", 1}, {"wss", "queued", 1}, {"ws", "fragment", 16 << 10}, {"wss", "fragment", 16 << 10},
	} {
		t.Run(tc.scheme+"/"+tc.stage, func(t *testing.T) {
			c, f, peer := dialWSLoopback(t, tc.scheme)
			socket := f.conn.Conn.(*mqttWebsocket).socket
			raw := &heldSocketResult{Conn: socket.Conn, accepted: make(chan struct{}), release: make(chan struct{})}
			socket.Conn = raw
			defer func() {
				select {
				case <-raw.release:
				default:
					close(raw.release)
				}
			}()
			until := time.Now().Add(5 * time.Second)
			if peer.SetReadDeadline(until) != nil || c.SetWriteDeadline(until) != nil {
				t.Fatal("set deadline")
			}
			type outcome struct {
				n   int
				err error
			}
			sent := make(chan outcome, 1)
			go func() { n, err := c.Write(make([]byte, tc.size)); sent <- outcome{n, err} }()
			select {
			case <-raw.accepted:
			case <-time.After(5 * time.Second):
				t.Fatal("no socket write")
			}
			ping := make(chan error, 1)
			go func() { ping <- packets.NewControlPacket(packets.Pingreq).Write(c) }()
			if err := c.SetWriteDeadline(time.Now()); err != nil {
				t.Fatal("deadline update")
			}
			close(raw.release)
			first := <-sent
			if tc.stage == "queued" {
				if first.n != tc.size || first.err != nil {
					t.Fatal("completed write retroactively failed")
				}
				kind, msg, err := peer.ReadMessage()
				if kind != websocket.BinaryMessage || err != nil || len(msg) != tc.size {
					t.Fatal("missing completed message")
				}
			} else if !errors.Is(first.err, os.ErrDeadlineExceeded) {
				t.Fatal("fragment not interrupted")
			}
			if err := <-ping; !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal("queued ping not interrupted")
			}
			if raw.calls.Load() != 1 {
				t.Fatal("late socket write")
			}
			if _, _, err := peer.ReadMessage(); err == nil {
				t.Fatal("late complete message")
			}
			if r := f.attempt.row; r.IO != "write" || r.Class != "timeout" {
				t.Fatalf("wrong cause %s/%s", r.IO, r.Class)
			}
			if _, err := c.Write(nil); err == nil {
				t.Fatal("timed-out stream reused")
			}

			// A new dial must not inherit the terminal error or deadline.
			next, other, peer2 := dialWSLoopback(t, tc.scheme)
			if peer2.SetReadDeadline(time.Now().Add(5*time.Second)) != nil || packets.NewControlPacket(packets.Pingreq).Write(next) != nil || readWSPacket(peer2) == nil {
				t.Fatal("fresh connection failed")
			}
			if err := next.Close(); err != nil || other.attempt.row.IO != "none" {
				t.Fatal("unexpected close diagnostic")
			}
		})
	}
}

func TestMQTTWebsocketCloseAfterPong(t *testing.T) {
	checkCloseWithPong(t, "before")
}

func TestMQTTWebsocketCloseHandoff(t *testing.T) {
	for _, order := range []string{"reply-first", "tls-first"} {
		t.Run(order, func(t *testing.T) { checkCloseWithPong(t, order) })
	}
}

func checkCloseWithPong(t *testing.T, order string) {
	t.Helper()
	conn, f, peer := dialWSLoopback(t, "wss")
	ws := f.conn.Conn.(*mqttWebsocket)
	s := ws.socket
	raw := s.Conn
	defer func() { s.Conn = raw }()
	var records bytes.Buffer
	var closeErr error
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		s.Conn = a
		drained := make(chan error, 1)
		go func() {
			_, err := records.ReadFrom(b)
			drained <- err
		}()
		finish := conn.Close
		if order != "before" {
			// Pause Close after retiring the previous frame, before Gorilla closes TLS.
			s.beginClose()
			finish = ws.Conn.Close
		}
		err := s.reply(func(d time.Time) error {
			if err := ws.WriteControl(websocket.PongMessage, nil, d); err != nil {
				return err
			}
			if order == "reply-first" {
				return nil
			}
			// Keep the reply on the stack until TLS takes over its deadline.
			closed := make(chan error, 1)
			go func() {
				time.Sleep(2 * time.Second)
				closed <- finish()
			}()
			closeErr = <-closed
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if order == "reply-first" {
			if !s.frame.IsZero() {
				t.Error("completed reply kept its deadline during close")
			}
			time.Sleep(2 * time.Second)
			closeErr = finish()
		}
		a.Close()
		if err := <-drained; err != nil {
			t.Fatal(err)
		}
	})
	if closeErr != nil {
		t.Errorf("close after Pong: %v", closeErr)
	}
	// Let the original TLS peer authenticate both records. With TCP still
	// open, only a complete close-notify can yield EOF after the Pong.
	if _, err := records.WriteTo(raw); err != nil {
		t.Fatal(err)
	}
	tlsPeer := peer.UnderlyingConn()
	if err := tlsPeer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var pong [6]byte // masked empty client frame
	if _, err := io.ReadFull(tlsPeer, pong[:]); err != nil || pong[0] != 0x8a || pong[1] != 0x80 {
		t.Fatalf("missing Pong: %v", err)
	}
	if n, err := tlsPeer.Read(pong[:]); n != 0 || err != io.EOF {
		t.Fatalf("missing close-notify: n=%d err=%v", n, err)
	}
}

func TestMQTTWebsocketCloseNotifyDeadline(t *testing.T) {
	for _, mode := range []string{"data", "later", "fence", "pending", "late"} {
		t.Run(mode, func(t *testing.T) {
			conn, f, _ := dialWSLoopback(t, "wss")
			ws := f.conn.Conn.(*mqttWebsocket)
			// After the real handshake, replace only TCP with a pipe whose peer
			// never reads. Keep Gorilla and TLS on the actual production path.
			s := ws.socket
			raw := s.Conn
			defer func() { s.Conn = raw }()
			synctest.Test(t, func(t *testing.T) {
				a, b := net.Pipe()
				defer a.Close()
				defer b.Close()
				s.Conn = a
				start := time.Now()
				done := make(chan error, 1)
				closeAndWait := func() {
					go func() { done <- conn.Close() }()
					synctest.Wait()
				}
				if mode == "pending" || mode == "late" {
					s.beginClose()
					err := s.reply(func(d time.Time) error {
						// TLS can take ownership on either side of Gorilla's
						// deadline installation, before the reply returns.
						if mode == "late" {
							closeAndWait()
						}
						if err := s.SetWriteDeadline(d); err != nil {
							return err
						}
						if mode == "pending" {
							closeAndWait()
						}
						return nil
					})
					if err != nil {
						t.Fatal(err)
					}
				} else {
					closeAndWait()
				}
				limit := start.Add(5 * time.Second)
				s.mu.Lock()
				closing, frame := s.closing, s.frame
				s.mu.Unlock()
				if !closing || !frame.Equal(limit) {
					t.Fatal("TLS did not install its close-notify deadline")
				}
				// Gorilla sets the frame deadline before TLS rejects the write.
				if mode == "later" {
					ws.Conn.SetWriteDeadline(start.Add(time.Minute))
				}
				if _, err := conn.Write([]byte{1}); !errors.Is(err, net.ErrClosed) {
					t.Fatalf("concurrent write: %v", err)
				}
				s.mu.Lock()
				frame = s.frame
				s.mu.Unlock()
				if !frame.Equal(limit) {
					t.Errorf("frame changed close-notify deadline from %v to %v", limit, frame)
				}
				if mode == "fence" {
					f.Fence()
					limit = start
				}
				select {
				case <-done:
					if !time.Now().Equal(limit) {
						t.Fatalf("close took %v, want %v", time.Since(start), limit.Sub(start))
					}
				case <-time.After(6 * time.Second):
					t.Fatal("close-notify still blocked after five seconds")
				}
			})
		})
	}
}
