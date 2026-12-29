// Package authsession mediates human-only, short-lived access to the existing
// gateway commands. Public polling and browser interaction have separate types.
package authsession

import (
	"context"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/adapter/xiaomi"
	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

type Request struct {
	Language    string `json:"language,omitempty"`
	CloudServer string `json:"cloud_server,omitempty"`
	Agent       bool   `json:"-"`
	Kind        string `json:"kind"`
	Operation   string `json:"operation,omitempty"`
	Domain      string `json:"domain,omitempty"`
	EntryID     string `json:"entry_id,omitempty"`
	Repository  string `json:"repository,omitempty"`
	Ref         string `json:"ref,omitempty"`
}
type Input struct {
	Action   string         `json:"action"`
	Revision int            `json:"revision"`
	Data     map[string]any `json:"data,omitempty"`
}
type Summary struct {
	EntryID     string `json:"entry_id,omitempty"`
	DeviceCount *int   `json:"device_count,omitempty"`
}
type Public struct {
	Reason      string    `json:"reason,omitempty"`
	TimedOut    bool      `json:"timed_out,omitempty"`
	Next        string    `json:"next,omitempty"`
	StepID      string    `json:"step_id,omitempty"`
	Revision    int       `json:"revision,omitempty"`
	Title       string    `json:"title,omitempty"`
	Description string    `json:"description,omitempty"`
	Fields      []Field   `json:"fields,omitempty"`
	MenuOptions []Option  `json:"menu_options,omitempty"`
	Error       string    `json:"error,omitempty"`
	Status      string    `json:"status"`
	State       string    `json:"state"`
	SessionID   string    `json:"session_id"`
	AuthURL     string    `json:"auth_url,omitempty"`
	QRText      string    `json:"qr_text,omitempty"`
	ExpiresAt   time.Time `json:"expires_at"`
	Summary     *Summary  `json:"summary,omitempty"`
	// FirstConnection means the pool was known to be empty before this
	// integration. The daemon still checks its device count after discovery.
	FirstConnection bool `json:"-"`
	Suggestion      any  `json:"suggestion,omitempty"`
}
type View struct {
	Reason           string   `json:"reason,omitempty"`
	CallbackMode     string   `json:"callback_mode,omitempty"`
	CallbackReason   string   `json:"callback_reason,omitempty"`
	CallbackReceived bool     `json:"callback_received,omitempty"`
	Title            string   `json:"title,omitempty"`
	Description      string   `json:"description,omitempty"`
	Language         string   `json:"language,omitempty"`
	Regions          []Option `json:"regions,omitempty"`
	CloudServer      string   `json:"cloud_server,omitempty"`
	MenuOptions      []Option `json:"menu_options,omitempty"`
	State            string   `json:"state"`
	Stage            string   `json:"stage"`
	Kind             string   `json:"kind"`
	Domain           string   `json:"domain,omitempty"`
	Revision         int      `json:"revision"`
	Fields           []Field  `json:"fields,omitempty"`
	Options          []string `json:"options,omitempty"`
	AuthorizationURL string   `json:"authorization_url,omitempty"`
	License          *License `json:"license,omitempty"`
	Summary          *Summary `json:"summary,omitempty"`
	Error            string   `json:"error,omitempty"`
}
type Call func(context.Context, string, string, map[string]any) (any, error)
type Manager struct {
	remoteMu         sync.Mutex // serializes remote commands, never held by engine workers
	remoteChanges    chan struct{}
	OnRemoteComplete func()
	Engine           *engine.Client
	orphanOnce       sync.Once
	Translations     func(context.Context, string, string) engine.ConfigText
	DefaultLanguage  string
	mu               sync.Mutex
	sessions         map[string]*session
	root             string
	port             int
	call             Call
	ttl              time.Duration
	closed           bool
	backgroundGate   sync.Locker
	startRelay       func(*xiaomi.Window)
}
type session struct {
	remote                                              *remoteSession
	pendingAbort                                        *flow.Target
	startedFlow                                         bool
	timerMu                                             sync.Mutex
	limit                                               time.Time
	waitMu                                              sync.Mutex
	published                                           Public
	probeExternal                                       bool
	changed                                             chan struct{}
	otherLanguage                                       map[string]string
	formRows                                            []object
	nextTextCheck                                       time.Time
	schemaExact                                         bool
	translations                                        map[string]string
	proposal                                            *agentStep
	schemaHash                                          string
	xiaomiConsent                                       bool
	xiaomiAuto                                          object
	issuer                                              access.PairingAuthority
	cancelPair                                          context.CancelFunc
	mu                                                  sync.Mutex
	id, owner, browser, base, flowID, step, licenseHash string
	req                                                 Request
	view                                                View
	expires                                             time.Time
	ctx                                                 context.Context
	cancel                                              context.CancelFunc
	timer                                               *time.Timer
	window                                              *xiaomi.Window
	before                                              map[string]bool
	oauth                                               bool
	oauthEpoch, checkedReceipt                          uint64
	nextProbe                                           time.Time
}

var domainID = regexp.MustCompile("^[a-z][a-z0-9_]{0,63}$")
var validID = regexp.MustCompile("^[A-Za-z0-9_-]{1,128}$")

func New(root string, enginePort int, call func(context.Context, string, string, map[string]any) (any, error), gate ...sync.Locker) *Manager {
	var lock sync.Locker = &sync.Mutex{}
	if len(gate) > 0 {
		lock = gate[0]
	}
	return &Manager{remoteChanges: make(chan struct{}, 1), root: root, port: enginePort, call: call, ttl: 10 * time.Minute, sessions: map[string]*session{}, backgroundGate: lock, startRelay: func(w *xiaomi.Window) { go w.StartLAN() }}
}
func invalid() error {
	return config.NewError(2, "invalid_authorization", "Invalid authorization action or input.")
}
func missing() error {
	return config.NewError(3, "session_unavailable", "Authorization session is unavailable or has expired.")
}
func safeHTTP(raw string) bool {
	u, e := url.Parse(raw)
	if e != nil || u.User != nil || u.Hostname() == "" || len(raw) > 8192 {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && (config.Loopback(u.Hostname()) || net.ParseIP(u.Hostname()).IsPrivate())
}
func (m *Manager) Create(ctx context.Context, owner, baseURL string, r Request) (Public, error) {
	base, e := url.Parse(baseURL)
	if e != nil || !safeHTTP(baseURL) || base.RawQuery != "" || base.Fragment != "" || (base.Path != "" && base.Path != "/") || owner == "" {
		return Public{}, invalid()
	}
	if r.Kind == "integration" && r.Operation == "reauth" {
		r.Kind = "reauth"
	}
	if r.Language == "" {
		r.Language = m.DefaultLanguage
	}
	if r.Language != "" {
		lang, ok := config.NormalizeLanguage(r.Language)
		if !ok {
			return Public{}, invalid()
		}
		r.Language = lang
	}
	if r.Kind == "integration" {
		if err := availability.Check(m.root, r.Domain); err != nil {
			return Public{}, err
		}
	}
	if r.CloudServer != "" && (r.Domain != "xiaomi_home" || !regionOK(r.CloudServer)) {
		return Public{}, invalid()
	}
	switch r.Kind {
	case "integration":
		if !domainID.MatchString(r.Domain) || (r.Operation != "" && r.Operation != "connect" && r.Operation != "install") || r.EntryID != "" {
			return Public{}, invalid()
		}
	case "reauth":
		if !validID.MatchString(r.EntryID) || (r.Domain != "" && !domainID.MatchString(r.Domain)) || (r.Operation != "" && r.Operation != "reauth") {
			return Public{}, invalid()
		}
	case "connector":
		if r.Domain != "" || r.EntryID != "" || r.Operation != "" && r.Operation != "bind" {
			return Public{}, invalid()
		}
	default:
		return Public{}, invalid()
	}
	if len(r.Repository) > 512 || len(r.Ref) > 128 || r.Kind != "integration" && (r.Repository != "" || r.Ref != "") {
		return Public{}, invalid()
	}
	if r.Repository != "" {
		u, e := url.Parse(r.Repository)
		if e != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return Public{}, invalid()
		}
	}
	id, e := config.Random()
	if e != nil {
		return Public{}, e
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return Public{}, missing()
	}
	if len(m.sessions) >= 128 {
		m.mu.Unlock()
		return Public{}, config.NewError(4, "authorization_busy", "Too many authorization sessions. Try later.")
	}
	if r.Kind == "reauth" {
		for _, existing := range m.sessions {
			if existing.req.Kind == "reauth" && existing.req.EntryID == r.EntryID {
				existing.waitMu.Lock()
				active := existing.published.State == "pending" || existing.published.State == "waiting_user"
				existing.waitMu.Unlock()
				if active {
					m.mu.Unlock()
					return Public{}, config.NewError(3, "reauth_busy", "An authorization session already holds this entry.")
				}
			}
		}
	}
	life, cancel := context.WithCancel(context.Background())
	now := time.Now()
	expires := now.Add(m.ttl)
	s := &session{id: id, owner: owner, base: strings.TrimSuffix(baseURL, "/"), req: r, limit: now.Add(30 * time.Minute), expires: expires, ctx: life, cancel: cancel, view: View{State: "pending", Stage: "start", Kind: r.Kind, Domain: r.Domain, Revision: 1}}
	s.issuer = access.PairingIssuer(ctx)
	if r.Kind == "connector" {
		// Keep the final status readable after cancelling the connector authorization.
		s.issuer.Window, s.cancelPair = context.WithCancel(life)
		s.view.Stage = "connector"
	}
	s.mu.Lock()
	defer m.release(s)
	m.sessions[id] = s
	s.arm(m, expires)
	m.publish(s)
	m.mu.Unlock()
	if r.Kind != "connector" && (r.Agent || m.DefaultLanguage != "" && r.Domain == "xiaomi_home") {
		op, done := context.WithCancel(ctx)
		stop := context.AfterFunc(s.ctx, done)
		err := m.advance(op, s, Input{Action: "start"})
		stop()
		done()
		if err != nil {
			s.failed()
		}
		return s.public(m.finishStep(ctx, s)), nil
	}
	return s.public(s.view), nil
}
func (s *session) public(v View) Public {
	p := Public{Reason: v.Reason, Status: v.State, State: v.State, SessionID: s.id, ExpiresAt: s.expires, Summary: v.Summary}
	p.FirstConnection = s.before != nil && len(s.before) == 0 && v.Stage == "completed" && s.req.Kind == "integration" && v.Summary != nil && v.Summary.EntryID != ""
	if s.proposal != nil && s.req.Agent && v.State == "waiting_user" {
		p.Status = "input_required"
		p.StepID = s.step
		p.Revision = v.Revision
		p.Title = v.Title
		p.Description = v.Description
		p.Fields = s.proposal.fields
		p.MenuOptions = s.proposal.menu
		p.Error = v.Error
		return p
	}
	if p.State == "pending" || p.State == "waiting_user" {
		p.Status = "action_required"
		p.AuthURL = s.base + "/auth/" + s.id
		p.QRText = p.AuthURL
	}
	return p
}

// HasSession prevents a fresh setup prompt while the same principal can
// resume an authorization. Never return another caller's session identifiers.
func (m *Manager) HasSession(owner string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if s.owner == owner && s.remote == nil && s.ctx.Err() == nil {
			return true
		}
	}
	return false
}

