package daemon

import (
	"context"
	"crypto/tls"
	"errors"
	"html/template"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// A provider owns both the verified public origin and the server identity.
// Managed domain provisioning can implement this without trusting Host or
// forwarded headers as a source of names.
type lanIdentity interface {
	serverIdentity() (string, *tls.Config, error)
}
type fileIdentity config.LANPolicy

func (v fileIdentity) serverIdentity() (string, *tls.Config, error) {
	addr, err := config.LANListen(v.Listen)
	if err != nil || !filepath.IsAbs(v.Certificate) || !filepath.IsAbs(v.Key) {
		return "", nil, errors.New("invalid LAN settings")
	}
	pair, err := tls.LoadX509KeyPair(v.Certificate, v.Key)
	if err != nil {
		return "", nil, err
	}
	leaf := pair.Leaf
	if leaf == nil || leaf.VerifyHostname(addr.Addr().String()) != nil || time.Now().Before(leaf.NotBefore) || !time.Now().Before(leaf.NotAfter) {
		return "", nil, errors.New("invalid LAN certificate")
	}
	return lanURL(v.Listen), &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}, nil
}

func lanURL(listen string) string { return "https://" + strings.TrimSuffix(listen, ":443") }

type lanKey struct{}

func onLAN(r *http.Request) bool { return r.Context().Value(lanKey{}) == true }

// Do not route control, bearer, callback or legacy bootstrap endpoints onto
// the optional listener. A LAN request must target its configured TLS origin.
func (s *Server) serveLAN(w http.ResponseWriter, r *http.Request) {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !peer.Addr().Unmap().IsPrivate() || r.TLS == nil || "https://"+r.Host != s.lanOrigin || r.TLS.ServerName != "" {
		http.Error(w, "Invalid LAN origin", http.StatusForbidden)
		return
	}
	path := r.URL.Path
	if !(path == "/" || strings.HasPrefix(path, "/assets/") || strings.HasPrefix(path, "/auth/") || path == "/api/v1/health" || strings.HasPrefix(path, "/api/web/")) ||
		path == "/api/web/login" || path == "/api/web/local-bootstrap" || path == "/api/web/ticket-login" {
		http.NotFound(w, r)
		return
	}
	s.serveClients(w, r.WithContext(context.WithValue(r.Context(), lanKey{}, true)))
}

func (s *Server) lanListener() net.Listener {
	path := filepath.Join(s.root, "web-lan.json")
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	s.lanState = "invalid_settings"
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 8192 {
		return nil
	}
	data, err := config.ReadManagedFile(path)
	if err != nil {
		return nil
	}
	id, err := config.ParseLANPolicy(data)
	if err != nil {
		return nil
	}
	host, _, err := net.SplitHostPort(s.listen)
	if err != nil || !config.Loopback(host) {
		return nil
	}
	return s.openLAN(id.Listen, s.lanProvider(id))
}

func (s *Server) lanProvider(id config.LANPolicy) lanIdentity {
	if id.Certificate != "" || id.Key != "" {
		return fileIdentity(id)
	}
	return &localIdentity{root: s.root, listen: id.Listen, readOnly: s.readOnly}
}

func (s *Server) openLAN(listen string, provider lanIdentity) net.Listener {
	s.lanState = "invalid_identity"
	origin, cfg, err := provider.serverIdentity()
	if err != nil {
		return nil
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		s.lanState = "address_unavailable"
		return nil
	}
	s.lanOrigin, s.lanState = origin, "ready"
	s.lanTLS, _ = provider.(*localIdentity)
	return tls.NewListener(ln, cfg)
}

func (s *Server) dashboardInfo() map[string]string {
	cfg, _ := config.Load(s.root)
	result := map[string]string{"name": cfg.DisplayName(), "local_url": cfg.ControlURL(), "lan": "disabled"}
	if s.lanState != "" {
		result["lan"] = s.lanState
	}
	if s.lanOrigin != "" {
		result["lan_url"] = s.lanOrigin
	}
	if s.lanTLS != nil {
		trust := s.lanTLS.trust()
		result["lan_ca_sha256"], result["lan_leaf_sha256"] = trust.CA, trust.Leaf
		if s.publicURL == "" && s.callbackURL == "" {
			result["lan_trust_url"] = cfg.ControlURL() + "/lan-trust"
			result["lan_ca_url"] = cfg.ControlURL() + "/lan-trust/ca.crt"
		}
	}
	return result
}

var trustPage = template.Must(template.New("trust").Parse(`<!doctype html>
<html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>seenzus-gateway · LAN HTTPS</title>
<main><h1>局域网证书 / LAN HTTPS</h1>
<p>在网关主机上运行 <code>seenzus-gateway status --target local --json</code>，核对网关地址和根证书指纹后再安装。证书告警时请勿登录。</p>
<p lang="en">Check the address and CA fingerprint against the host CLI before installing. Stop on any certificate warning.</p>
<p>{{.Origin}}</p>
<h2>根证书 / CA SHA-256</h2><code><bdi>{{.CA}}</bdi></code>
<p><a download href="/lan-trust/ca.crt">下载公开根证书 / Download CA (.crt)</a></p>
<h2>站点证书 / Server SHA-256</h2><code><bdi>{{.Leaf}}</bdi></code></main></html>`))

// Bootstrap trust only on the direct control socket. No dashboard session,
// password or exception to a browser warning is needed to obtain the public CA.
func (s *Server) serveLANTrust(w http.ResponseWriter, r *http.Request) {
	if s.lanTLS == nil || onLAN(r) || !s.loopbackSocket(r, false) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "Use GET", http.StatusMethodNotAllowed)
		return
	}
	if site := r.Header.Values("Sec-Fetch-Site"); len(site) > 0 && !oneHeader(r, "Sec-Fetch-Site", "none") && !oneHeader(r, "Sec-Fetch-Site", "same-origin") {
		http.Error(w, "Use the local gateway address", http.StatusForbidden)
		return
	}
	trust := s.lanTLS.trust()
	if r.URL.Path == "/lan-trust/ca.crt" {
		w.Header().Set("Content-Type", "application/x-x509-ca-cert")
		w.Header().Set("Content-Disposition", `attachment; filename="seenzus-gateway-ca.crt"`)
		_, _ = w.Write(trust.DER)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = trustPage.Execute(w, struct{ Origin, CA, Leaf string }{s.lanOrigin, trust.CA, trust.Leaf})
}
