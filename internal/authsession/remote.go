package authsession

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/catalog"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

// A remote session belongs to exactly one running binding and one cloud
// conversation. Only immutable, allowlisted snapshots cross the MQTT boundary.
// A status read never waits behind an engine restart.
type remoteSession struct {
	binding      context.Context
	snapshot     atomic.Pointer[object]
	approved     bool
	submitted    bool
	emptyRoot    string
	inputsMu     sync.Mutex
	inputsClosed bool
	inputs       map[string]struct{}
	homes        []Option
}

func (m *Manager) Changes() <-chan struct{} { return m.remoteChanges }

func (m *Manager) remoteChanged() {
	select {
	case m.remoteChanges <- struct{}{}:
	default:
	}
}

func (s *session) remoteExpired() bool {
	return !time.Now().Before(s.limit)
}

func (m *Manager) remoteFor(binding context.Context, owner string) *session {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed {
		for _, s := range m.sessions {
			if s.remote != nil && s.remote.binding == binding && s.owner == owner && s.ctx.Err() != context.Canceled {
				return s
			}
		}
	}
	return nil
}

func (m *Manager) remoteStart(binding context.Context, owner, domain, lang string) (*session, error) {
	id, err := config.Random()
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.closed || len(m.sessions) >= 128 || binding.Err() != nil {
		m.mu.Unlock()
		return nil, missing()
	}
	count := 0
	for _, s := range m.sessions {
		if s.remote != nil && s.ctx.Err() == nil {
			count++
		}
	}
	if count >= 16 {
		m.mu.Unlock()
		return nil, missing()
	}
	limit := time.Now().Add(m.ttl)
	life, cancel := context.WithDeadline(binding, limit)
	if lang == "" {
		lang = m.DefaultLanguage
	}
	if lang == "" {
		lang = "en"
	}
	s := &session{id: id, owner: owner, ctx: life, cancel: cancel, req: Request{Kind: "integration", Operation: "connect", Domain: domain, Language: lang}, view: View{State: "pending", Stage: "start", Kind: "integration", Domain: domain, Revision: 1}, remote: &remoteSession{binding: binding}}
	s.limit, s.expires = limit, limit
	s.issuer.Commit = func(fn func() error) error {
		if binding.Err() != nil || life.Err() != nil || s.remoteExpired() {
			return missing()
		}
		return fn()
	}
	if life.Err() != nil {
		m.mu.Unlock()
		cancel()
		return nil, missing()
	}
	m.sessions[id] = s
	m.mu.Unlock()
	access.RegisterBindingBarrier(life, s.remote.clearInputs)
	context.AfterFunc(life, func() { m.expireRemote(s) })
	return s, nil
}

// Called after cancellation, outside Connector.stop (which may hold the gate).
func (m *Manager) expireRemote(s *session) {
	s.remote.clearInputs()
	// Notify even when a long-running install holds the daemon gate. Readers
	// derive the receipt from the immutable deadline and last revision.
	keep := s.ctx.Err() == context.DeadlineExceeded && s.remote.binding.Err() == nil
	if keep {
		m.mu.Lock()
		if m.sessions[s.id] == s {
			m.remoteChanged()
		}
		m.mu.Unlock()
	}
	m.backgroundGate.Lock()
	defer m.backgroundGate.Unlock()
	s.mu.Lock()
	s.timerMu.Lock()
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timerMu.Unlock()
	m.expiredView(s)
	m.mu.Lock()
	if keep && m.sessions[s.id] == s {
		v := s.remoteSnapshot(remoteFailure("expired"), s.view.Revision)
		s.remote.snapshot.Store(&v)
	} else {
		s.remote.snapshot.Store(nil)
	}
	m.mu.Unlock()
	m.release(s)
	m.mu.Lock()
	if remaining := time.Until(s.limit.Add(time.Minute)); keep && remaining > 0 && !m.closed && m.sessions[s.id] == s {
		s.timerMu.Lock()
		s.timer = time.AfterFunc(remaining, func() {
			m.mu.Lock()
			delete(m.sessions, s.id)
			m.mu.Unlock()
		})
		s.timerMu.Unlock()
	} else {
		delete(m.sessions, s.id)
	}
	m.mu.Unlock()
}