func (m *Manager) find(id string) (*session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if m.closed || s == nil || s.remote != nil {
		return nil, missing()
	}
	return s, nil
}
func (m *Manager) Status(owner, id string) (Public, error) {
	return m.status(context.Background(), owner, id, false)
}

// Poll is called by an already authenticated client under the daemon gate.
func (m *Manager) Poll(ctx context.Context, owner, id string) (Public, error) {
	return m.status(ctx, owner, id, true)
}
func (m *Manager) status(ctx context.Context, owner, id string, probe bool) (Public, error) {
	s, e := m.find(id)
	if e != nil {
		return Public{}, e
	}
	s.mu.Lock()
	defer m.release(s)
	if s.owner != owner {
		return Public{}, missing()
	}
	if s.ctx.Err() != nil {
		m.expiredView(s)
	} else if probe {
		m.probeOAuth(ctx, s)
		m.refreshText(ctx, s, false)
	}
	return s.public(m.currentView(ctx, s)), nil
}
func (s *session) claim(browser string) error {
	if s.ctx.Err() != nil || browser == "" || s.browser != "" && s.browser != browser {
		return missing()
	}
	s.browser = browser
	return nil
}
func (m *Manager) View(browser, id string) (View, error) {
	s, e := m.find(id)
	if e != nil {
		return View{}, e
	}
	s.mu.Lock()
	defer m.release(s)
	if s.ctx.Err() != nil {
		if browser == "" || s.browser != browser {
			return View{}, missing()
		}
		m.expiredView(s)
		return s.view, nil
	}
	if e = s.claim(browser); e != nil {
		return View{}, e
	}
	m.refreshText(s.ctx, s, false)
	return m.browserView(s.ctx, s), nil
}
func (m *Manager) Submit(ctx context.Context, browser, id string, in Input) (View, error) {
	s, e := m.find(id)
	if e != nil {
		return View{}, e
	}
	s.mu.Lock()
	defer m.release(s)
	if e = s.claim(browser); e != nil {
		return View{}, e
	}
	if in.Revision != s.view.Revision {
		return View{}, config.NewError(3, "stale_revision", "Reload the current authorization step.")
	}
	if s.proposal != nil && s.req.Agent {
		return View{}, invalid()
	}
	v, e := m.submitLocked(ctx, s, in)
	if e == nil && s.proposal != nil && s.req.Agent && v.State == "waiting_user" {
		return s.page("agent_handoff"), nil
	}
	return v, e
}
func (m *Manager) submitLocked(ctx context.Context, s *session, in Input) (View, error) {
	if !s.authorized() {
		return View{}, missing()
	}
	if s.view.State == "completed" || s.view.State == "failed" {
		return m.currentView(ctx, s), nil
	}
	op, done := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, done)
	defer stop()
	defer done()
	if in.Action == "cancel" {
		s.view = View{State: "failed", Stage: "failed", Kind: s.req.Kind, Domain: s.req.Domain, Revision: s.view.Revision + 1, Error: "cancelled", Reason: "oauth_aborted"}
		m.cleanup(s)
		m.publish(s)
		return s.view, nil
	}
	if in.Action == "refresh" && len(in.Data) == 0 && s.view.Stage == "xiaomi" {
		m.probeOAuth(op, s)
		return m.browserView(op, s), nil
	}
	previous := s.view
	e := m.advance(op, s, in)
	if s.ctx.Err() != nil {
		return View{}, missing()
	}
	if e != nil {
		return View{}, e
	}
	// Polling an unchanged pairing page must not invalidate a concurrent exchange.
	if in.Action == "refresh" && previous.Stage == "pairing" && s.view.Stage == "pairing" && previous.AuthorizationURL == s.view.AuthorizationURL {
		return s.view, nil
	}
	return m.finishStep(op, s), nil
}
func (m *Manager) finishStep(ctx context.Context, s *session) View {
	s.view.Revision++
	if s.remote != nil {
		step := s.remoteStep()
		if step == nil {
			s.fail("unsupported_step")
			step = remoteFailure("unsupported_step")
		}
		m.remotePublish(s, step)
		if s.view.Stage == "completed" && m.OnRemoteComplete != nil {
			m.OnRemoteComplete()
		}
	}
	if s.view.Stage == "completed" || s.view.Stage == "failed" {
		s.view.State = s.view.Stage
		m.cleanup(s)
	} else {
		s.view.State = "waiting_user"
	}
	// One immutable snapshot for the submitter and all waiters. Keep s.view
	// free of cached device counts so subsequent reads can reconcile discovery.
	v := m.currentView(ctx, s)
	m.publishView(s, v)
	return v
}
func (m *Manager) cleanup(s *session) {
	if s.startedFlow && s.view.Stage != "completed" {
		action := "connect"
		if s.req.Kind == "reauth" {
			action = "reauth"
		}
		s.pendingAbort = &flow.Target{Action: action, Domain: s.req.Domain, EntryID: s.req.EntryID, RequestID: s.id, FlowID: s.flowID}
	}
	s.startedFlow = false
	s.oauth = false
	if s.window != nil {
		s.window.Close()
		s.window = nil
	}
	// For engine sessions flow.Abort owns prompt removal, after DELETE
	// succeeds or confirms the upstream flow no longer exists.
	if m.Engine == nil && validID.MatchString(s.flowID) {
		for _, prefix := range []string{"flow-auth-", "flow-form-"} {
			_ = os.Remove(filepath.Join(m.root, "private", prefix+s.flowID+".json"))
		}
	}
	if s.req.Kind == "connector" {
		if s.cancelPair != nil {
			s.cancelPair()
		}
		_ = os.Remove(filepath.Join(m.root, "private", "seenzus-pairing-"+s.id+".json"))
	}
	if s.view.Stage != "completed" || s.view.Summary == nil || s.view.Summary.EntryID == "" {
		s.before = nil
	}
	s.proposal = nil
	if s.remote != nil {
		s.remote.homes = nil
		s.remote.clearInputs()
	}
	s.xiaomiAuto = nil
	s.translations = nil
	s.otherLanguage = nil
	s.formRows = nil
	s.flowID = ""
	s.step = ""
	s.licenseHash = ""
}

