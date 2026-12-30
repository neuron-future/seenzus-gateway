package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/authsession"
	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/connector/seenzus"
	"github.com/neuron-future/seenzus-gateway/internal/control"
	"github.com/neuron-future/seenzus-gateway/internal/mcp"
)

// Unknown operations (including auth start/submit) stay exclusive. Update
// checks share the updater's own flight but still require write permission.
func readCommand(group, action string) bool {
	cmd, ok := control.Lookup(group, action)
	return ok && (!cmd.Writes || group == "update" && action == "check")
}

func (s *Server) lockClient(read bool) func() {
	if read {
		s.gate.RLock()
		return s.gate.RUnlock
	}
	s.gate.Lock()
	return s.gate.Unlock
}

func (s *Server) serveClients(w http.ResponseWriter, r *http.Request) {
	documentHeaders(w)
	if strings.HasPrefix(r.URL.Path, "/auth/") || r.URL.Path == "/" {
		if dest := r.Header.Get("Sec-Fetch-Dest"); dest == "iframe" || dest == "frame" {
			fail(w, 3, 403, "frame", "Open the gateway in its own browser tab.")
			return
		}
	}
	base, ok := s.requestBase(r)
	if !ok {
		fail(w, 3, 403, "host", "Unrecognized gateway address.")
		return
	}
	if r.URL.RawQuery != "" && !(r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/auth/")) {
		fail(w, 2, 400, "query", "Use the request body.")
		return
	}
	if domain, icon := strings.CutPrefix(r.URL.Path, "/api/web/icon/"); icon {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			fail(w, 2, 405, "method", "Use GET.")
			return
		}
		// Same-origin fetches for images can omit Origin on GET; the proof is
		// origin-bound and can only be attached by an authenticated client.
		site := r.Header.Get("Sec-Fetch-Site")
		if !originOK(r, base, false) || site != "" && site != "same-origin" || r.Header.Get("X-seenzus-gateway-Web") != "1" {
			fail(w, 3, 403, "origin", "Use the gateway origin.")
			return
		}
		if _, _, ok := s.browser(r, base); !ok {
			fail(w, 3, 401, "login_required", "Sign in to this gateway.")
			return
		}
		if availability.LogoHidden(s.root, domain) {
			http.NotFound(w, r) // the page shows a letter instead
			return
		}
		s.icons.Serve(w, r, domain)
		return
	}
	if !originOK(r, base, strings.HasPrefix(r.URL.Path, "/api/web/")) {
		fail(w, 3, 403, "origin", "Use the gateway origin.")
		return
	}
	switch {
	case r.URL.Path == "/lan-trust" || r.URL.Path == "/lan-trust/ca.crt":
		s.serveLANTrust(w, r)
	case r.URL.Path == "/api/v1/health":
		// Startup and reconnect probes must not wait for the engine under gate.
		if r.Method != http.MethodGet {
			fail(w, 2, 405, "method", "Use GET.")
			return
		}
		ready := s.startupReady.Load()
		result := map[string]any{"version": config.BuildVersion, "ready": ready}
		if s.updates != nil {
			if s.updates.Status()["state"] == "rolled_back" {
				result["rolled_back"] = true
			}
			if ready && !s.readOnly {
				s.updates.Healthy()
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	case r.URL.Path == "/v1/ui":
		s.uiLink(w, r, base)
	case r.URL.Path == "/mcp":
		s.serveMCP(w, r, base)
	case r.URL.Path == "/v1/auth/wait" || r.URL.Path == "/v1/auth/start" || r.URL.Path == "/v1/auth/status" || r.URL.Path == "/v1/auth/submit":
		if r.Method != "POST" {
			fail(w, 2, 405, "method", "Use POST.")
			return
		}
		if _, ok := s.bearer(r, false); !ok {
			fail(w, 3, 401, "authorization_required", "A gateway credential is required.")
			return
		}
		var args map[string]any
		if !decodeBody(w, r, &args) {
			return
		}
		if r.URL.Path == "/v1/auth/wait" {
			value, err := s.waitAuth(r.Context(), r, false, args)
			webResult(w, value, err)
			return
		}
		defer s.lockClient(r.URL.Path == "/v1/auth/status")()
		p, ok := s.bearer(r, false)
		if !ok {
			fail(w, 3, 401, "authorization_required", "A gateway credential is required.")
			return
		}
		if r.Header.Get("X-seenzus-gateway-Read-Only") == "1" {
			p.scope = access.ReadOnly
		}
		value, e := s.clientCall(r.Context(), p, base, "cli", "auth", strings.TrimPrefix(r.URL.Path, "/v1/auth/"), args)
		webResult(w, value, e)
	case strings.HasPrefix(r.URL.Path, "/api/web/"):
		s.serveWeb(w, r, base)
	default:
		s.site.ServeHTTP(w, r)
	}
}
func (s *Server) serveMCP(w http.ResponseWriter, r *http.Request, base string) {
	p, ok := s.bearer(r, true)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="seenzus-gateway MCP"`)
		fail(w, 3, 401, "authorization_required", "A valid MCP credential is required.")
		return
	}
	// An explicit remote selection may itself use a loopback tunnel.
	local := s.loopbackSocket(r, false) && r.Header.Get("X-Seenzus-Gateway-Remote-Target") != "1"
	ro := !local || s.scope(p) != access.Admin || r.Header.Get("X-seenzus-gateway-Read-Only") == "1"
	// Only the gateway operator may opt into removal. Agent credentials keep
	// their issued scope regardless of transport flags or headers.
	destructive := p.id == "local-admin" && !ro &&
		(s.allowDestructive || r.Header.Get("X-seenzus-gateway-Allow-Destructive") == "1")
	mcp.Handler(mcp.Access{ReadOnly: ro, AllowDestructive: destructive}, func(ctx context.Context, group, action string, args map[string]any) (any, error) {
		if group == "connector" && action == "bind" && args["operation"] == "wait" {
			s.gate.RLock()
			current, ok := s.bearer(r, true)
			conn := s.connector
			if !ok || current != p || ro || s.scope(current) != access.Admin || conn == nil {
				s.gate.RUnlock()
				return nil, forbidden()
			}
			ctx = s.pairingContext(ctx, current, "mcp", base)
			s.gate.RUnlock()
			result, err := conn.Do(ctx, action, args)
			s.gate.RLock()
			defer s.gate.RUnlock()
			current, ok = s.bearer(r, true)
			if !ok || current != p || s.connector != conn || s.scope(current) != access.Admin {
				return nil, forbidden()
			}
			return result, err
		}
		if group == "auth" && action == "wait" {
			return s.waitAuth(ctx, r, true, args)
		}
		defer s.lockClient(readCommand(group, action))()
		current, ok := s.bearer(r, true)
		if !ok || current != p {
			return nil, forbidden()
		}
		if ro {
			current.scope = access.ReadOnly
		}
		timeout, cancel := context.WithTimeout(ctx, 8*time.Minute)
		defer cancel()
		value, err := s.clientCall(timeout, current, base, "mcp", group, action, args)
		if err == nil && group == "gateway" && action == "status" {
			status := value.(map[string]any)
			status["target_mode"] = "remote"
			if ro {
				switch {
				case !local:
					status["read_only_reason"] = "nonlocal"
				case s.readOnly:
					status["read_only_reason"] = "daemon"
				case r.Header.Get("X-seenzus-gateway-Read-Only") == "1":
					status["read_only_reason"] = "client"
				default:
					status["read_only_reason"] = "credential"
				}
			}
			if local {
				status["target_mode"] = "local"
			}
		}
		return value, err
	}).ServeHTTP(w, r)
}

// Waiting never monopolizes the gate needed by the browser. Revalidate the
// credential and manager generation before disclosing the resulting step.
func (s *Server) waitAuth(ctx context.Context, r *http.Request, external bool, args map[string]any) (any, error) {
	p, ok := s.bearer(r, external)
	m := s.waiter.Load()
	if !ok || s.scope(p) != access.Admin || r.Header.Get("X-seenzus-gateway-Read-Only") == "1" || m == nil {
		return nil, forbidden()
	}
	id, _ := args["session_id"].(string)
	seconds := 25
	if raw, exists := args["timeout_seconds"]; exists {
		n, ok := raw.(float64)
		if !ok || n < 1 || n > 45 || n != float64(int(n)) {
			return nil, invalidArgs()
		}
		seconds = int(n)
	} else if len(args) != 1 {
		return nil, invalidArgs()
	}
	if id == "" || len(args) > 2 {
		return nil, invalidArgs()
	}
	result, err := m.Wait(ctx, p.id, id, time.Duration(seconds)*time.Second)
	current, ok := s.bearer(r, external)
	if !ok || current != p || m != s.waiter.Load() {
		return nil, forbidden()
	}
	if result.FirstConnection {
		defer s.lockClient(true)()
		result = s.suggestSeenzus(ctx, result)
	}
	return result, err
}

type webRequest struct {
	Token     string            `json:"token"`
	Group     string            `json:"group"`
	Action    string            `json:"action"`
	Args      map[string]any    `json:"args"`
	Name      string            `json:"name"`
	ID        string            `json:"id"`
	Scope     string            `json:"scope"`
	Expires   *time.Time        `json:"expires_at"`
	SessionID string            `json:"session_id"`
	Code      string            `json:"code"`
	State     string            `json:"state"`
	Input     authsession.Input `json:"input"`
}

func (s *Server) serveWeb(w http.ResponseWriter, r *http.Request, base string) {
	if r.Method != "POST" {
		fail(w, 2, 405, "method", "Use POST.")
		return
	}
	if !oneHeader(r, "X-seenzus-gateway-Web", "1") {
		fail(w, 3, 403, "csrf", "The browser request header is required.")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/web/")
	if path == "owner-state" || path == "owner-setup" || path == "owner-login" {
		s.serveOwner(w, r, base, path)
		return
	}
	if path == "local-bootstrap" || path == "ticket-login" {
		s.browserEntry(w, r, base, path)
		return
	}
	if path != "login" {
		if _, _, ok := s.browser(r, base); !ok {
			fail(w, 3, 401, "login_required", "Sign in to this gateway.")
			return
		}
	}
	var raw map[string]any
	if !decodeBody(w, r, &raw) {
		return
	}
	if raw == nil {
		webResult(w, nil, invalidArgs())
		return
	}
	var req webRequest
	b, err := json.Marshal(raw)
	if err != nil || json.Unmarshal(b, &req) != nil {
		webResult(w, nil, invalidArgs())
		return
	}
	// View claims a browser under the individual session mutex. Keep the
	// shared gate through serialization so restore/Close cannot replace it.
	read := path == "me" || path == "session" && req.Action == "view" ||
		path == "tokens" && req.Action == "list" || path == "command" && readCommand(req.Group, req.Action)
	defer s.lockClient(read)()
	if path == "login" {
		v, e := s.login(w, r, base, req.Token)
		webResult(w, v, e)
		return
	}
	session, browser, ok := s.browser(r, base)
	if !ok {
		fail(w, 3, 401, "login_required", "Sign in to this gateway.")
		return
	}
	p := session.principal
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Minute)
	defer cancel()
	var value any
	switch path {
	case "me":
		value = map[string]string{"scope": s.scope(p)}
	case "logout":
		s.browsers.mu.Lock()
		delete(s.browsers.sessions, browser)
		s.browsers.mu.Unlock()
		http.SetCookie(w, &http.Cookie{Name: s.cookieName(base), Value: "", Path: "/api/web/", MaxAge: -1, HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteStrictMode})
		value = true
	case "tokens":
		if s.scope(p) != access.Admin {
			err = forbidden()
			break
		}
		switch req.Action {
		case "list":
			value, err = s.agents.List()
		case "issue":
			var t access.Token
			var secret string
			t, secret, err = s.agents.Issue(req.Name, req.Scope, req.Expires)
			if err == nil {
				value = struct {
					access.Token
					Secret string `json:"token"`
				}{t, secret}
			}
			s.audit.record("web", "token", "issue", err)
		case "revoke":
			err = s.agents.Revoke(req.ID)
			value = err == nil
			s.audit.record("web", "token", "revoke", err)
		default:
			err = invalidArgs()
		}
	case "session":
		if s.scope(p) != access.Admin {
			err = forbidden()
			break
		}
		switch req.Action {
		case "start":
			delete(raw, "action")
			value, err = s.clientCall(ctx, p, base, "web", "auth", "start", raw)
		case "view":
			value, err = s.sessions.View(browser, req.SessionID)
		case "pairing_callback":
			value, err = s.sessions.PairingCallback(ctx, base, req.SessionID, req.Code, req.State)
			s.audit.record("web", "auth", "pairing_callback", err)
		case "submit":
			value, err = s.sessions.Submit(ctx, browser, req.SessionID, req.Input)
			s.audit.record("web", "auth", "submit", err)
		default:
			err = invalidArgs()
		}
	case "command":
		if req.Group == "device" && req.Action == "call" && (len(raw) != 3 || raw["group"] != "device" || raw["action"] != "call" || raw["args"] == nil) {
			err = invalidArgs()
			break
		}
		if (req.Group == "update" || req.Group == "connector" || req.Group == "gateway") && r.Header.Get("X-seenzus-gateway-Read-Only") == "1" {
			p.scope = access.ReadOnly
		}
		localAdmin := s.scope(p) == access.Admin && s.loopbackSocket(r, false)
		if req.Group == "connector" && req.Action == "bind" && req.Args["mode"] != nil {
			owner := session.credentialScope == localOwner
			if s.scope(p) == access.Admin && (localAdmin || owner && onLAN(r)) && (owner || s.bootstrapAllowed()) {
				ctx = context.WithValue(ctx, discoveryApproval{}, owner)
			} else if req.Args["operation"] == "discover" {
				err = forbidden()
				break
			}
		}
		if req.Group == "connector" && req.Action == "dismiss" {
			if !localAdmin {
				err = forbidden()
				break
			}
			if len(req.Args) != 0 {
				err = invalidArgs()
				break
			}
		}
		directBind := req.Group == "connector" && req.Action == "bind" && req.Args["operation"] != "wait" && (req.Args["mode"] == "lan" || req.Args["mode"] == "relay")
		if !directBind && !webCommand(req.Group, req.Action) {
			err = invalidArgs()
			break
		}
		if req.Args == nil {
			req.Args = map[string]any{}
		}
		if (req.Group == "gateway" || req.Group == "connector") && req.Action == "status" &&
			s.scope(p) == access.Admin && s.loopbackSocket(r, true) {
			ctx = seenzus.WithLocalBindingID(ctx)
		}
		value, err = s.clientCall(ctx, p, base, "web", req.Group, req.Action, req.Args)
		if err == nil && localAdmin && req.Group == "gateway" && req.Action == "status" {
			result, _ := value.(map[string]any)
			if connector, ok := result["connector"].(map[string]any); ok {
				connector["can_dismiss"] = connector["bound"] == false && connector["pairing_pending"] == false &&
					connector["pending_commit"] == false && connector["pending_cleanup"] == false
			}
		}
	default:
		fail(w, 2, 404, "route", "Unknown web operation.")
		return
	}
	res, exit := control.Result(value, err)
	if (control.Command{Group: req.Group, Action: req.Action}).DeviceWrite(req.Args) {
		res.ProtectDeviceWrite(exit)
	}
	writeWebResult(w, res, exit)
}
func webCommand(group, action string) bool {
	switch group {
	case "update":
		return action == "status" || action == "check" || action == "apply" || action == "dismiss" || action == "config" || action == "rollback"
	case "gateway":
		return action == "status"
	case "device":
		return action == "list" || action == "get" || action == "history" || action == "call"
	case "integration":
		return action == "list" || action == "remove" || action == "search"
	case "service":
		return action == "list" || action == "enable" || action == "disable" || action == "logs"
	case "connector":
		return action == "status" || action == "unbind" || action == "dismiss"
	case "backup":
		return action == "list" || action == "create" || action == "restore"
	}
	return false
}
