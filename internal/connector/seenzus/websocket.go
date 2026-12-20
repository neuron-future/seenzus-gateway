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
	// Match Gorilla's default reply payloads, one-second limit and error
	// handling, but pass an identifiable deadline through WriteControl.
	ws.SetCloseHandler(func(code int, _ string) error {
		socket.attempt.observe("read", &websocket.CloseError{Code: code})
		return socket.reply(func(d time.Time) error {
			_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), d)
			return nil
		})
	})
	ws.SetPingHandler(func(data string) error {
		return socket.reply(func(d time.Time) error {
			err := ws.WriteControl(websocket.PongMessage, []byte(data), d)
			if err == websocket.ErrCloseSent {
				return nil
			}
			if e, ok := err.(net.Error); ok && e.Temporary() {
				return nil
			}
			return err
		})
	})
	return &mqttWebsocket{Conn: ws, socket: socket}, nil
}

// The MQTT publisher and keepalive share one absolute socket deadline.
// Gorilla resets its own deadline before every fragment (including control
// frames). Never let that reset extend the publisher's budget. Serialize only
// deadline changes, not I/O: a blocked Write must remain interruptible.
type websocketSocket struct {
	net.Conn
	attempt            *mqttAttempt
	mu                 sync.Mutex
	mqtt, frame        time.Time
	stopped            error
	frameSeq, replySeq uint64
	replyDeadline      time.Time
	closing            bool
}

// Gorilla and TLS both call the same net.Conn method, potentially while
// a reply is still running. WriteControl forwards its time.Time unchanged.
// A private location marks the source without changing the instant; restore
// the original monotonic deadline before applying it to the socket.
var replyLocation = time.FixedZone("websocket-reply", 0)

func (s *websocketSocket) SetWriteDeadline(d time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fromReply := d.Location() == replyLocation
	// The first TLS deadline supersedes any reply, even an expired one.
	// Once TLS owns the limit, late Gorilla frames cannot change it.
	if s.closing && !s.frame.IsZero() && s.frameSeq != s.replySeq &&
		(fromReply || d.IsZero() || d.After(s.frame)) {
		return s.stopped
	}
	s.frameSeq++
	if fromReply {
		s.replySeq = s.frameSeq
		d = s.replyDeadline
	}
	s.frame = d
	return s.applyLocked()
}

// The sole reader runs control handlers synchronously. Only retire the
// deadline installed by this reply, including during the handoff to TLS.
func (s *websocketSocket) reply(send func(time.Time) error) error {
	d := time.Now().Add(time.Second)
	s.mu.Lock()
	s.replyDeadline = d
	before := s.frameSeq
	s.mu.Unlock()
	err := send(d.In(replyLocation))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped == nil && s.replySeq != before && s.replySeq == s.frameSeq && !s.frame.IsZero() {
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
	c.socket.beginClose()
	return c.Conn.Close()
}

func (s *websocketSocket) beginClose() {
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