// Detach before signalling cancellation. The lifetime callback owns flow
// cleanup under backgroundGate, which may still be held by the cancelled job.
func (m *Manager) cancelRemote(s *session, owner string, body object) (object, error) {
	if owner == "" || body["owner"] != owner {
		return nil, invalid()
	}
	id, specified := body["sessionId"]
	if specified {
		if len(body) != 2 || !validID.MatchString(stringAt(body, "sessionId")) {
			return nil, invalid()
		}
	} else if len(body) != 1 {
		return nil, invalid()
	}
	if s == nil || specified && id != s.id {
		return object{"cancelled": false}, nil
	}
	m.mu.Lock()
	if m.sessions[s.id] != s {
		m.mu.Unlock()
		return object{"cancelled": false}, nil
	}
	delete(m.sessions, s.id)
	snap := s.remote.snapshot.Swap(nil)
	active := s.ctx.Err() == nil && !s.remoteExpired()
	if snap != nil {
		kind := mapAt((*snap)["step"])["kind"]
		active = active && kind != "done" && kind != "failed"
	}
	m.mu.Unlock()

	s.cancel()
	s.remote.clearInputs()
	s.timerMu.Lock()
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.timerMu.Unlock()
	m.remoteChanged()
	return object{"cancelled": active}, nil
}

// Only short-lived commands serialize here. Status and cancellation never
// have to wait on a background operation holding the session lock.
func (m *Manager) RemoteAuth(ctx, binding context.Context, action, owner string, body object) (object, error) {
	if action != "status" {
		m.remoteMu.Lock()
		defer m.remoteMu.Unlock()
	}
	if ctx.Err() != nil || binding.Err() != nil {
		return nil, missing()
	}
	s := m.remoteFor(binding, owner)
	if action == "cancel" {
		return m.cancelRemote(s, owner, body)
	}
	if action == "status" {
		if len(body) != 1 {
			return nil, invalid()
		}
		if s == nil {
			return nil, nil
		}
		if v := s.remote.snapshot.Load(); v != nil {
			// The timer can fire while an engine call is still unwinding.
			if !time.Now().Before(s.limit.Add(time.Minute)) {
				return nil, nil
			}
			if s.remoteExpired() && mapAt((*v)["step"])["code"] != "expired" {
				return s.remoteSnapshot(remoteFailure("expired"), (*v)["revision"].(int)+1), nil
			}
			return *v, nil
		}
		return nil, nil
	}
	if action == "start" {
		domain := stringAt(body, "domain")
		if body["owner"] != owner || !domainID.MatchString(domain) {
			return nil, invalid()
		}
		lang := stringAt(body, "language")
		if _, present := body["language"]; present {
			if len(body) != 3 || (lang != "zh-Hans" && lang != "en") {
				return nil, invalid()
			}
		} else if len(body) != 2 {
			return nil, invalid()
		}
		if s != nil && s.remoteExpired() {
			m.mu.Lock()
			delete(m.sessions, s.id)
			m.mu.Unlock()
			s = nil
		}
		if s != nil {
			snap := s.remote.snapshot.Load()
			if snap == nil {
				return nil, missing()
			}
			kind := mapAt((*snap)["step"])["kind"]
			if kind != "done" && kind != "failed" {
				if domain != s.req.Domain {
					return nil, config.NewError(3, "authorization_conflict", "An authorization session is active for another integration.")
				}
				return *snap, nil
			}
			s.cancel()
		}
		var err error
		s, err = m.remoteStart(binding, owner, domain, lang)
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		defer m.release(s)
		if err := availability.Check(m.root, domain); err != nil {
			return m.refuseRemote(s, err), nil
		}
		return m.scheduleRemote(s, Input{Action: "start"}), nil
	}
	if s == nil || len(body) != 5 || (action != "submit" && action != "callback") {
		return nil, invalid()
	}
	if !s.mu.TryLock() {
		return nil, invalid()
	}
	defer m.release(s)
	v := s.remote.snapshot.Load()
	if v == nil || s.ctx.Err() != nil || s.remoteExpired() || body["sessionId"] != s.id || body["revision"] != float64(s.view.Revision) || body["stepId"] != (*v)["stepId"] {
		return nil, invalid()
	}
	data := mapAt(body["data"])
	step := mapAt((*v)["step"])
	if (action == "callback") != (step["kind"] == "oauth") {
		return nil, invalid()
	}
	in, ok := s.remoteInput(step, data)
	if !ok {
		return nil, invalid()
	}
	if action == "callback" {
		if s.window == nil || !s.window.PasteAsync(stringAt(in.Data, "url")) {
			return nil, invalid()
		}
		s.view.Revision++
		return m.remotePublish(s, object{"kind": "waiting"}), nil
	}
	if step["kind"] == "license" && s.view.Stage == "xiaomi_login" {
		// Bind consent to this session's immutable plan. Installation is deferred
		// until the region is chosen and still pins commit and license SHA.
		s.remote.approved = true
		s.view.Revision++
		return m.remotePublish(s, s.remoteStep()), nil
	}
	if step["kind"] == "form" || step["kind"] == "credentials" {
		// A validated synthetic confirmation has no engine input to remember.
		if len(s.view.Fields) != 0 && !s.remote.remember(step, in.Data, s.view.Fields) {
			return nil, invalid()
		}
		s.remote.submitted = true
	}
	s.view.Revision++
	return m.scheduleRemote(s, in), nil
}

