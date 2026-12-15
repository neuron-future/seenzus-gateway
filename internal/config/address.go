package config

import (
	"errors"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
)

func Loopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback() || strings.EqualFold(host, "localhost")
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
