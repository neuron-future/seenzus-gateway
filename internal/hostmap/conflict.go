package hostmap

import (
	"context"
	"net"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

type linkResult int

const (
	inconclusive linkResult = iota
	clearLink
	conflictLink
)

func multicastClear(ctx context.Context) bool {
	return probeLinks(ctx, conflict) == clearLink
}

// MulticastConflict reports only confirmed foreign A/AAAA records. An
// inconclusive link still vetoes a hosts edit, but is not evidence of a peer.
func MulticastConflict(ctx context.Context, foreign func(net.IP) bool) bool {
	return probeLinks(ctx, foreign) == conflictLink
}

// A proxy can synthesize a benchmark-range DNS answer even if a different
// device owns the name on the local link. Check the fixed name on each link
// independently, using legacy unicast replies to a short-lived client socket.
func probeLinks(ctx context.Context, matches func(net.IP) bool) linkResult {
	interfaces, err := net.Interfaces()
	if err != nil {
		return inconclusive
	}
	results := make(chan linkResult, 128)
	count := 0
	result := clearLink
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagMulticast == 0 {
			continue
		}
		addresses, err := iface.Addrs()
		if err != nil {
			result = inconclusive
			continue
		}
		for _, a := range addresses {
			ip, _, e := net.ParseCIDR(a.String())
			if e != nil {
				result = inconclusive
				continue
			}
			if !conflict(ip) {
				continue
			}
			if ip.To4() == nil && !ip.IsLinkLocalUnicast() {
				continue
			}
			if count >= cap(results) {
				return inconclusive
			}
			count++
			go func() { results <- checkLink(ctx, &iface, ip, matches) }()
		}
	}
	for range count {
		select {
		case r := <-results:
			if r == conflictLink {
				return r
			}
			if r == inconclusive {
				result = r
			}
		case <-ctx.Done():
			return inconclusive
		}
	}
	if count == 0 || ctx.Err() != nil {
		return inconclusive
	}
	return result
}
func checkLink(ctx context.Context, iface *net.Interface, ip net.IP, matches func(net.IP) bool) linkResult {
	local := net.UDPAddr{IP: ip}
	remote := net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}
	network := "udp4"
	if ip.To4() == nil {
		network = "udp6"
		local.Zone = iface.Name
		remote.IP = net.ParseIP("ff02::fb")
		remote.Zone = iface.Name
	}
	conn, err := net.ListenUDP(network, &local)
	if err != nil {
		return inconclusive
	}
	defer conn.Close()
	if network == "udp4" {
		err = ipv4.NewPacketConn(conn).SetMulticastInterface(iface)
	} else {
		err = ipv6.NewPacketConn(conn).SetMulticastInterface(iface)
	}
	if err != nil {
		return inconclusive
	}
	host := dnsmessage.MustNewName(name + ".")
	msg := dnsmessage.Message{Questions: []dnsmessage.Question{
		{Name: host, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET},
		{Name: host, Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET},
	}}
	wire, err := msg.Pack()
	if err != nil {
		return inconclusive
	}
	var data [4096]byte
	result := clearLink
	for range 2 {
		if ctx.Err() != nil {
			return inconclusive
		}
		if _, err = conn.WriteToUDP(wire, &remote); err != nil {
			return inconclusive
		}
		if conn.SetReadDeadline(time.Now().Add(600*time.Millisecond)) != nil {
			return inconclusive
		}
		for ctx.Err() == nil {
			n, _, err := conn.ReadFromUDP(data[:])
			if e, ok := err.(net.Error); ok && e.Timeout() {
				break
			}
			if err != nil {
				return inconclusive
			}
			var reply dnsmessage.Message
			if reply.Unpack(data[:n]) != nil || !reply.Response {
				continue
			}
			for _, r := range append(reply.Answers, reply.Additionals...) {
				if !strings.EqualFold(r.Header.Name.String(), host.String()) {
					continue
				}
				switch body := r.Body.(type) {
				case *dnsmessage.AResource:
					if matches(net.IP(body.A[:])) {
						return conflictLink
					}
				case *dnsmessage.AAAAResource:
					if matches(net.IP(body.AAAA[:])) {
						return conflictLink
					}
				case *dnsmessage.CNAMEResource:
					result = inconclusive
				}
			}
		}
	}
	if ctx.Err() != nil {
		return inconclusive
	}
	return result
}
