package daemon

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"mime"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const localOwner = "local-owner"

type ownerLimiter struct {
	mu       sync.Mutex
	until    time.Time
	total    int
	attempts map[string]int
}

// Limit both per-peer and aggregate work before calling the password KDF.
// Never use a proxy header to choose the rate-limit bucket.
func (l *ownerLimiter) allow(peer string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !now.Before(l.until) {
		l.until = now.Add(time.Minute)
		l.total = 0
		l.attempts = make(map[string]int)
	}
	if l.total >= 30 || l.attempts[peer] >= 5 {
		return false
	}
	l.attempts[peer]++
	l.total++
	return true
}

func (s *Server) bootstrapAllowed() bool {
	claimed, pending, err := config.OwnerState(s.root)
	if err != nil || claimed || pending {
		return false
	}
	if s.lanOrigin != "" {
		cfg, e := config.Load(s.root)
		return e == nil && !cfg.OwnerSetup
	}
	return true
}

type ownerInput struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Code     string `json:"code"`
	Remember bool   `json:"remember"`
}

func (s *Server) serveOwner(w http.ResponseWriter, r *http.Request, base, path string) {
	if !browserFetch(r, base) || !(onLAN(r) && r.TLS != nil || s.loopbackSocket(r, false)) {
		fail(w, 3, 403, "browser_origin", "Use the direct gateway address.")
		return
	}
	typ, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	var input ownerInput
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if typ != "application/json" || err != nil || !jsontext.Value(raw).IsValid() || jsontext.Value(raw).Kind() != '{' || decoder.Decode(&input) != nil {
		webResult(w, nil, invalidArgs())
		return
	}
	if path == "owner-state" {
		defer s.lockClient(true)()
		cfg, e := config.Load(s.root)
		claimed, pending, stateErr := config.OwnerState(s.root)
		if e != nil || stateErr != nil {
			fail(w, 4, 503, "owner_unavailable", "Check the gateway host.")
			return
		}
		phase := "migration"
		if claimed {
			phase = "login"
		} else if s.readOnly {
			phase = "locked"
		} else if cfg.OwnerSetup {
			phase = "setup"
		}
		// This endpoint is anonymous. Only the gateway display name is public.
		webResult(w, map[string]any{"phase": phase, "name": cfg.DisplayName(), "legacy": !onLAN(r) && !claimed, "pending": pending}, nil)
		return
	}
	setup := path == "owner-setup"
	if setup && s.readOnly {
		webResult(w, nil, forbidden())
		return
	}
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !s.ownerLimiter.allow(peer, time.Now()) {
		fail(w, 3, 429, "owner_limited", "Try again in a minute.")
		return
	}
	defer s.lockClient(false)()
	var a config.Auth
	if config.ReadPrivate(s.root, "daemon.json", &a) != nil || a.Admin == "" {
		fail(w, 4, 503, "owner_unavailable", "Check the gateway host.")
		return
	}
	err = config.AuthenticateOwner(s.root, input.Username, input.Password, input.Code, setup)
	if err != nil {
		if fault, ok := err.(*config.Fault); ok && fault.Code == "owner_denied" {
			fail(w, 3, 401, fault.Code, fault.Message)
		} else {
			webResult(w, nil, err)
		}
		return
	}
	if setup {
		if s.connector != nil {
			s.connector.CloseDiscovery()
		}
		s.browsers.mu.Lock()
		clear(s.browsers.sessions)
		clear(s.browsers.tickets)
		s.browsers.mu.Unlock()
		s.audit.record("web", "owner", "setup", nil)
	}
	p := scopeBrowser(principal{"local-admin", access.Admin}, s.readOnly)
	value, err := s.newBrowser(w, r, base, p, localOwner, fingerprint(a.Admin), input.Remember)
	webResult(w, value, err)
}
