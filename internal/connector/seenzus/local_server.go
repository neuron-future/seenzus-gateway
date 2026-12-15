package seenzus

import (
	"bufio"
	"context"
	"net"
	"sync"
	"time"
)

// The server belongs to a single binding, not to an MQTT connection. Losing
// the broker does not renew or destroy a live lease.
type localServer struct {
	ctx       context.Context
	connector *Connector
	binding   Binding

	mu         sync.Mutex
	address    string
	grants     map[string]*localLease
	operations map[string]time.Time
	receipts   map[string]*localDelivery
	commands   map[string]*localAttempt
	wake       chan struct{}
}

func localBinding(b Binding) bool { return trustedGateway(b) }

func newLocalServer(ctx context.Context, c *Connector, b Binding) *localServer {
	return &localServer{ctx: ctx, connector: c, binding: b,
		grants: make(map[string]*localLease), operations: make(map[string]time.Time),
		receipts: make(map[string]*localDelivery), commands: make(map[string]*localAttempt),
		wake: make(chan struct{}, 1)}
}

func (s *localServer) active() bool {
	return s.ctx.Err() == nil && !s.connector.pending.Load() && s.connector.local.Load() == s
}

func (c *Connector) localPresence(b Binding, out object) {
	s := c.local.Load()
	if s == nil || s.binding != b {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.address != "" && s.active() {
		obj(out["capabilities"])["lan_v2"] = true
		out["lanAddress"] = s.address
		out["mqttTls"] = true
	}
}

func localIPv4(ip net.IP) bool {
	ip = ip.To4()
	return ip != nil && ip.IsPrivate() && ip[3] != 0 && ip[3] != 255
}

// Bind only the address we report. A DHCP change or a busy port should
// suppress discovery until the listener is actually ready again.
func (s *localServer) start() func() {
	var listener net.Listener
	var workers sync.WaitGroup
	refresh := func() {
		ip, err := localListenIP()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.prune(time.Now())
		if listener != nil {
			if err == nil && s.address == ip.String() {
				return
			}
			listener.Close()
			listener = nil
			s.address = ""
		}
		if err != nil || !localIPv4(ip) || !s.active() {
			return
		}
		listener, err = net.Listen("tcp4", net.JoinHostPort(ip.String(), "45827"))
		if err != nil {
			return
		}
		s.address = ip.String()
		workers.Add(1)
		go func(ln net.Listener) {
			defer workers.Done()
			s.serve(ln)
			s.mu.Lock()
			if listener == ln {
				s.address = ""
				listener = nil
			}
			s.mu.Unlock()
		}(listener)
	}
	refresh()
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(10 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-s.ctx.Done():
				s.mu.Lock()
				if listener != nil {
					listener.Close()
				}
				s.address = ""
				clear(s.grants)
				s.receipts = nil
				s.mu.Unlock()
				workers.Wait()
				return
			case <-tick.C:
				refresh()
			}
		}
	}()
	return func() { <-done }
}

func (s *localServer) serve(ln net.Listener) {
	defer ln.Close()
	slots := make(chan struct{}, 16)
	var clients sync.WaitGroup
	defer clients.Wait()
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		remote, ok := conn.RemoteAddr().(*net.TCPAddr)
		if !ok || !remote.IP.IsPrivate() || !s.active() {
			conn.Close()
			continue
		}
		select {
		case slots <- struct{}{}:
			clients.Add(1)
			go func() {
				defer clients.Done()
				defer func() { <-slots }()
				s.exchange(conn)
			}()
		default:
			conn.Close()
		}
	}
}

func (s *localServer) exchange(conn net.Conn) {
	defer conn.Close()
	ctx, cancel := context.WithTimeout(s.ctx, 1500*time.Millisecond)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	frame, err := bufio.NewReaderSize(conn, 8193).ReadSlice('\n')
	if err != nil {
		return
	}
	if reply := s.frame(ctx, string(frame[:len(frame)-1])); reply != "" {
		_, _ = conn.Write([]byte(reply + "\n"))
	}
}