// arm is called with s.mu held. A replaced callback cannot cancel a renewed
// session. Cancellation itself does not need the daemon gate or session lock.
func (s *session) arm(m *Manager, deadline time.Time) bool {
	s.timerMu.Lock()
	defer s.timerMu.Unlock()
	if s.ctx.Err() != nil {
		return false
	}
	if s.timer != nil {
		s.timer.Stop()
	}
	s.expires = deadline
	s.timer = time.AfterFunc(time.Until(deadline), func() {
		s.timerMu.Lock()
		if s.expires != deadline || s.ctx.Err() != nil {
			s.timerMu.Unlock()
			return
		}
		s.cancel()
		s.timerMu.Unlock()
		m.expire(s)
	})
	return true
}
func (m *Manager) expire(s *session) {
	s.cancel()
	m.backgroundGate.Lock()
	defer m.backgroundGate.Unlock()
	s.mu.Lock()
	m.expiredView(s)
	m.release(s)
	m.mu.Lock()
	if !m.closed {
		s.timerMu.Lock()
		s.timer = time.AfterFunc(m.ttl, func() { m.mu.Lock(); delete(m.sessions, s.id); m.mu.Unlock() })
		s.timerMu.Unlock()
	}
	m.mu.Unlock()
}
func (m *Manager) expiredView(s *session) {
	if s.view.State == "expired" {
		return
	}
	s.view = View{State: "expired", Stage: "expired", Kind: s.req.Kind, Revision: s.view.Revision + 1}
	m.cleanup(s)
	m.publish(s)
}

func (m *Manager) CleanupOrphans(ctx context.Context) {
	if m.Engine != nil {
		m.orphanOnce.Do(func() { _ = flow.CleanupOrphans(ctx, m.Engine) })
	}
}

// Never call the engine with session or manager locks held.
func (m *Manager) release(s *session) {
	target := s.pendingAbort
	s.pendingAbort = nil
	s.mu.Unlock()
	if target != nil && m.Engine != nil {
		_ = flow.Abort(context.Background(), m.Engine, *target)
	}
}

func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	sessions := m.sessions
	m.sessions = map[string]*session{}
	m.mu.Unlock()
	for _, s := range sessions {
		s.timerMu.Lock()
		if s.timer != nil {
			s.timer.Stop()
		}
		s.cancel()
		s.timerMu.Unlock()
	}
	var targets []flow.Target
	for _, s := range sessions {
		s.mu.Lock()
		m.expiredView(s)
		if s.pendingAbort != nil {
			targets = append(targets, *s.pendingAbort)
			s.pendingAbort = nil
		}
		s.mu.Unlock()
	}
	if m.Engine != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		for _, target := range targets {
			if ctx.Err() != nil {
				break
			}
			_ = flow.Abort(ctx, m.Engine, target)
		}
	}
}
