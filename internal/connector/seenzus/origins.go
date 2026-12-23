package seenzus

import (
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var dnsPart = regexp.MustCompile("^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$")

func (c *Connector) mapsLabel(label string) bool {
	for _, mapped := range c.origins {
		if mapped == label {
			return true
		}
	}
	return false
}

// httpsOrigin returns the canonical authority of an HTTPS URL, or the empty
// string. Configuration parsing separately forbids paths and queries.
func httpsOrigin(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || strings.ContainsAny(raw, "#\\") || strings.HasSuffix(u.Host, ":") {
		return ""
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" || ip.IsUnspecified() || ip.Is6() != strings.HasPrefix(u.Host, "[") {
			return ""
		}
		host = ip.String()
	} else {
		if len(host) > 253 || strings.ContainsAny(u.Host, "[]") {
			return ""
		}
		parts := strings.Split(host, ".")
		for _, part := range parts {
			if !dnsPart.MatchString(part) {
				return ""
			}
		}
		// Avoid browser interpretations of shortened or non-decimal IPv4.
		last := parts[len(parts)-1]
		if strings.Trim(last, "0123456789") == "" || strings.HasPrefix(strings.ToLower(last), "0x") {
			return ""
		}
		host = strings.ToLower(host)
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || port != strconv.FormatUint(n, 10) {
		return ""
	}
	return "https://" + net.JoinHostPort(host, port)
}

// Reject the whole policy on any malformed or duplicate entry, including
// equivalent spellings of the same origin. No patterns or implicit defaults.
func parseOrigins(data string) map[string]string {
	out := make(map[string]string)
	for line := range strings.Lines(data) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return nil
		}
		raw, label := fields[0], fields[1]
		origin := httpsOrigin(raw)
		if origin == "" || strings.ContainsAny(raw, "?%") || strings.Count(raw, "/") != 2 ||
			out[origin] != "" || label == "custom" || !matchesEnvironment(origin, label) {
			return nil
		}
		out[origin] = label
	}
	return out
}