// The peer accepts a closed set of failure codes. Use the closest one and let
// the detail name the actual reason.
func (m *Manager) refuseRemote(s *session, reason error) object {
	s.fail("unsupported_step")
	s.view.Revision++
	s.view.State = "failed"
	step := remoteFailure("unsupported_step")
	step["detail"] = reason.Error()
	v := m.remotePublish(s, step)
	m.cleanup(s)
	m.publish(s)
	return v
}

func (m *Manager) scheduleRemote(s *session, in Input) object {
	result := m.remotePublish(s, object{"kind": "waiting"})
	go func() {
		m.backgroundGate.Lock()
		defer m.backgroundGate.Unlock()
		s.mu.Lock()
		defer m.release(s)
		if s.ctx.Err() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(s.ctx, 4*time.Minute)
		defer cancel()
		if in.Action == "submit" {
			ctx = flow.ExpectedSchema(ctx, s.schemaHash)
		}
		if err := m.advance(ctx, s, in); err != nil {
			s.fail(remoteErrorCode(err))
		}
		if ctx.Err() == context.DeadlineExceeded && s.view.Stage != "completed" {
			s.fail("timeout")
		}
		if s.ctx.Err() == nil {
			m.finishStep(ctx, s)
			if s.view.Stage == "progress" {
				go m.followRemote(s)
			}
		}
	}()
	return result
}

func (s *session) remoteSnapshot(step object, revision int) object {
	return object{"sessionId": s.id, "revision": revision, "domain": s.req.Domain, "stepId": "step-" + strconv.Itoa(revision), "step": step}
}

// Reserve 16 KiB of the 64 KiB MQTT budget for the result envelope and topic.
const maxRemoteSnapshot = 48 << 10

func (m *Manager) remotePublish(s *session, step object) object {
	v := s.remoteSnapshot(step, s.view.Revision)
	if raw, err := json.Marshal(v); err != nil || len(raw) > maxRemoteSnapshot {
		s.fail("unsupported_step")
		v = s.remoteSnapshot(remoteFailure("unsupported_step"), s.view.Revision)
	}
	// Serialize publication with detachment so a late worker cannot restore
	// a dismissed card or signal a change for a replacement session.
	m.mu.Lock()
	if m.sessions[s.id] == s && s.ctx.Err() == nil {
		s.remote.snapshot.Store(&v)
		m.remoteChanged()
	}
	m.mu.Unlock()
	return v
}

