package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
)

type principal struct{ id, scope string }

const browserLifetime = 30 * time.Minute

type browserSession struct {
	principal
	credentialHash  string
	credentialScope string
	proofHash       string
	origin          string
	until           time.Time
}
type browserStore struct {
	mu       sync.Mutex
	sessions map[string]browserSession
	tickets  map[string]browserTicket
}

func fingerprint(s string) string { sum := sha256.Sum256([]byte(s)); return hex.EncodeToString(sum[:]) }
func (s *Server) master(token string) (principal, bool) {
	var a config.Auth
	if token == "" || config.ReadPrivate(s.root, "daemon.json", &a) != nil {
		return principal{}, false
	}
	if sameToken(token, a.Admin) {
		return principal{"local-admin", access.Admin}, true
	}
	if sameToken(token, a.Read) {
		return principal{"local-read", access.ReadOnly}, true
	}
	return principal{}, false
}
func (s *Server) bearer(r *http.Request, external bool) (principal, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return principal{}, false
	}
	if p, ok := s.master(token); ok {
		return p, true
	}
	if external {
		if t, ok := s.agents.Check(token); ok {
			return principal{"agent/" + t.ID, t.Scope}, true
		}
	}
	return principal{}, false
}

// Cookies are shared across ports. Only the origin-specific proof and
// server-side checks authorize use of the instance's cookie.
func (s *Server) cookieName(base string) string {
	instance, _ := s.instance.Load().(string)
	return "seenzus_gateway_web_" + fingerprint(instance + "\x00" + base)[:32]
}
func (b browserSession) matches(r *http.Request, base string) bool {
	proof := r.Header.Get("X-seenzus-gateway-Session-Proof")
	return len(proof) == 64 && b.origin == base && sameToken(b.proofHash, fingerprint(proof))
}

