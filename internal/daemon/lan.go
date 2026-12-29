package daemon

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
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
type fileIdentity struct {
	Listen      string `json:"listen"`
	Certificate string `json:"certificate"`
	Key         string `json:"key"`
}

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
	host := v.Listen
	if addr.Port() == 443 {
		host = strings.TrimSuffix(host, ":443")
	}
	return "https://" + host, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}, nil
}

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
	if err != nil || !jsontext.Value(data).IsValid() {
		return nil
	}
	var id fileIdentity
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&id) != nil {
		return nil
	}
	host, _, err := net.SplitHostPort(s.listen)
	if err != nil || !config.Loopback(host) {
		return nil
	}
	return s.openLAN(id.Listen, id)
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
	return result
}
