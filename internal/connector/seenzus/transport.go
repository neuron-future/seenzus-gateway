package seenzus

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"golang.org/x/net/proxy"
)

// Paho Disconnect(0) can return before its writer stops. Fence the socket
// synchronously when a Publish is abandoned during queue admission.
type fencedConn struct {
	net.Conn
	fenced    atomic.Bool
	closeOnce sync.Once
}

func (c *fencedConn) Write(data []byte) (int, error) {
	if c.fenced.Load() {
		return 0, net.ErrClosed
	}
	return c.Conn.Write(data)
}

func (c *fencedConn) fence() {
	c.fenced.Store(true)
	c.closeOnce.Do(func() {
		// Gorilla's write deadline is writer-local. Interrupt the actual socket
		// without racing that field or waiting for a TLS close-notify exchange.
		socket := c.Conn
		if ws, ok := socket.(interface{ UnderlyingConn() net.Conn }); ok {
			socket = ws.UnderlyingConn()
		}
		if secure, ok := socket.(*tls.Conn); ok {
			socket = secure.NetConn()
		}
		_ = socket.SetWriteDeadline(time.Now())
		_ = socket.Close()
	})
}

type transportFence struct {
	mu     sync.Mutex
	conn   *fencedConn
	fenced bool
}

func (f *transportFence) Fence() {
	f.mu.Lock()
	f.fenced = true
	c := f.conn
	f.mu.Unlock()
	if c != nil {
		c.fence()
	}
}

// Each client has one active connection and auto-reconnect is disabled.
// A dial that finishes after abandonment must never reach Paho.
func attachTransportFence(opts *mqtt.ClientOptions) *transportFence {
	f := new(transportFence)
	open := opts.CustomOpenConnectionFn
	if open == nil {
		open = openMQTTConn
	}
	opts.SetCustomOpenConnectionFn(func(uri *url.URL, options mqtt.ClientOptions) (net.Conn, error) {
		f.mu.Lock()
		stopped := f.fenced
		f.mu.Unlock()
		if stopped {
			return nil, net.ErrClosed
		}
		conn, err := open(uri, options)
		if err != nil {
			return nil, err
		}
		c := &fencedConn{Conn: conn}
		f.mu.Lock()
		if f.fenced {
			f.mu.Unlock()
			c.fence()
			return nil, net.ErrClosed
		}
		f.conn = c
		f.mu.Unlock()
		return c, nil
	})
	return f
}

// CustomOpenConnectionFn replaces Paho's dialer. Keep its WebSocket options,
// proxy selection and server certificate verification for the supported URLs.
func openMQTTConn(uri *url.URL, opts mqtt.ClientOptions) (net.Conn, error) {
	timeout := opts.ConnectTimeout
	if timeout == 0 {
		timeout = time.Duration(1<<63 - 1)
	}
	switch uri.Scheme {
	case "ws", "wss":
		endpoint := *uri
		endpoint.User = nil
		var cfg *tls.Config
		if uri.Scheme == "wss" {
			cfg = opts.TLSConfig
		}
		var ws mqtt.WebsocketOptions
		if opts.WebsocketOptions != nil {
			ws = *opts.WebsocketOptions
		}
		return mqtt.NewWebsocket(endpoint.String(), cfg, timeout, opts.HTTPHeaders, &ws)
	case "tcp", "mqtt", "ssl", "tls", "mqtts", "mqtt+ssl", "tcps":
	default:
		return nil, errors.New("unsupported MQTT transport")
	}
	dialer := opts.Dialer
	if dialer == nil {
		dialer = &net.Dialer{Timeout: timeout}
	}
	d := proxy.FromEnvironmentUsing(dialer)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var conn net.Conn
	var err error
	if cd, ok := d.(proxy.ContextDialer); ok {
		conn, err = cd.DialContext(ctx, "tcp", uri.Host)
	} else {
		conn, err = d.Dial("tcp", uri.Host)
	}
	if err != nil || uri.Scheme == "tcp" || uri.Scheme == "mqtt" {
		return conn, err
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if opts.TLSConfig != nil {
		cfg = opts.TLSConfig.Clone()
	}
	if cfg.ServerName == "" {
		cfg.ServerName = uri.Hostname()
	}
	secure := tls.Client(conn, cfg)
	if err := secure.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return secure, nil
}
