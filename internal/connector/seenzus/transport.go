package seenzus

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/gorilla/websocket"
	"golang.org/x/net/proxy"
)

// Paho Disconnect(0) can return before its writer stops. Fence the socket
// synchronously when a Publish is abandoned during queue admission.
type fencedConn struct {
	net.Conn
	owner     *transportFence
	fenced    atomic.Bool
	closeOnce sync.Once
}

func (c *fencedConn) Write(data []byte) (int, error) {
	if c.fenced.Load() {
		return 0, net.ErrClosed
	}
	n, err := c.Conn.Write(data)
	if c.owner != nil {
		if err != nil {
			c.owner.attempt.observe("write", err)
		}
		// Paho writes a complete MQTT packet per Write. Offline presence is
		// the only application frame left once the regular senders have joined.
		if err == nil && n > 0 && n == len(data) && data[0] == 0x33 && c.owner.offline.Load() {
			c.owner.offlineWritten.Store(true)
		}
	}
	return n, err
}

func (c *fencedConn) Read(data []byte) (int, error) {
	n, err := c.Conn.Read(data)
	if err != nil && c.owner != nil {
		c.owner.attempt.observe("read", err)
	}
	return n, err
}

func (c *fencedConn) fence() {
	c.fenced.Store(true)
	c.closeOnce.Do(func() {
		if ws, ok := c.Conn.(*mqttWebsocket); ok {
			ws.socket.interrupt(net.ErrClosed)
			return
		}
		// Gorilla's write deadline is writer-local. Interrupt the actual socket
		// without racing that field or waiting for a TLS close-notify exchange.
		socket := transportSocket(c.Conn)
		_ = socket.SetWriteDeadline(time.Now())
		_ = socket.Close()
	})
}

func transportSocket(conn net.Conn) net.Conn {
	if ws, ok := conn.(interface{ UnderlyingConn() net.Conn }); ok {
		conn = ws.UnderlyingConn()
	}
	if secure, ok := conn.(*tls.Conn); ok {
		conn = secure.NetConn()
	}
	return conn
}

type transportFence struct {
	attempt                 *mqttAttempt
	offline, offlineWritten atomic.Bool
	mu                      sync.Mutex
	conn                    *fencedConn
	fenced                  bool
}

func (f *transportFence) Fence() {
	f.attempt.closingNow()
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
			f.attempt.observe("dial", err)
			return nil, err
		}
		if ws, ok := conn.(*mqttWebsocket); ok {
			ws.socket.attempt = f.attempt
		}
		c := &fencedConn{Conn: conn, owner: f}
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
		return dialMQTTWebsocket(endpoint.String(), cfg, timeout, opts.HTTPHeaders, ws)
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

// Only closed sets of local operation names and error classes reach status.
// Never retain an error, URL, packet, callback or client in the history.
type mqttHistory struct {
	mu                   sync.Mutex
	records              [32]*mqttAttempt
	sequence, reconnects uint64
}

var attemptNumber atomic.Uint64

type mqttAttempt struct {
	mu                 sync.Mutex
	started, heartbeat time.Time
	settled, closing   bool
	row                mqttExit
}

type mqttExit struct {
	Sequence     uint64 `json:"sequence"`
	Attempt      uint64 `json:"attempt"`
	At           string `json:"at_utc"`
	Elapsed      int64  `json:"elapsed_ms"`
	Online       bool   `json:"was_online"`
	Kind         string `json:"exit_kind"`
	Trigger      string `json:"trigger"`
	Phase        string `json:"phase"`
	Operation    string `json:"operation"`
	Transport    string `json:"transport"`
	IO           string `json:"io_op"`
	Class        string `json:"error_class"`
	TriggerClass string `json:"trigger_error_class"`
	LostClass    string `json:"connection_lost_class"`
	CloseCode    int    `json:"ws_close_code,omitempty"`
	Queue        int64  `json:"queue_ms"`
	Admit        int64  `json:"admit_ms"`
	Token        int64  `json:"token_wait_ms"`
	Bytes        int    `json:"frame_bytes"`
	Age          int64  `json:"heartbeat_age_ms"`
}

func newAttempt(b Binding) *mqttAttempt {
	transport := "tcp"
	u, _ := url.Parse(b.Broker)
	if u != nil {
		switch u.Scheme {
		case "ws", "wss":
			transport = u.Scheme
		case "mqtts", "ssl", "tls", "mqtt+ssl", "tcps":
			transport = "tls"
		}
	}
	return &mqttAttempt{started: time.Now(), row: mqttExit{Attempt: attemptNumber.Add(1), Transport: transport, IO: "none", Class: "none", TriggerClass: "none", LostClass: "none"}}
}

func boundedMS(d time.Duration) int64 { return min(max(d.Milliseconds(), 0), 1<<31-1) }

func (a *mqttAttempt) online() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.row.Online = true
	a.heartbeat = time.Now()
}

