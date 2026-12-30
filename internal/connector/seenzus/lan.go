package seenzus

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"math/big"
	"mime"
	"net"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func lanUnavailable() error {
	return config.NewError(4, "lan_unavailable", "Select a reachable local interface using SEENZUS_GATEWAY_PAIR_LAN_IP, or choose relay pairing.")
}
func lanIP() (net.IP, error) { return selectIP(false) }
func selectIP(relay bool) (net.IP, error) {
	if relay {
		if _, e := os.Stat("/.dockerenv"); e == nil || os.Getenv("WSL_DISTRO_NAME") != "" {
			return nil, lanUnavailable()
		}
	}
	return firstIP(interfaceIPs(relay))
}

// A host-network container has the same LAN interfaces as the host. Other
// containers and WSL cannot establish reachability for native clients.
func localListenIP() (net.IP, error) { return firstIP(localListenIPs()) }

func localListenIPs() ([]net.IP, error) {
	_, err := os.Stat("/.dockerenv")
	if !lanNamespace(err == nil, os.Getenv("SEENZUS_GATEWAY_HOST_NETWORK") == "1", os.Getenv("WSL_DISTRO_NAME") != "") {
		return nil, lanUnavailable()
	}
	return interfaceIPs(true)
}
func lanNamespace(container, host, wsl bool) bool { return !wsl && (!container || host) }

func firstIP(ips []net.IP, err error) (net.IP, error) {
	if err != nil {
		return nil, err
	}
	return ips[0], nil
}

func interfaceIPs(relay bool) ([]net.IP, error) {
	preferred := os.Getenv("SEENZUS_GATEWAY_PAIR_LAN_IP")
	type candidate struct {
		ip          net.IP
		rank, index int
	}
	var candidates []candidate
	interfaces, e := net.Interfaces()
	if e != nil {
		return nil, lanUnavailable()
	}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, e := iface.Addrs()
		if e != nil {
			continue
		}
		name := strings.ToLower(iface.Name)
		for _, addr := range addrs {
			ip, _, e := net.ParseCIDR(addr.String())
			ip = ip.To4()
			if e != nil || ip == nil || (!ip.IsPrivate() && !(ip[0] == 100 && ip[1]&192 == 64)) {
				continue
			}
			if relay && (!ip.IsPrivate() || strings.Contains(name, "tun") || strings.Contains(name, "virtual") || strings.Contains(name, "vethernet") || strings.Contains(name, "docker") || strings.HasPrefix(name, "br-") || strings.Contains(name, "wsl") || strings.Contains(name, "vmnet") || strings.Contains(name, "tailscale") || strings.Contains(name, "vpn") || strings.HasPrefix(name, "veth")) {
				continue
			}
			if preferred != "" {
				if ip.String() == preferred {
					return []net.IP{ip}, nil
				}
				continue
			}
			rank := 2
			switch {
			case strings.Contains(name, "virtual") || strings.Contains(name, "vethernet") || strings.Contains(name, "docker") || strings.HasPrefix(name, "br-") || strings.Contains(name, "wsl") || strings.Contains(name, "vmnet") || strings.Contains(name, "tun") && !strings.Contains(name, "tailscale"):
				continue
			case strings.Contains(name, "tailscale"):
				rank = 1
			case strings.Contains(name, "wi-fi") || strings.Contains(name, "ethernet") || strings.HasPrefix(name, "en") || strings.HasPrefix(name, "wl") || strings.HasPrefix(name, "eth"):
				rank = 0
			}
			candidates = append(candidates, candidate{ip, rank, iface.Index})
		}
	}
	if len(candidates) == 0 {
		return nil, lanUnavailable()
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.rank != b.rank {
			return a.rank < b.rank
		}
		if a.index != b.index {
			return a.index < b.index
		}
		return a.ip.String() < b.ip.String()
	})
	ips := make([]net.IP, len(candidates))
	for i, candidate := range candidates {
		ips[i] = candidate.ip
	}
	return ips, nil
}
func (c *Connector) startLAN(p *directPair, out object, ip net.IP) error {
	if ip == nil {
		selectIP := c.lanAddress
		if selectIP == nil {
			selectIP = lanIP
		}
		var e error
		ip, e = selectIP()
		if e != nil {
			return e
		}
	}
	pub, key, e := ed25519.GenerateKey(rand.Reader)
	if e != nil {
		return unavailable()
	}
	serial, e := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 126))
	if e != nil {
		return unavailable()
	}
	cert := &x509.Certificate{SerialNumber: serial, IPAddresses: []net.IP{ip}, NotBefore: time.Now().Add(-time.Minute), NotAfter: p.expires, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, e := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
	if e != nil {
		return unavailable()
	}
	token, e := config.Random()
	if e != nil {
		return unavailable()
	}
	p.digest = sha256.Sum256([]byte(token))
	listen := c.listenLAN
	if listen == nil {
		listen = net.Listen
	}
	ln, e := listen("tcp4", net.JoinHostPort(ip.String(), "0"))
	if e != nil {
		return lanUnavailable()
	}
	p.listener = ln
	p.address = "https://" + ln.Addr().String()
	pin := sha256.Sum256(der)
	invitation := object{"v": 1, "mode": "lan", "machine_name": out["machine_name"], "address": p.address, "claim_token": token, "expires_at": p.expires, "cert_sha256": hex.EncodeToString(pin[:])}
	if p.rid != "" {
		invitation["rid"], invitation["environment"] = p.rid, p.environment
	}
	data, _ := json.Marshal(invitation)
	code := base64.RawURLEncoding.EncodeToString(data)
	out["address"] = p.address
	out["connection_code"] = code
	out["qr_text"] = v2Namespace + "://pair?mode=lan&code=" + code
	if p.rid != "" {
		out["qr_text"] = "seenzus://pair?mode=lan&code=" + code
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { c.claimPair(p, w, r) }), ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 7 * time.Second, WriteTimeout: 10 * time.Second, MaxHeaderBytes: 4096, ErrorLog: log.New(io.Discard, "", 0)}
	srv.SetKeepAlivesEnabled(false)
	listener := tls.NewListener(ln, &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}})
	go func() {
		_ = srv.Serve(listener)
		if p.rid != "" {
			c.life.Lock()
			defer c.life.Unlock()
			if c.pairing == p {
				c.clearPair()
			}
		}
	}()
	return nil
}