func (s *session) remoteStep() object {
	v := s.view
	switch v.Stage {
	case "completed":
		return object{"kind": "done"}
	case "xiaomi":
		if s.window != nil {
			select {
			case <-s.window.Delivered():
				return object{"kind": "waiting"}
			default:
			}
			if !s.remote.echoesInput(v.AuthorizationURL) {
				return object{"kind": "oauth", "url": v.AuthorizationURL}
			}
		}
	case "progress":
		return object{"kind": "waiting"}
	case "license", "xiaomi_login":
		if v.License != nil && !s.remote.approved {
			notice := s.local(catalog.LicenseNotice, "安装前请先阅读下方原始上游许可条款。")
			if v.License.Noncommercial {
				notice = s.local(catalog.NoncommercialNotice, "此集成包含非商业或仅限个人使用限制，请先阅读下方原始许可条款。")
				if availability.TrialRequested() && s.req.Domain == availability.TrialDomain {
					notice = catalog.TrialNotice
				}
			}
			text := notice + "\n" + v.License.Text
			if v.License.Text != "" && len(utf16.Encode([]rune(text))) <= 16000 && !s.remote.echoesInput(text) {
				return object{"kind": "license", "text": text}
			}
		} else if v.Stage == "xiaomi_login" {
			return remoteOptions("region", v.Regions)
		}
	case "menu":
		return s.remoteMenu(v)
	case "form":
		if len(v.Fields) == 0 {
			return s.remoteConfirmation()
		}
		if !s.schemaExact || len(v.Fields) > 16 {
			return nil
		}
		if s.xiaomiAuto != nil && len(v.Fields) == 1 && v.Fields[0].Name == "home_infos" {
			return remoteOptions("home_infos", s.remote.homes)
		}
		if len(v.Fields) <= 3 {
			fields := []string{}
			seen := map[string]bool{}
			for _, f := range v.Fields {
				if remoteLimits[f.Name] == 0 || seen[f.Name] || (f.Type != "password" && f.Type != "text") {
					return s.remoteForm()
				}
				seen[f.Name] = true
				fields = append(fields, f.Name)
			}
			return object{"kind": "credentials", "fields": fields}
		}
		return s.remoteForm()
	case "failed":
		return remoteFailure(v.Reason)
	case "expired":
		return remoteFailure("expired")
	}
	return nil
}

// Keep the actual engine schema (and its hash) empty. Only the remote
// protocol needs a field to carry explicit consent.
func (s *session) remoteConfirmation() object {
	v := s.view
	if s.remote == nil || s.remote.emptyRoot == "" || v.Stage != "form" || len(v.Fields) != 0 || v.Error != "" ||
		(v.State != "pending" && v.State != "waiting_user") {
		return nil
	}
	for _, r := range publicEnums {
		if r.emptyConfirmation == "" || s.step != r.emptyConfirmation || s.req.Domain != r.domain ||
			!catalog.MatchesInstalledRelease(s.remote.emptyRoot, r.domain, r.repository, r.commit, r.archive) {
			continue
		}
		field := object{"name": "confirm", "type": "checkbox", "required": true, "secret": false, "label": s.local("Confirm setup", "确认完成接入")}
		return object{"kind": "form", "fields": []object{field}}
	}
	return nil
}

var remoteLimits = map[string]int{"username": 256, "password": 1024, "token": 4096}

func remoteOptions(field string, rows []Option) object {
	if len(rows) == 0 || len(rows) > 256 {
		return nil
	}
	options := make([]object, len(rows))
	for i, o := range rows {
		label := strings.TrimSpace(o.Label)
		if label == "" || len(utf16.Encode([]rune(label))) > 120 {
			return nil
		}
		id := o.Value
		if field == "home_infos" {
			id = "home-" + strconv.Itoa(i)
		}
		options[i] = object{"id": id, "name": label}
	}
	return object{"kind": "select", "field": field, "options": options, "multiple": field == "home_infos"}
}