func (s *Server) browser(r *http.Request, base string) (browserSession, string, bool) {
	cookies := r.CookiesNamed(s.cookieName(base))
	if len(cookies) != 1 || len(cookies[0].Value) != 64 {
		return browserSession{}, "", false
	}
	id := fingerprint(cookies[0].Value)
	s.browsers.mu.Lock()
	defer s.browsers.mu.Unlock()
	b, ok := s.browsers.sessions[id]
	if !ok || !b.matches(r, base) {
		return browserSession{}, "", false
	}
	var a config.Auth
	if e := config.ReadPrivate(s.root, "daemon.json", &a); e != nil {
		return b, "", false
	}
	token := a.Read
	if b.credentialScope == localOwner {
		claimed, _, err := config.OwnerState(s.root)
		if err != nil || !claimed {
			return b, "", false
		}
		token = a.Admin
	} else if b.credentialScope == access.Admin {
		token = a.Admin
	}
	if !time.Now().Before(b.until) || !sameToken(b.credentialHash, fingerprint(token)) {
		delete(s.browsers.sessions, id)
		return browserSession{}, "", false
	}
	return b, id, true
}
func (s *Server) login(w http.ResponseWriter, r *http.Request, base, token string) (any, error) {
	p, ok := s.master(token)
	if !ok {
		return nil, config.NewError(3, "invalid_login", "A local gateway credential is required.")
	}
	return s.newBrowser(w, r, base, p, p.scope, fingerprint(token), true)
}
func (s *Server) newBrowser(w http.ResponseWriter, r *http.Request, base string, p principal, credentialScope, credentialHash string, remember bool) (any, error) {
	key, e := config.Random()
	if e != nil {
		return nil, e
	}
	proof, e := config.Random()
	if e != nil {
		return nil, e
	}
	now := time.Now()
	lifetime := browserLifetime
	if credentialScope == localOwner && remember {
		lifetime = 7 * 24 * time.Hour
	}
	until := now.Add(lifetime)
	maxAge := 0
	if remember {
		maxAge = int(lifetime.Seconds())
	}
	s.browsers.mu.Lock()
	defer s.browsers.mu.Unlock()
	if s.browsers.sessions == nil {
		s.browsers.sessions = make(map[string]browserSession)
	}
	for id, v := range s.browsers.sessions {
		if !v.until.After(now) {
			delete(s.browsers.sessions, id)
		}
	}
	if len(s.browsers.sessions) >= 256 {
		return nil, config.NewError(4, "session_limit", "Too many active browser sessions.")
	}
	if old, e := r.Cookie(s.cookieName(base)); e == nil {
		id := fingerprint(old.Value)
		if b, ok := s.browsers.sessions[id]; ok && b.matches(r, base) {
			delete(s.browsers.sessions, id)
		}
	}
	s.browsers.sessions[fingerprint(key)] = browserSession{principal: p, credentialScope: credentialScope, credentialHash: credentialHash, proofHash: fingerprint(proof), origin: base, until: until}
	http.SetCookie(w, &http.Cookie{Name: s.cookieName(base), Value: key, Path: "/api/web/", HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode, MaxAge: maxAge})
	return map[string]string{"scope": s.scope(p), "proof": proof, "proof_expires_at": until.UTC().Format(time.RFC3339Nano)}, nil
}
func (s *Server) scope(p principal) string {
	if s.readOnly {
		return access.ReadOnly
	}
	return p.scope
}
func (s *Server) requestBase(r *http.Request) (string, bool) {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	base := scheme + "://" + r.Host
	if config.ValidateURL(base) != nil {
		return "", false
	}
	if onLAN(r) {
		return base, r.TLS != nil && base == s.lanOrigin
	}
	if s.publicURL != "" && base == s.publicURL {
		return base, true
	}
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		return "", false
	}
	lh, lp, err := net.SplitHostPort(s.listen)
	if err != nil || lp != port {
		return "", false
	}
	if strings.EqualFold(lh, host) || (config.Loopback(host) && (config.Loopback(lh) || isWildcard(lh))) {
		return base, true
	}
	if isWildcard(lh) && r.TLS != nil {
		ip := net.ParseIP(host)
		addresses, _ := net.InterfaceAddrs()
		for _, a := range addresses {
			local, _, _ := net.ParseCIDR(a.String())
			if ip != nil && ip.Equal(local) {
				return base, true
			}
		}
	}
	return "", false
}
func isWildcard(s string) bool {
	ip := net.ParseIP(s)
	return s == "" || ip != nil && ip.IsUnspecified()
}
func originOK(r *http.Request, base string, required bool) bool {
	if len(r.Header.Values("Origin")) > 1 {
		return false
	}
	raw := r.Header.Get("Origin")
	if raw == "" {
		return !required
	}
	u, e := url.Parse(raw)
	return e == nil && u.User == nil && raw == base
}
func documentHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data: blob:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
}
func decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if typ != "application/json" {
		fail(w, 2, 415, "content_type", "Use application/json.")
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	if r.URL.Path == "/api/web/command" {
		return decodeCommand(w, d, dst)
	}
	if d.Decode(dst) != nil || d.Decode(new(any)) != io.EOF {
		fail(w, 2, 400, "invalid_json", "Send one JSON object.")
		return false
	}
	return true
}

// Validate names before decoding a command into a map. A repeated selector
// could otherwise discard the restricted part of a mixed request.
func decodeCommand(w http.ResponseWriter, d *json.Decoder, dst any) bool {
	var raw json.RawMessage
	if d.Decode(&raw) != nil || d.Decode(new(any)) != io.EOF || !jsontext.Value(raw).IsValid() || json.Unmarshal(raw, dst) != nil {
		fail(w, 2, 400, "invalid_json", "Send one unambiguous command.")
		return false
	}
	return true
}

func webResult(w http.ResponseWriter, data any, err error) {
	res, exit := control.Result(data, err)
	writeWebResult(w, res, exit)
}

func writeWebResult(w http.ResponseWriter, res control.Envelope, exit int) {
	status := map[int]int{0: 200, 1: 500, 2: 400, 3: 403, 4: 503}[exit]
	if res.Error != nil && res.Error.Code == "invalid_login" {
		status = 401
	}
	if res.Error != nil && res.Error.Code == "binding_changed" {
		status = http.StatusConflict
	}
	respond(w, res, exit, status)
}
func forbidden() error {
	return config.NewError(3, "read_only", "A writable administrator session is required.")
}
func invalidArgs() error {
	return config.NewError(2, "invalid_request", "Invalid arguments for this operation.")
}