// Enforce the status boundary independently of the calling sites. A new
// operation cannot accidentally introduce a topic or error as a label.
func diagnosticSite(reason, phase, op string) (string, string, string) {
	switch op {
	case "session", "result", "refusal", "catalog", "catalog_clear", "presence_clear", "startup", "full", "diff", "readback", "online", "heartbeat", "offline", "auth_change", "lan_receipt":
	default:
		op = "unknown"
	}
	switch phase {
	case "connect", "subscribe", "connection", "queue", "admit", "qos0_write", "qos1_unconfirmed", "sync", "exit":
	default:
		phase = "unknown"
	}
	switch reason {
	case "connect_timeout", "connect_error", "subscribe_timeout", "subscribe_error", "conn_lost", "pool_sync_exit", "abandon:offline:deadline":
		return reason, phase, op
	}
	if suffix, ok := strings.CutPrefix(reason, "publish:"+op+":"); ok {
		switch suffix {
		case "queue_full", "queue_timeout", "encode", "admit_error", "token_error", "unconfirmed":
			return reason, phase, op
		}
	}
	if rest, ok := strings.CutPrefix(reason, "abandon:"); ok {
		cause, where, _ := strings.Cut(rest, ":")
		switch cause {
		case "pool_generation", "pool_unready", "pool_membership", "shutdown", "publish_deadline":
			if where == "write_pending" || where == "admit" {
				return reason, phase, op
			}
		}
	}
	return "unknown", phase, op
}

func (a *mqttAttempt) trigger(reason, phase, op string, err error, j *mqttJob) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.row.Trigger != "" || a.settled {
		return
	}
	a.row.Trigger, a.row.Phase, a.row.Operation = diagnosticSite(reason, phase, op)
	a.row.TriggerClass, _ = mqttError(err)
	if j != nil {
		now := time.Now()
		start, accepted := j.handoff, j.admitted
		if start.IsZero() {
			start = now
		}
		if accepted.IsZero() {
			accepted = now
		}
		a.row.Queue = boundedMS(start.Sub(j.queued))
		a.row.Admit = boundedMS(accepted.Sub(start))
		a.row.Token = boundedMS(now.Sub(accepted))
		a.row.Bytes = min(max(j.size, 0), 268435460)
	}
}

func (a *mqttAttempt) closingNow() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.closing = true
	a.mu.Unlock()
}

func (a *mqttAttempt) observe(op string, err error) {
	if a == nil || err == nil {
		return
	}
	switch op {
	case "read", "write", "dial", "conn_lost":
	default:
		return
	}
	class, code := mqttError(err)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closing && (class == "closed" || class == "eof") {
		return
	}
	if op == "conn_lost" && a.row.LostClass == "none" {
		a.row.LostClass = class
	}
	if a.row.Class == "none" || (a.row.IO == "conn_lost" && op != "conn_lost") {
		a.row.IO, a.row.Class, a.row.CloseCode = op, class, code
	}
}

func mqttError(err error) (string, int) {
	if err == nil {
		return "none", 0
	}
	var ws *websocket.CloseError
	var dns *net.DNSError
	var tlsErr *tls.CertificateVerificationError
	var unknownCA x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var host x509.HostnameError
	var timeout net.Error
	switch {
	case errors.As(err, &ws):
		switch ws.Code {
		case 1000, 1001, 1002, 1003, 1005, 1006, 1007, 1008, 1009, 1010, 1011, 1012, 1013, 1014, 1015:
			return "ws_close", ws.Code
		}
		return "ws_close", 0
	case errors.As(err, &dns):
		return "dns", 0
	case errors.As(err, &tlsErr) || errors.As(err, &unknownCA) || errors.As(err, &invalid) || errors.As(err, &host):
		return "tls_verify", 0
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected_eof", 0
	case errors.Is(err, io.EOF):
		return "eof", 0
	case errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe):
		return "closed", 0
	case errors.Is(err, syscall.ECONNRESET) || runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(10054)):
		return "reset", 0
	case errors.Is(err, syscall.EPIPE) || runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(109)):
		return "broken_pipe", 0
	case errors.Is(err, mqtt.ErrNotConnected):
		return "not_connected", 0
	case errors.As(err, &timeout) && timeout.Timeout():
		return "timeout", 0
	}
	for code := byte(1); code <= 5; code++ {
		if errors.Is(err, packets.ConnErrors[code]) {
			return "connack_refused", 0
		}
	}
	switch err.Error() {
	case "publish was broken by timeout":
		return "admission_timeout", 0
	case "pingresp not received, disconnecting":
		return "keepalive", 0
	}
	return "unknown", 0
}

func (h *mqttHistory) finish(a *mqttAttempt, kind string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.settled {
		return
	}
	a.settled = true
	switch kind {
	case "retry", "retire", "shutdown":
	default:
		kind = "unknown"
	}
	if kind == "retry" {
		h.reconnects++
	}
	if a.row.Trigger == "" {
		a.row.Trigger, a.row.Operation, a.row.Phase = kind, "session", "exit"
	}
	now := time.Now()
	a.row.Kind = kind
	a.row.At = now.UTC().Format(time.RFC3339Nano)
	a.row.Elapsed = boundedMS(now.Sub(a.started))
	if !a.heartbeat.IsZero() {
		a.row.Age = boundedMS(now.Sub(a.heartbeat))
	}
	h.records[h.sequence%32] = a
	h.sequence++
	a.row.Sequence = h.sequence
}

func (h *mqttHistory) status() object {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := min(h.sequence, 32)
	rows := make([]mqttExit, 0, n)
	for i := h.sequence - n; i < h.sequence; i++ {
		a := h.records[i%32]
		a.mu.Lock()
		rows = append(rows, a.row)
		a.mu.Unlock()
	}
	return object{"sequence": h.sequence, "dropped": h.sequence - n, "reconnect_count": h.reconnects, "records": rows}
}
