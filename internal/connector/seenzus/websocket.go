package seenzus

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/gorilla/websocket"
)

// Match Paho's NewWebsocket dialer and binary stream, but install a deadline
// adapter below TLS. NewWebsocket doesn't expose Gorilla's NetDialContext.
func dialMQTTWebsocket(endpoint string, cfg *tls.Config, timeout time.Duration, headers http.Header, opts mqtt.WebsocketOptions) (net.Conn, error) {
	if opts.Proxy == nil {
		opts.Proxy = http.ProxyFromEnvironment
	}
	var socket *websocketSocket
	d := websocket.Dialer{
		Proxy:            opts.Proxy,
		HandshakeTimeout: timeout,
		TLSClientConfig:  cfg,
		Subprotocols:     []string{"mqtt"},
		ReadBufferSize:   opts.ReadBufferSize,
		WriteBufferSize:  opts.WriteBufferSize,
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			raw, err := new(net.Dialer).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			socket = &websocketSocket{Conn: raw}
			return socket, nil
		},
	}
	ws, _, err := d.Dial(endpoint, headers)
	if err != nil {
		return nil, err
	}
	// Gorilla validates the peer's Close before calling the handler, but
	// reports CloseError to Read only after attempting the reply.
	closeHandler, pingHandler := ws.CloseHandler(), ws.PingHandler()
	ws.SetCloseHandler(func(code int, text string) error {
		socket.attempt.observe("read", &websocket.CloseError{Code: code})
		return socket.reply(func() error { return closeHandler(code, text) })
	})
	ws.SetPingHandler(func(data string) error {
		return socket.reply(func() error { return pingHandler(data) })
	})
	return &mqttWebsocket{Conn: ws, socket: socket}, nil
}

// The MQTT publisher and keepalive share one absolute socket deadline.
// Gorilla resets its own deadline before every fragment (including control
// frames). Never let that reset extend the publisher's budget. Serialize only
// deadline changes, not I/O: a blocked Write must remain interruptible.
type websocketSocket struct {
	net.Conn
	attempt     *mqttAttempt
	mu          sync.Mutex
	mqtt, frame time.Time
	stopped     error
	frameLimits uint64
	closing     bool
}

func (s *websocketSocket) SetWriteDeadline(d time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Gorilla sets a frame deadline before TLS rejects a concurrent write.
	// During Close, only tighten the limit so close-notify stays bounded.
	if s.closing && !s.frame.IsZero() && (d.IsZero() || d.After(s.frame)) {
		return s.stopped
	}
	if !d.IsZero() {
		s.frameLimits++
	}
	s.frame = d
	return s.applyLocked()
}

// The sole reader runs Gorilla's control handlers synchronously. Data
// fragments install zero, so only a nonzero limit counts as a new control
// deadline. Release it after the whole reply, never after one TCP write.
// TLS protocol writes (e.g. KeyUpdate) bypass Gorilla's next frame reset.
func (s *websocketSocket) reply(send func() error) error {
	s.mu.Lock()
	before := s.frameLimits
	s.mu.Unlock()
	err := send()
	s.mu.Lock()
	defer s.mu.Unlock()
	// A later limit, even with the same timestamp, belongs to another
	// operation. TLS close-notify also installs its own write deadlines.
	if !s.closing && s.stopped == nil && s.frameLimits == before+1 && !s.frame.IsZero() {
		s.frame = time.Time{}
		_ = s.applyLocked()
	}
	return err
}

func (s *websocketSocket) setMQTTDeadline(d time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mqtt = d
	return s.applyLocked()
}

func (s *websocketSocket) deadlineLocked() time.Time {
	if s.frame.IsZero() || !s.mqtt.IsZero() && s.mqtt.Before(s.frame) {
		return s.mqtt
	}
	return s.frame
}

func (s *websocketSocket) applyLocked() error {
	if s.stopped != nil {
		return s.stopped
	}
	return s.Conn.SetWriteDeadline(s.deadlineLocked())
}

func (s *websocketSocket) interrupt(reason error) error {
	s.mu.Lock()
	if s.stopped == nil {
		s.stopped = reason
		// A fence also forces a past deadline. Don't report that as the
		// publisher's timeout, or let a close wake the reader before observe.
		if reason == os.ErrDeadlineExceeded {
			s.attempt.observe("write", reason)
		}
		_ = s.Conn.SetWriteDeadline(time.Now())
	}
	reason = s.stopped
	s.mu.Unlock()
	_ = s.Conn.Close()
	return reason
}

func (s *websocketSocket) Write(p []byte) (int, error) {
	s.mu.Lock()
	stopped, d := s.stopped, s.deadlineLocked()
	expired := !d.IsZero() && !time.Now().Before(d)
	s.mu.Unlock()
	if stopped != nil {
		return 0, stopped
	}
	if expired {
		return 0, s.interrupt(os.ErrDeadlineExceeded)
	}
	// A successful write remains successful even if the caller resumes late.
	n, err := s.Conn.Write(p)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		err = s.interrupt(os.ErrDeadlineExceeded)
	}
	return n, err
}

type mqttWebsocket struct {
	*websocket.Conn
	socket          *websocketSocket
	readMu, writeMu sync.Mutex
	reader          io.Reader
}

func (c *mqttWebsocket) UnderlyingConn() net.Conn { return c.socket.Conn }

func (c *mqttWebsocket) Close() error {
	s := c.socket
	s.mu.Lock()
	if !s.closing {
		s.closing = true
		// A completed reply may still own the frame limit. Retire it once,
		// before TLS installs its own deadline, even if Close races Close.
		if !s.frame.IsZero() {
			s.frame = time.Time{}
			_ = s.applyLocked()
		}
	}
	s.mu.Unlock()
	return c.Conn.Close()
}

func (c *mqttWebsocket) SetDeadline(d time.Time) error {
	if err := c.SetReadDeadline(d); err != nil {
		return err
	}
	return c.SetWriteDeadline(d)
}

func (c *mqttWebsocket) SetWriteDeadline(d time.Time) error {
	return c.socket.setMQTTDeadline(d)
}

func (c *mqttWebsocket) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.WriteMessage(websocket.BinaryMessage, p); err != nil {
		// Gorilla hides temporary net.Errors, including the socket's timeout.
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return 0, os.ErrDeadlineExceeded
		}
		return 0, err
	}
	return len(p), nil
}

func (c *mqttWebsocket) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	for {
		if c.reader == nil {
			_, r, err := c.NextReader()
			if err != nil {
				return 0, err
			}
			c.reader = r
		}
		n, err := c.reader.Read(p)
		if err != io.EOF {
			return n, err
		}
		c.reader = nil
		if n != 0 {
			return n, nil
		}
	}
}