type claimBody struct {
	Token       string `json:"claim_token"`
	Environment string `json:"environment"`
	Source      struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Type string `json:"type"`
	} `json:"source"`
	MQTT struct {
		Scheme   string `json:"scheme"`
		Host     string `json:"host"`
		Port     int    `json:"port"`
		Bridge   string `json:"bridgeId"`
		User     string `json:"username"`
		Password string `json:"password"`
		Topic    string `json:"topicRoot"`
		Path     string `json:"path"`
	} `json:"mqtt"`
}

// Read an object with unique, case-sensitive protocol field names. The typed
// decoder alone also accepts case-insensitive aliases and repeated keys.
func claimFields(raw []byte, allowed ...string) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	start, err := dec.Token()
	if err != nil || start != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage, len(allowed))
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		if err != nil || !ok || !slices.Contains(allowed, name) || fields[name] != nil {
			return nil, false
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return nil, false
		}
		fields[name] = value
	}
	end, err := dec.Token()
	return fields, err == nil && end == json.Delim('}') && dec.Decode(new(any)) == io.EOF
}

func decodeClaim(raw []byte, out *claimBody) bool {
	fields, ok := claimFields(raw, "claim_token", "environment", "source", "mqtt")
	if !ok {
		return false
	}
	_, sourceOK := claimFields(fields["source"], "id", "name", "type")
	_, mqttOK := claimFields(fields["mqtt"], "scheme", "host", "port", "bridgeId", "username", "password", "topicRoot", "path")
	return sourceOK && mqttOK && json.Unmarshal(raw, out) == nil
}

func (c *Connector) claimPair(p *directPair, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.URL.Path != "/api/pair/claim" || r.URL.RawPath != "" || r.URL.RawQuery != "" || r.URL.ForceQuery || r.Host != strings.TrimPrefix(p.address, "https://") || r.TLS == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != "POST" {
		w.Header().Set("Allow", "POST")
		w.WriteHeader(405)
		return
	}
	if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		w.WriteHeader(403)
		return
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		w.WriteHeader(415)
		return
	}
	var in claimBody
	raw, readErr := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if p.rid != "" && readErr == nil {
		c.claimDiscovery(p, w, r, raw)
		return
	}
	if readErr != nil || !decodeClaim(raw, &in) {
		w.WriteHeader(400)
		return
	}
	digest := sha256.Sum256([]byte(in.Token))
	if len(in.Token) != 64 || subtle.ConstantTimeCompare(digest[:], p.digest[:]) != 1 {
		w.WriteHeader(403)
		return
	}
	c.life.Lock()
	defer c.life.Unlock()
	if c.parent == nil || c.parent.Err() != nil || c.pairing != p || p.candidate != nil || !time.Now().Before(p.expires) {
		w.WriteHeader(410)
		return
	}
	b, err := c.load()
	if err != nil || b.Broker != "" {
		w.WriteHeader(409)
		return
	}
	next, err := in.binding()
	if err != nil {
		w.WriteHeader(400)
		return
	}
	if p.issuer.MCP {
		err = guarded(p.issuer, func() error {
			p.approvalID = uuid()
			p.candidate = &next
			c.notify()
			p.listener.Close()
			p.listener = nil
			return nil
		})
		if err != nil {
			c.clearPair()
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(object{"bound": false, "status": "approval_required"})
		return
	}
	if _, err = c.finishDirect(p, next); err != nil {
		w.WriteHeader(503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(object{"bound": true})
}
func (i claimBody) binding() (Binding, error) {
	var zero Binding
	if _, ok := environments[i.Environment]; !ok && i.Environment != "custom" {
		return zero, invalid()
	}
	if !segment.MatchString(i.Source.ID) || !segment.MatchString(i.Source.Type) || !validMachineName(i.Source.Name) {
		return zero, invalid()
	}
	m := i.MQTT
	if !segment.MatchString(m.Bridge) || m.Port < 1 || m.Port > 65535 || m.Host == "" || len(m.Host) > 253 || strings.ContainsAny(m.Host, "[]/%@?# \\") || strings.Contains(m.Host, ":") && net.ParseIP(m.Host) == nil || len(m.Password) > 4096 || len(m.User) > 512 || m.User == "" || m.Password == "" {
		return zero, invalid()
	}
	if _, ok := brokerPorts[m.Scheme]; !ok {
		return zero, invalid()
	}
	b, err := bindingFromPair(object{"mqtt": object{"scheme": m.Scheme, "host": m.Host, "port": m.Port, "bridgeId": m.Bridge, "topicRoot": m.Topic, "path": m.Path, "username": m.User, "password": m.Password}}, "")
	if err != nil || !secureCredentials(b) {
		return zero, invalid()
	}
	b.Environment = i.Environment
	b.Source = "lan_claim"
	b.SourceID = i.Source.ID
	b.SourceType = i.Source.Type
	b.SourceName = i.Source.Name
	return b, nil
}