func (s *session) remoteInput(step, data object) (Input, bool) {
	var in Input
	switch step["kind"] {
	case "menu":
		id := stringAt(data, "next_step_id")
		opts, ok := step["options"].([]object)
		if !ok || len(data) != 1 || len(opts) != len(s.view.MenuOptions) {
			return in, false
		}
		for i, o := range opts {
			if o["id"] == id {
				return Input{Action: "submit", Data: object{"next_step_id": s.view.MenuOptions[i].Value}}, true
			}
		}
	case "form":
		if len(s.view.Fields) == 0 {
			values := mapAt(data["values"])
			if len(data) != 1 || len(values) != 1 || values["confirm"] != true || !reflect.DeepEqual(step, s.remoteConfirmation()) {
				return in, false
			}
			return Input{Action: "submit", Data: object{}}, true
		}
		return s.remoteFormInput(step, data)
	case "license":
		return Input{Action: "confirm"}, len(data) == 1 && data["accepted"] == true
	case "credentials":
		fields := step["fields"].([]string)
		if len(data) != len(fields) {
			return in, false
		}
		for _, k := range fields {
			value := stringAt(data, k)
			if value == "" || len(utf16.Encode([]rune(value))) > remoteLimits[k] {
				return in, false
			}
		}
		return Input{Action: "submit", Data: data}, true
	case "oauth":
		code, state := stringAt(data, "code"), stringAt(data, "state")
		login, err := url.Parse(s.view.AuthorizationURL)
		if len(data) != 2 || err != nil || code == "" || len(code) > 4096 || strings.ContainsAny(code, "\x00\r\n") || subtle.ConstantTimeCompare([]byte(state), []byte(login.Query().Get("state"))) != 1 {
			return in, false
		}
		// Window.PasteAsync accepts a query and uses the pinned loopback endpoint.
		query := url.Values{"code": {code}, "state": {state}}.Encode()
		return Input{Action: "paste", Data: object{"url": query}}, len(query) <= 8192
	case "select":
		if len(data) != 1 {
			return in, false
		}
		if step["field"] == "region" {
			region := stringAt(data, "region")
			return Input{Action: "login", Data: object{"cloud_server": region}}, regionOK(region)
		}
		ids, ok := data["home_infos"].([]any)
		options := step["options"].([]object)
		if !ok || len(ids) == 0 || len(ids) > len(options) {
			return in, false
		}
		allowed := map[string]string{}
		for i, o := range options {
			allowed[stringAt(o, "id")] = s.view.Fields[0].Options[i].Value
		}
		selected := []any{}
		for _, raw := range ids {
			id, _ := raw.(string)
			value, ok := allowed[id]
			if !ok {
				return in, false
			}
			delete(allowed, id)
			selected = append(selected, value)
		}
		return Input{Action: "submit", Data: object{"home_infos": selected}}, true
	}
	return in, false
}

// The engine already waits up to 30 seconds on a submitted form. Beyond
// that budget probe the saved flow only, never resubmit the user's data.
func (m *Manager) followRemote(s *session) {
	for delay := 500 * time.Millisecond; ; delay = min(2*delay, 2*time.Second) {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(delay):
		}
		m.backgroundGate.Lock()
		s.mu.Lock()
		again := false
		if s.ctx.Err() == nil && s.view.Stage == "progress" && s.flowID != "" {
			ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
			err := m.flow(flow.ProgressCheck(ctx), s, nil)
			cancel()
			if s.ctx.Err() == nil {
				if err == nil && s.view.Stage != "progress" {
					m.finishStep(s.ctx, s)
				} else {
					again = true
				}
			}
		}
		m.release(s)
		m.backgroundGate.Unlock()
		if !again {
			return
		}
	}
}
