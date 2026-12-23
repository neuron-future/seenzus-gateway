package seenzus

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

// The default close handler replies synchronously, before NextReader returns
// the peer's CloseError. Expire only the publisher's deadline before reading.
func TestMQTTWebsocketControlClose(t *testing.T) {
	for _, scheme := range []string{"ws", "wss"} {
		for _, order := range []string{"reply", "expired", "earlier", "private"} {
			t.Run(scheme+"/"+order, func(t *testing.T) {
				c, f, peer := dialWSLoopback(t, scheme)
				until := time.Now().Add(5 * time.Second)
				if c.SetReadDeadline(until) != nil || peer.SetReadDeadline(until) != nil {
					t.Fatal("read deadline")
				}
				if order == "earlier" {
					f.attempt.observe("read", io.ErrUnexpectedEOF)
				}
				if order != "reply" && c.SetWriteDeadline(time.Now()) != nil {
					t.Fatal("expire MQTT write")
				}
				code := websocket.CloseGoingAway
				if order == "private" {
					code = 4001
				}
				if err := peer.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), until); err != nil {
					t.Fatal("send close")
				}
				if _, err := c.Read(make([]byte, 1)); !websocket.IsCloseError(err, code) {
					t.Fatal("peer close missing")
				}
				if order == "reply" {
					if _, _, err := peer.ReadMessage(); !websocket.IsCloseError(err, code) {
						t.Fatal("close echo missing")
					}
					if !f.conn.Conn.(*mqttWebsocket).socket.frame.IsZero() {
						t.Fatal("close echo left a frame deadline")
					}
				} else {
					socket := f.conn.Conn.(*mqttWebsocket).socket
					if !errors.Is(socket.stopped, os.ErrDeadlineExceeded) {
						t.Fatal("reply did not time out")
					}
					if _, err := c.Write(nil); err == nil {
						t.Fatal("write after interrupted reply succeeded")
					}
				}
				f.attempt.observe("conn_lost", os.ErrDeadlineExceeded)
				want, closeCode := "ws_close", code
				if order == "earlier" {
					want, closeCode = "unexpected_eof", 0
				} else if order == "private" {
					closeCode = 0 // Keep the diagnostic allowlist.
				}
				if r := f.attempt.row; r.IO != "read" || r.Class != want || r.CloseCode != closeCode {
					t.Fatalf("first cause got %s/%s/%d want read/%s/%d", r.IO, r.Class, r.CloseCode, want, closeCode)
				}
			})
		}
	}
}

// Consume the Ping in Gorilla's real reader. The peer checks that an actual
// Pong was sent. Its write deadline must be gone without another data write.
func TestMQTTWebsocketControlPong(t *testing.T) {
	for _, scheme := range []string{"ws", "wss"} {
		t.Run(scheme, func(t *testing.T) {
			c, f, peer := dialWSLoopback(t, scheme)
			until := time.Now().Add(5 * time.Second)
			if c.SetDeadline(until) != nil || peer.SetReadDeadline(until) != nil {
				t.Fatal("set deadline")
			}
			pong := errors.New("pong received")
			peer.SetPongHandler(func(string) error { return pong })
			if peer.WriteControl(websocket.PingMessage, nil, until) != nil || peer.WriteMessage(websocket.BinaryMessage, make([]byte, 1)) != nil {
				t.Fatal("send control")
			}
			if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
				t.Fatal("receive after ping")
			}
			if _, _, err := peer.NextReader(); !errors.Is(err, pong) {
				t.Fatal("no pong")
			}
			socket := f.conn.Conn.(*mqttWebsocket).socket
			if !socket.frame.IsZero() || !socket.mqtt.Equal(until) {
				t.Fatalf("pong left frame deadline=%t kept MQTT=%t", !socket.frame.IsZero(), socket.mqtt.Equal(until))
			}
		})
	}
}

// Simulate the TLS record layer at the adapter boundary. Two socket writes
// belong to one control reply. A later protocol write does not install a
// WebSocket deadline. This does not synthesize an actual TLS KeyUpdate.
func TestMQTTWebsocketControlLifetime(t *testing.T) {
	for _, mode := range []string{"clear", "mqtt", "refresh", "blocked", "no-install"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := net.Pipe()
				defer a.Close()
				defer b.Close()
				s := &websocketSocket{Conn: a}
				start := time.Now()
				control := start.Add(time.Second)
				limit := start.Add(3 * time.Second)
				if mode == "no-install" {
					if s.SetWriteDeadline(control) != nil {
						t.Fatal("set initial limit")
					}
					if err := s.reply(func(time.Time) error { return nil }); err != nil || !s.frame.Equal(control) {
						t.Fatal("no-op cleared a different frame")
					}
					return
				}
				if s.setMQTTDeadline(limit) != nil {
					t.Fatal("set MQTT deadline")
				}
				write := func() error { _, err := s.Write(make([]byte, 1)); return err }
				read := func() {
					t.Helper()
					if _, err := io.ReadFull(b, make([]byte, 1)); err != nil {
						t.Fatal("missing byte")
					}
				}
				held, release := make(chan struct{}), make(chan struct{})
				done := make(chan error, 1)
				go func() {
					done <- s.reply(func(d time.Time) error {
						if err := s.SetWriteDeadline(time.Time{}); err != nil {
							return err
						}
						if err := s.SetWriteDeadline(d); err != nil {
							return err
						}
						if err := write(); err != nil {
							return err
						}
						if err := write(); err != nil {
							return err
						}
						close(held)
						<-release
						return nil
					})
				}()
				read()
				synctest.Wait()
				if mode == "blocked" {
					select {
					case err := <-done:
						if !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) != time.Second {
							t.Fatal("second record lost deadline")
						}
					case <-time.After(2 * time.Second):
						t.Fatal("control frame deadline did not span records")
					}
					return
				}
				read()
				<-held
				// Change limits after the last physical write, before the handler returns.
				switch mode {
				case "refresh":
					if s.SetWriteDeadline(control) != nil {
						t.Fatal("replace frame limit")
					}
				case "clear":
					if s.setMQTTDeadline(time.Time{}) != nil {
						t.Fatal("clear MQTT")
					}
				case "mqtt":
					limit = start.Add(2 * time.Second)
					if s.setMQTTDeadline(limit) != nil {
						t.Fatal("refresh MQTT")
					}
				}
				close(release)
				if err := <-done; err != nil {
					t.Fatal("control reply failed")
				}
				time.Sleep(time.Second)
				if mode == "refresh" {
					if !s.frame.Equal(control) || !errors.Is(write(), os.ErrDeadlineExceeded) {
						t.Fatal("later frame lost its own limit")
					}
					return
				}
				go func() { done <- write() }()
				read()
				if err := <-done; err != nil {
					t.Fatal("independent protocol write inherited an expired deadline")
				}
				if mode == "mqtt" {
					go func() { done <- write() }()
					select {
					case err := <-done:
						if !errors.Is(err, os.ErrDeadlineExceeded) || !time.Now().Equal(limit) {
							t.Fatal("wrong MQTT deadline")
						}
					case <-time.After(2 * time.Second):
						t.Fatal("MQTT deadline was lost")
					}
				}
			})
		})
	}
}
