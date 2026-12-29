package config

import (
	"errors"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// LANListen accepts one canonical interface address, never a wildcard or a
// DNS name. A future managed DNS provider must supply its own verified origin.
func LANListen(value string) (netip.AddrPort, error) {
	addr, err := netip.ParseAddrPort(value)
	if err != nil || addr.String() != value || addr.Port() == 0 || !addr.Addr().IsPrivate() || addr.Addr().Zone() != "" || addr.Addr().Is4In6() {
		return netip.AddrPort{}, NewError(2, "lan_address", "Select a private interface IP and port.")
	}
	return addr, nil
}

func (s Settings) DisplayName() string {
	if s.MachineName != "" {
		return s.MachineName
	}
	if name, err := os.Hostname(); err == nil && name != "" {
		return name
	}
	return "seenzus-gateway"
}

func (s Settings) ControlURL() string {
	scheme := "http"
	if os.Getenv("SEENZUS_GATEWAY_TLS_CERT") != "" {
		scheme = "https"
	}
	endpoint := s.Listen
	if host, port, err := net.SplitHostPort(endpoint); err == nil {
		if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
			host = "127.0.0.1"
		} else if ip != nil && ip.IsLoopback() {
			host = ip.String()
		} else if strings.EqualFold(host, "localhost") {
			host = "localhost"
		}
		endpoint = net.JoinHostPort(host, port)
	}
	return scheme + "://" + endpoint
}

func Loopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback() || strings.EqualFold(host, "localhost")
}

// LocalURL normalizes wildcard listeners for both the control client and UI.
func LocalURL(listen string) (string, error) {
	host, port, err := net.SplitHostPort(listen)
	n, e := strconv.Atoi(port)
	if err != nil || e != nil || n < 1 || n > 65535 {
		return "", errors.New("invalid gateway listener")
	}
	address := Settings{Listen: net.JoinHostPort(host, strconv.Itoa(n))}.ControlURL()
	return address, ValidateURL(address)
}

func ValidateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || u.Path != "" && u.Path != "/" {
		return errors.New("invalid gateway URL")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !Loopback(u.Hostname())) {
		return errors.New("remote gateways require HTTPS")
	}
	return nil
}
func Defaults() (Settings, error) {
	s := Settings{Update: DefaultUpdate(), Listen: "127.0.0.1:9792", EnginePort: 8123, BrokerPort: 1883, Connectors: []string{}}
	if v := os.Getenv("SEENZUS_GATEWAY_LISTEN"); v != "" {
		s.Listen = v
	}
	for key, p := range map[string]*int{"SEENZUS_GATEWAY_PORT": &s.EnginePort, "SEENZUS_GATEWAY_MQTT_PORT": &s.BrokerPort} {
		if v := os.Getenv(key); v != "" {
			n, e := strconv.Atoi(v)
			if e != nil || n < 1 || n > 65535 {
				return s, NewError(2, "port", "Select a valid TCP port.")
			}
			*p = n
		}
	}
	host, port, e := net.SplitHostPort(s.Listen)
	n, err := strconv.Atoi(port)
	if e != nil || err != nil || n < 1 || n > 65535 || host == "" {
		return s, NewError(2, "listen", "Set SEENZUS_GATEWAY_LISTEN to an explicit host and port.")
	}
	return s, nil
}
func WithTargetLock(root string, fn func() error) error { return acquire(root, "targets", fn) }
