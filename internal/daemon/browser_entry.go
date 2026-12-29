package daemon

import (
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const ticketLifetime = 90 * time.Second

var ticketShape = regexp.MustCompile("^[a-f0-9]{64}$")

type browserTicket struct {
	principal
	credentialHash, credentialScope, origin string
	expires                                 time.Time
}

func oneHeader(r *http.Request, name, value string) bool {
	vals := r.Header.Values(name)
	return len(vals) == 1 && vals[0] == value
}
func browserFetch(r *http.Request, base string) bool {
	if !oneHeader(r, "Origin", base) || !oneHeader(r, "X-seenzus-gateway-Web", "1") {
		return false
	}
	for k, val := range map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Dest": "empty"} {
		if len(r.Header.Values(k)) != 0 && !oneHeader(r, k, val) {
			return false
		}
	}
	if len(r.Header.Values("Sec-Fetch-Mode")) != 0 && !oneHeader(r, "Sec-Fetch-Mode", "cors") && !oneHeader(r, "Sec-Fetch-Mode", "same-origin") {
		return false
	}
	return true
}

func (s *Server) localSocket(r *http.Request) bool {
	return !config.MachineGateway(s.root) && s.loopbackSocket(r, false)
}

// Only authenticated admin status may use a same-port loopback alias
// (e.g. an SSH tunnel). Bootstrap and local-only operations stay stricter.
func (s *Server) loopbackSocket(r *http.Request, allowAlias bool) bool {
	// Either configured origin can proxy to loopback and rewrite all headers.
	if s.publicURL != "" || s.callbackURL != "" {
		return false
	}
	lh, lp, e := net.SplitHostPort(s.listen)
	if e != nil || !config.Loopback(lh) {
		return false
	}
	peer, _, e := net.SplitHostPort(r.RemoteAddr)
	if e != nil || !net.ParseIP(peer).IsLoopback() {
		return false
	}
	dst, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	if !ok || dst == nil || !dst.IP.IsLoopback() || strconv.Itoa(dst.Port) != lp {
		return false
	}
	if ip := net.ParseIP(lh); ip != nil && !ip.Equal(dst.IP) {
		return false
	}
	hostname, port, e := net.SplitHostPort(r.Host)
	if e != nil || port != lp || !config.Loopback(hostname) {
		return false
	}
	if !allowAlias && !strings.EqualFold(hostname, "localhost") && !dst.IP.Equal(net.ParseIP(hostname)) {
		return false
	}
	for k := range r.Header {
		k = strings.ToLower(k)
		if k == "forwarded" || strings.HasPrefix(k, "x-forwarded-") || k == "via" || k == "x-real-ip" || k == "client-ip" || k == "true-client-ip" || k == "cf-connecting-ip" {
			return false
		}
	}
	return true
}
func credentialsFor(scope string, a config.Auth) string {
	if scope == access.Admin {
		return a.Admin
	}
	return a.Read
}
func scopeBrowser(p principal, readonly bool) principal {
	if readonly || p.scope == access.ReadOnly {
		return principal{"local-read", access.ReadOnly}
	}
	return p
}
func (s *Server) uiLink(w http.ResponseWriter, r *http.Request, base string) {
	if r.Method != http.MethodPost {
		fail(w, 2, 405, "method", "Use POST.")
		return
	}
	if len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("Sec-Fetch-Site")) != 0 {
		fail(w, 3, 403, "origin", "Use the gateway CLI to issue a login link.")
		return
	}
	if len(r.Header.Values("Authorization")) != 1 {
		fail(w, 3, 401, "authorization_required", "A gateway credential is required.")
		return
	}
	var body map[string]any
	if !decodeBody(w, r, &body) {
		return
	}
	if body == nil || len(body) != 0 {
		webResult(w, nil, invalidArgs())
		return
	}
	s.gate.Lock()
	defer s.gate.Unlock()
	p, ok := s.bearer(r, false)
	if !ok {
		fail(w, 3, 401, "authorization_required", "A gateway credential is required.")
		return
	}
	readonly := s.readOnly || r.Header.Get("X-seenzus-gateway-Read-Only") == "1"
	// Both the requesting principal and intended session scope must be preserved.
	// Uncredentialed local bootstrap grants the machine operator's full scope.
	if p.scope == access.Admin && !readonly && s.localSocket(r) && s.bootstrapAllowed() {
		webResult(w, map[string]any{"url": base + "/"}, nil)
		return
	}
	t := browserTicket{principal: scopeBrowser(p, readonly), origin: base, expires: time.Now().Add(ticketLifetime), credentialScope: p.scope, credentialHash: fingerprint(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))}
	key, e := config.Random()
	if e != nil {
		webResult(w, nil, e)
		return
	}
	s.browsers.mu.Lock()
	if s.browsers.tickets == nil {
		s.browsers.tickets = make(map[string]browserTicket)
	}
	for k, v := range s.browsers.tickets {
		if !v.expires.After(time.Now()) {
			delete(s.browsers.tickets, k)
		}
	}
	if len(s.browsers.tickets) >= 128 {
		s.browsers.mu.Unlock()
		webResult(w, nil, config.NewError(4, "ticket_limit", "Too many pending dashboard links. Try again shortly."))
		return
	}
	s.browsers.tickets[fingerprint(key)] = t
	s.browsers.mu.Unlock()
	webResult(w, map[string]any{"url": base + "/#ticket=" + key, "expires_at": t.expires.UTC()}, nil)
}
func (s *Server) browserEntry(w http.ResponseWriter, r *http.Request, base, path string) {
	if !browserFetch(r, base) || path == "local-bootstrap" && !s.localSocket(r) {
		fail(w, 3, 403, "browser_origin", "Use a direct same-origin gateway page.")
		return
	}
	var body map[string]any
	if !decodeBody(w, r, &body) {
		return
	}
	if body == nil {
		webResult(w, nil, invalidArgs())
		return
	}
	s.gate.Lock()
	defer s.gate.Unlock()
	if path == "local-bootstrap" && !s.bootstrapAllowed() {
		fail(w, 3, 403, "browser_origin", "Use the local owner login.")
		return
	}
	var a config.Auth
	if e := config.ReadPrivate(s.root, "daemon.json", &a); e != nil {
		webResult(w, nil, e)
		return
	}
	p := scopeBrowser(principal{"local-admin", access.Admin}, s.readOnly)
	credentialScope := p.scope
	if path == "ticket-login" {
		raw, ok := body["ticket"].(string)
		if len(body) != 1 || !ok || !ticketShape.MatchString(raw) {
			webResult(w, nil, invalidTicket())
			return
		}
		id := fingerprint(raw)
		s.browsers.mu.Lock()
		t, exists := s.browsers.tickets[id]
		if exists && (t.origin == base || !t.expires.After(time.Now())) {
			delete(s.browsers.tickets, id)
		}
		s.browsers.mu.Unlock()
		if !exists || t.origin != base || !t.expires.After(time.Now()) || !sameToken(t.credentialHash, fingerprint(credentialsFor(t.credentialScope, a))) {
			webResult(w, nil, invalidTicket())
			return
		}
		p = scopeBrowser(t.principal, s.readOnly)
		credentialScope = t.credentialScope
	} else if len(body) != 0 {
		webResult(w, nil, invalidArgs())
		return
	}
	v, e := s.newBrowser(w, r, base, p, credentialScope, fingerprint(credentialsFor(credentialScope, a)), true)
	webResult(w, v, e)
}
func invalidTicket() error {
	return config.NewError(3, "invalid_login", "The login link is invalid or has expired. Request a new link.")
}
