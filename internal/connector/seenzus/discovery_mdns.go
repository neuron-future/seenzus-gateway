package seenzus

import (
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
)

const discoveryService = "_seenzus-gw._tcp.local."

// Use a new instance AND host label for each window. Never use the OS host
// name, installation identity or the user-assigned display name in DNS.
func discoveryPacket(addr *net.TCPAddr, rid string, ttl uint32) dnsmessage.Message {
	service := dnsmessage.MustNewName(discoveryService)
	instance := dnsmessage.MustNewName(rid + "." + discoveryService)
	host := dnsmessage.MustNewName("gw-" + rid + ".local.")
	unique := dnsmessage.ClassINET | 0x8000
	return dnsmessage.Message{
		Header: dnsmessage.Header{Response: true, Authoritative: true},
		Answers: []dnsmessage.Resource{
			{Header: dnsmessage.ResourceHeader{Name: service, Class: dnsmessage.ClassINET, TTL: ttl},
				Body: &dnsmessage.PTRResource{PTR: instance}},
			{Header: dnsmessage.ResourceHeader{Name: instance, Class: unique, TTL: ttl},
				Body: &dnsmessage.SRVResource{Target: host, Port: uint16(addr.Port)}},
			{Header: dnsmessage.ResourceHeader{Name: instance, Class: unique, TTL: ttl},
				Body: &dnsmessage.TXTResource{TXT: []string{"v=1", "rid=" + rid}}},
			{Header: dnsmessage.ResourceHeader{Name: host, Class: unique, TTL: ttl},
				Body: &dnsmessage.AResource{A: [4]byte(addr.IP.To4())}},
		},
	}
}

func discoveryQuery(data []byte, answer *dnsmessage.Message) bool {
	var parser dnsmessage.Parser
	h, err := parser.Start(data)
	if err != nil || h.Response || h.OpCode != 0 {
		return false
	}
	for {
		q, err := parser.Question()
		if err != nil {
			return false
		}
		for _, a := range answer.Answers {
			if (q.Type == dnsmessage.TypeALL || q.Type == a.Header.Type) && strings.EqualFold(q.Name.String(), a.Header.Name.String()) {
				return true
			}
		}
	}
}

// Join only the multicast-capable interface owning the actual TLS endpoint.
func discoveryInterface(ip net.IP) (*net.Interface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagMulticast == 0 || iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, addr := range addrs {
			if candidate, _, err := net.ParseCIDR(addr.String()); err == nil && ip.Equal(candidate) {
				return &iface, nil
			}
		}
	}
	return nil, lanUnavailable()
}

type advertisement struct {
	stop    func()
	stopped atomic.Bool
}

func (a *advertisement) active() bool { return a != nil && !a.stopped.Load() }

func advertiseDiscovery(addr *net.TCPAddr, rid string, expires time.Time) (*advertisement, error) {
	iface, err := discoveryInterface(addr.IP)
	if err != nil {
		return nil, err
	}
	group := &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	conn, err := net.ListenMulticastUDP("udp4", iface, group)
	if err != nil {
		return nil, err
	}
	pc := ipv4.NewPacketConn(conn)
	if pc.SetMulticastInterface(iface) != nil || pc.SetMulticastTTL(255) != nil {
		conn.Close()
		return nil, lanUnavailable()
	}
	return serveDiscovery(conn, group, addr, rid, expires)
}

func serveDiscovery(conn *net.UDPConn, group *net.UDPAddr, addr *net.TCPAddr, rid string, expires time.Time) (*advertisement, error) {
	answer := discoveryPacket(addr, rid, 15)
	packet, err := answer.Pack()
	if err != nil {
		conn.Close()
		return nil, err
	}
	goodbye := discoveryPacket(addr, rid, 0)
	final, err := goodbye.Pack()
	if err != nil {
		conn.Close()
		return nil, err
	}
	send := func(data []byte) error {
		_ = conn.SetWriteDeadline(time.Now().Add(200 * time.Millisecond))
		_, err := conn.WriteToUDP(data, group)
		return err
	}
	if !time.Now().Before(expires) {
		conn.Close()
		return nil, lanUnavailable()
	}
	if err := send(packet); err != nil {
		conn.Close()
		return nil, err
	}

	// Serialize all writes with the goodbye, including a query already in
	// flight. Closing the socket releases the reader without taking c.life.
	var mu sync.Mutex
	ad := &advertisement{}
	ad.stop = func() {
		mu.Lock()
		defer mu.Unlock()
		if !ad.stopped.Swap(true) {
			_ = send(final)
			conn.Close()
		}
	}
	go func() {
		defer ad.stop()
		last := time.Now()
		next := last.Add(time.Second)
		buf := make([]byte, 4096)
		for {
			if expires.Before(next) {
				next = expires
			}
			_ = conn.SetReadDeadline(next)
			n, peer, err := conn.ReadFromUDP(buf)
			if err != nil && !isDiscoveryTimeout(err) {
				return
			}
			now := time.Now()
			if !now.Before(expires) {
				return
			}
			if now.Before(next) && (now.Sub(last) < time.Second || peer == nil || peer.Port != group.Port || !discoveryQuery(buf[:n], &answer)) {
				continue
			}
			mu.Lock()
			if !ad.active() || !time.Now().Before(expires) || send(packet) != nil {
				mu.Unlock()
				return
			}
			mu.Unlock()
			last, next = now, now.Add(10*time.Second)
		}
	}()
	return ad, nil
}

func isDiscoveryTimeout(err error) bool {
	e, ok := err.(net.Error)
	return ok && e.Timeout()
}
