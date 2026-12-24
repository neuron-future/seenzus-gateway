package authsession

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/neuron-future/seenzus-gateway/internal/access"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/adapter/xiaomi"
	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/catalog"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

type License struct {
	ArchiveSHA256 string `json:"archive_sha256,omitempty"`
	SHA           string `json:"license_sha256,omitempty"`
	Repository    string `json:"repository"`
	Commit        string `json:"commit"`
	License       string `json:"license"`
	URL           string `json:"license_url"`
	Text          string `json:"license_text"`
	Notice        string `json:"noncommercial_notice,omitempty"`
	Noncommercial bool   `json:"-"`
}
type object = map[string]any

func decode(v, out any) bool {
	b, e := json.Marshal(v)
	return e == nil && json.Unmarshal(b, out) == nil
}
func stringAt(o object, k string) string { v, _ := o[k].(string); return v }
func mapAt(v any) object                 { o, _ := v.(map[string]any); return o }
func (s *session) page(stage string) View {
	return View{Language: s.req.Language, State: s.view.State, Kind: s.req.Kind, Domain: s.req.Domain, Stage: stage, Revision: s.view.Revision}
}
func (s *session) failed() { s.fail("upstream_error") }
func (s *session) fail(reason string) {
	v := s.page("failed")
	v.Error = "authorization_failed"
	if s.remote != nil {
		v.Reason = remoteCode(reason, "internal_error")
		s.view = v
		return
	}
	switch reason {
	case "already_in_progress", "already_configured", "oauth_aborted", "install_failed", "engine_unavailable", "flow_aborted":
		v.Reason = reason
	default:
		v.Reason = "upstream_error"
	}
	s.view = v
}
func (m *Manager) advance(ctx context.Context, s *session, in Input) error {
	if m.call == nil {
		return invalid()
	}
	if s.req.Kind == "connector" {
		return m.connector(ctx, s, in)
	}
	switch s.view.Stage {
	case "xiaomi_login":
		return m.xiaomiLogin(ctx, s, in)
	case "start":
		if in.Action != "start" || len(in.Data) != 0 {
			return invalid()
		}
		s.before = m.ids(ctx, "")
		if s.req.Kind == "reauth" {
			value, e := m.call(ctx, "integration", "list", object{})
			var entries []object
			if e != nil || !decode(value, &entries) {
				s.fail("engine_unavailable")
				return nil
			}
			found := false
			for _, entry := range entries {
				if stringAt(entry, "entry_id") == s.req.EntryID {
					domain := stringAt(entry, "domain")
					if !domainID.MatchString(domain) || s.req.Domain != "" && s.req.Domain != domain {
						s.failed()
						return nil
					}
					s.req.Domain = domain
					found = true
					break
				}
			}
			if !found {
				s.failed()
				return nil
			}
		} else if s.req.Operation == "install" || s.req.Repository != "" {
			return m.install(ctx, s, false)
		} else {
			value, e := m.call(ctx, "integration", "search", object{"query": s.req.Domain, "limit": 1})
			var fault *config.Fault
			if errors.As(e, &fault) && fault.Code == availability.Code {
				// Create already refused the withheld domains. This is another
				// component of that vendor which the operator installed.
				value, e = []object{}, nil
			}
			var items []object
			if e != nil || !decode(value, &items) {
				s.fail("engine_unavailable")
				return nil
			}
			if s.remote != nil && (len(items) == 0 || stringAt(items[0], "domain") != s.req.Domain) {
				s.failed()
				return nil
			}
			if len(items) > 0 && stringAt(items[0], "domain") == s.req.Domain && stringAt(items[0], "source") == "community" {
				pending, e := catalog.ActivationPending(m.root, s.req.Domain)
				if errors.Is(e, os.ErrNotExist) || pending {
					return m.install(ctx, s, false)
				}
				if e != nil {
					s.failed()
					return nil
				}
			}
		}
		if m.foldXiaomi(s) {
			m.loginCard(s, nil)
			return nil
		}
		return m.flow(ctx, s, nil)
	case "license":
		if in.Action == "confirm" && len(in.Data) == 0 {
			return m.install(ctx, s, true)
		}
	case "form":
		if in.Action == "submit" && allowedFields(s.view.Fields, in.Data) {
			// Recheck activation under the background gate after queueing.
			if s.remote != nil && len(s.view.Fields) == 0 {
				if s.remoteConfirmation() == nil {
					return invalid()
				}
				ctx = flow.ExpectedConfirmation(ctx, s.schemaHash)
			}
			data := in.Data
			if data == nil {
				data = object{}
			}
			if s.xiaomiAuto != nil {
				for k, v := range s.xiaomiAuto {
					data[k] = v
				}
				ctx = flow.ExpectedSchema(ctx, s.schemaHash)
			}
			return m.flow(ctx, s, data)
		}
	case "menu":
		if in.Action == "submit" && len(in.Data) == 1 && slices.Contains(s.view.Options, stringAt(in.Data, "next_step_id")) {
			return m.flow(ctx, s, in.Data)
		}
	case "oauth", "progress", "xiaomi":
		if in.Action == "refresh" && len(in.Data) == 0 {
			return m.flow(ctx, s, nil)
		}
		if in.Action == "paste" && len(in.Data) == 1 && s.window != nil && s.view.Stage == "xiaomi" {
			if s.window.Paste(ctx, stringAt(in.Data, "url")) != nil {
				return invalid()
			}
			return nil // afterRelay observes delivery and advances the same OAuth epoch.
		}
	}
	return invalid()
}
func (m *Manager) ids(ctx context.Context, entry string) map[string]bool {
	a := object{"fields": "id"}
	if entry != "" {
		a["integration"] = entry
	}
	raw, e := m.call(ctx, "device", "list", a)
	if e != nil {
		return nil
	}
	// Pool.Do returns an ID projection. Avoid re-encoding the entire inventory
	// through JSON every time a client polls a completed session.
	out := make(map[string]bool)
	add := func(row object) bool {
		id := stringAt(row, "id")
		if id == "" {
			return false
		}
		out[id] = true
		return true
	}
	switch rows := raw.(type) {
	case []any:
		for _, r := range rows {
			if !add(mapAt(r)) {
				return nil
			}
		}
	case []object:
		for _, r := range rows {
			if !add(r) {
				return nil
			}
		}
	default:
		return nil
	}
	return out
}
func (s *session) finish(id string) {
	v := s.page("completed")
	v.Summary = &Summary{EntryID: id}
	s.view = v
}

// Registry discovery can complete after the integration has loaded. Compare the
// current in-memory pool with the pre-authorization snapshot on each terminal
// read; do not wait for devices or retain mutable results shared with readers.
func (m *Manager) currentView(ctx context.Context, s *session) View {
	v := s.view
	if v.Stage == "xiaomi" && s.window != nil {
		status := s.window.CallbackStatus()
		v.CallbackMode, v.CallbackReason = status.Mode, status.Reason
		select {
		case <-s.window.Delivered():
			v.CallbackReceived = true
		default:
		}
	}
	if v.Stage != "completed" || v.Summary == nil || v.Summary.EntryID == "" || s.before == nil {
		return v
	}
	after := m.ids(ctx, v.Summary.EntryID)
	if after == nil {
		return v
	}
	count := 0
	for id := range after {
		if !s.before[id] {
			count++
		}
	}
	v.Summary = &Summary{EntryID: v.Summary.EntryID, DeviceCount: &count}
	return v
}
func (m *Manager) install(ctx context.Context, s *session, confirm bool) error {
	a := object{"domain": s.req.Domain, "ref": s.req.Ref, "repository": s.req.Repository, "dry_run": !confirm}
	if confirm {
		if s.view.License == nil || s.licenseHash == "" {
			return invalid()
		}
		a["yes"] = true
		a["approved_commit"] = s.view.License.Commit
		a["ref"] = s.view.License.Commit
		a["approved_license_sha256"] = s.licenseHash
		a["approved_archive_sha256"] = s.view.License.ArchiveSHA256
	}
	raw, e := m.call(ctx, "integration", "install", a)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var plan object
	if e != nil || !decode(raw, &plan) {
		s.fail("install_failed")
		return nil
	}
	if confirm {
		if plan["installed"] != true {
			s.fail("install_failed")
			return nil
		}
		if s.req.Operation == "install" {
			s.finish("")
			return nil
		}
		return m.flow(ctx, s, nil)
	}
	license := &License{
		ArchiveSHA256: stringAt(plan, "archive_sha256"),
		Repository:    stringAt(plan, "repository"), Commit: stringAt(plan, "commit"),
		License: stringAt(plan, "license"), URL: stringAt(plan, "license_url"),
		Text: stringAt(plan, "license_text"), Notice: stringAt(plan, "notice"),
		Noncommercial: plan["noncommercial"] == true,
	}
	s.licenseHash = stringAt(plan, "license_sha256")
	if !safeHTTP(license.URL) || license.Text == "" || license.Commit == "" || s.licenseHash == "" {
		s.fail("install_failed")
		return nil
	}
	license.SHA = s.licenseHash
	if m.foldXiaomi(s) {
		m.loginCard(s, license)
		return nil
	}
	s.view = s.page("license")
	s.view.License = license
	return nil
}
func (m *Manager) flow(ctx context.Context, s *session, data object) error {
	action := "connect"
	s.proposal = nil
	s.xiaomiAuto = nil
	s.schemaHash = ""
	s.schemaExact = false
	if s.remote != nil {
		s.remote.emptyRoot = ""
	}
	s.formRows = nil
	a := object{"domain": s.req.Domain, "request_id": s.id}
	if s.req.Kind == "reauth" {
		action = "reauth"
		a["id"] = s.req.EntryID
		ctx = flow.BrowserReauth(ctx, s.req.EntryID, s.id)
	}
	if s.flowID != "" {
		a["flow_id"] = s.flowID
	}
	if data != nil {
		a["step"] = s.step
		a["data"] = data
	}
	s.startedFlow = true
	if s.remote != nil && action == "connect" && s.flowID == "" {
		// If cancellation wins before the first reply, the flow reader owns
		// the eventual ID. Do not also run an ID-less Abort under the gate.
		ctx = flow.WithRemoteCreate(ctx, func() { s.startedFlow = false })
	}
	var prompt flow.Prompt
	raw, err := m.call(flow.WithPrompt(ctx, &prompt), "integration", action, a)
	if err != nil && flow.IsProgressCheck(ctx) {
		var f *config.Fault
		if !errors.As(err, &f) || !slices.Contains([]string{"flow_pending", "flow_input_required", "flow_step_changed", "flow_expired", "flow_aborted", "entry_disabled", "entry_unhealthy"}, f.Code) {
			// A short readback timeout or an entry still setting up cannot
			// decide the user's authorization outcome. Leave it retryable.
			return err
		}
	}
	var reply object
	_ = decode(raw, &reply)
	var upstream *config.Fault
	if stringAt(reply, "type") == "abort" || errors.As(err, &upstream) && upstream.Code == "flow_aborted" {
		reason := stringAt(reply, "reason")
		if s.remote != nil {
			reason = remoteCode(reason, "engine_abort")
		}
		if reason == "" {
			reason = "flow_aborted"
		}
		s.fail(reason)
		return nil
	}
	if s.remote != nil && err != nil && (upstream == nil || !slices.Contains([]string{"flow_pending", "flow_input_required", "flow_step_changed", "invalid_flow_arguments"}, upstream.Code)) {
		s.fail(remoteErrorCode(err))
		return nil
	}
	if upstream != nil && (upstream.Code == "engine_unavailable" || upstream.Code == "engine_required") {
		s.fail("engine_unavailable")
		return nil
	}
	if err == nil && stringAt(reply, "state") == "loaded" {
		id := stringAt(reply, "entry_id")
		if !validID.MatchString(id) || s.req.Kind == "reauth" && id != s.req.EntryID {
			s.failed()
			return nil
		}
		s.finish(id)
		return nil
	}
	id := stringAt(reply, "flow_id")
	if !validID.MatchString(id) || s.flowID != "" && id != s.flowID {
		s.failed()
		return nil
	}
	s.flowID = id
	s.step = stringAt(reply, "step_id")
	typ := stringAt(reply, "type")
	var fault *config.Fault
	if err != nil && (!errors.As(err, &fault) || !slices.Contains([]string{"flow_pending", "flow_input_required", "flow_step_changed", "invalid_flow_arguments"}, fault.Code)) {
		s.failed()
		return nil
	}
	if (typ == "form" || typ == "menu") && s.translations == nil {
		m.loadText(ctx, s)
	}
	v := s.page(typ)
	switch typ {
	case "form":
		var private struct {
			Fields []object `json:"fields"`
		}
		if prompt.Fields != nil {
			if !decode(prompt.Fields, &private.Fields) {
				s.failed()
				return nil
			}
		} else if reply["schema_file"] != nil {
			if config.ReadPrivate(m.root, "flow-form-"+id+".json", &private) != nil {
				s.failed()
				return nil
			}
		} else {
			if !decode(reply["fields"], &private.Fields) && s.remote != nil {
				s.fail("unsupported_step")
				return nil
			}
		}
		if s.req.Agent {
			s.formRows = private.Fields
		}
		if s.remote != nil {
			v.Fields = remoteFields(private.Fields)
		} else {
			v.Fields = fields(private.Fields)
		}
		m.describeForm(s, &v, private.Fields)
		hasError := s.remote != nil && prompt.HasErrors
		for _, v := range mapAt(reply["errors"]) {
			if msg, ok := v.(string); ok && msg != "" {
				hasError = true
			}
		}
		if hasError || fault != nil && fault.Code == "invalid_flow_arguments" {
			v.Error = s.inputError(reply)
		} else if s.remote != nil && len(private.Fields) == 0 && (fault == nil || fault.Code == "flow_input_required") &&
			(reply["errors"] == nil || mapAt(reply["errors"]) != nil && len(mapAt(reply["errors"])) == 0) {
			// A filtered or unsupported nonempty schema must never qualify.
			s.remote.emptyRoot = m.root
		}
	case "menu":
		if (!decode(reply["menu_options"], &v.Options) || prompt.IncompleteMenu) && s.remote != nil {
			v.Options = nil
		}
		m.describeMenu(s, &v)
	case "progress", "progress_done", "external_done":
		// Keep the current delivery receipt while the provider is still resolving
		// this callback. A new external URL creates a separate epoch below.
		if s.view.Stage == "xiaomi" && s.window != nil {
			select {
			case <-s.window.Delivered():
				return nil
			default:
			}
		}
		v.Stage = "progress"
	case "external":
		var location struct {
			URL string `json:"url"`
		}
		location.URL = prompt.URL
		if location.URL == "" {
			_ = config.ReadPrivate(m.root, "flow-auth-"+id+".json", &location)
		}
		if !safeHTTP(location.URL) {
			s.failed()
			return nil
		}
		v.Stage = "oauth"
		v.AuthorizationURL = location.URL
		if s.view.AuthorizationURL != location.URL {
			s.oauthEpoch++
		}
		if s.req.Domain == "xiaomi_home" && xiaomi.FixedRedirect(location.URL) {
			v.Stage = "xiaomi"
			if s.window == nil || s.view.AuthorizationURL != location.URL {
				if s.window != nil {
					s.window.Close()
				}
				w, e := xiaomi.New(s.ctx, location.URL, m.port, s.req.Language)
				if e != nil {
					s.failed()
					return nil
				}
				w.ExternalEngine = config.ExternalEngine(m.root)
				w.SetAuthority(s.issuer.Commit)
				s.window = w
				m.startRelay(w)
				go m.afterRelay(s, w, s.oauthEpoch)
			}
		}
	default:
		if s.remote != nil {
			s.fail("unsupported_step")
			return nil
		}
		s.failed()
		return nil
	}
	if v.Stage != "xiaomi" && s.window != nil {
		s.window.Close()
		s.window = nil
	}
	s.oauth = v.Stage == "oauth" || v.Stage == "xiaomi" || v.Stage == "progress" && s.oauth
	s.view = v
	return nil
}
func (m *Manager) connector(ctx context.Context, s *session, in Input) error {
	a := object{"kind": "seenzus", "request_id": s.id}
	var allowed []string
	switch {
	case s.view.Stage == "connector" && in.Action == "manual":
		a["manual"] = true
		allowed = []string{"broker", "bridge_id", "topic_root", "username", "password"}
	case s.view.Stage == "connector" && in.Action == "pair":
		a["redirect_uri"] = s.base + "/auth/" + s.id
		allowed = []string{"api_base"}
	case s.view.Stage == "pairing" && in.Action == "exchange":
		allowed = []string{"code", "state"}
		if stringAt(in.Data, "code") == "" || stringAt(in.Data, "state") == "" {
			return invalid()
		}
	case s.view.Stage == "pairing" && in.Action == "refresh":
	default:
		return invalid()
	}
	for k, v := range in.Data {
		if !slices.Contains(allowed, k) {
			return invalid()
		}
		if _, ok := v.(string); !ok {
			return invalid()
		}
		a[k] = v
	}
	ctx = access.WithPairingAuthority(ctx, s.issuer)
	raw, e := m.call(ctx, "connector", "bind", a)
	var out object
	if e == nil && decode(raw, &out) && out["bound"] == true {
		s.finish("")
		return nil
	}
	var fault *config.Fault
	if errors.As(e, &fault) && fault.Code == "authorization_required" {
		var pair struct{ AuthorizationURL string }
		if config.ReadPrivate(m.root, "seenzus-pairing-"+s.id+".json", &pair) == nil && safeHTTP(pair.AuthorizationURL) {
			s.view = s.page("pairing")
			s.view.AuthorizationURL = pair.AuthorizationURL
			return nil
		}
	}
	if in.Action == "manual" || in.Action == "exchange" {
		s.view.Error = "invalid_input"
		return nil
	}
	s.failed()
	return nil
}

type Field struct {
	publicEnum  *publicEnumRule
	selectorKey string
	secret      bool
	integer     bool
	Label       string   `json:"label,omitempty"`
	Description string   `json:"description,omitempty"`
	Name        string   `json:"name"`
	Type        string   `json:"type"`
	Required    bool     `json:"required"`
	Options     []Option `json:"options,omitempty"`
	Multiple    bool     `json:"multiple,omitempty"`
	Fields      []Field  `json:"fields,omitempty"`
	Default     any      `json:"default,omitempty"`
}
type Option struct {
	raw   any
	Value string `json:"value"`
	Label string `json:"label"`
}

func fields(rows []object) []Field {
	var out []Field
	for _, r := range rows {
		name := stringAt(r, "name")
		if !validID.MatchString(name) || slices.Contains([]string{"__proto__", "prototype", "constructor"}, name) {
			continue
		}
		req, _ := r["required"].(bool)
		f := Field{Name: name, Required: req, Type: "text"}
		typ := stringAt(r, "type")
		selector := mapAt(r["selector"])
		var opts any = r["options"]
		switch {
		case masked(r) || credentialField(name) || strings.EqualFold(stringAt(mapAt(selector["text"]), "type"), "password") || strings.EqualFold(typ, "password"):
			f.Type = "password"
		case r["schema"] != nil || r["fields"] != nil:
			var children []object
			if !decode(r["schema"], &children) || children == nil {
				decode(r["fields"], &children)
			}
			f.Type = "section"
			f.Fields = fields(children)
		case selector["select"] != nil || typ == "select" || typ == "multi_select":
			f.Multiple = typ == "multi_select" || r["multiple"] == true || mapAt(selector["select"])["multiple"] == true
			f.Type = "select"
			if opts == nil {
				opts = mapAt(selector["select"])["options"]
			}
		case selector["boolean"] != nil || typ == "boolean":
			f.Type = "boolean"
			if val, ok := r["default"].(bool); ok {
				f.Default = val
			}
		case selector["number"] != nil || typ == "integer" || typ == "float" || typ == "number":
			f.Type = "number"
			f.integer = typ == "integer"
			if val, ok := r["default"].(float64); ok {
				f.Default = val
			}
		}
		if f.Type == "select" {
			f.Options = selectOptions(opts)
			for _, o := range f.Options {
				if val, ok := displayValue(r["default"]); ok && val == o.Value {
					f.Default = o.Value
					break
				}
			}
		}
		out = append(out, f)
	}
	return out
}
func displayValue(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case float64, bool:
		return fmt.Sprint(x), true
	}
	return "", false
}
func selectOptions(raw any) []Option {
	var out []Option
	add := func(value, label any) {
		key, ok := displayValue(value)
		if !ok || key == "" {
			return
		}
		caption, ok := displayValue(label)
		if !ok || caption == "" {
			caption = key
		}
		out = append(out, Option{raw: value, Value: key, Label: caption})
	}
	switch opts := raw.(type) {
	case map[string]any:
		keys := make([]string, 0, len(opts))
		for k := range opts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			add(k, opts[k])
		}
	case []any:
		for _, opt := range opts {
			switch it := opt.(type) {
			case map[string]any:
				add(it["value"], it["label"])
			case []any:
				if len(it) == 2 {
					add(it[0], it[1])
				}
			default:
				add(it, it)
			}
		}
	}
	return out
}
func resolveChoice(f Field, v any) (any, bool) {
	key, ok := displayValue(v)
	if !ok {
		return nil, false
	}
	for _, opt := range f.Options {
		if key == opt.Value {
			return opt.raw, true
		}
	}
	return nil, false
}
func allowedFields(schema []Field, data object) bool {
	for key, v := range data {
		found := false
		for _, f := range schema {
			if f.Name != key {
				continue
			}
			found = true
			if f.Type == "select" && len(f.Options) > 0 {
				if f.Multiple {
					var choices []any
					if !decode(v, &choices) || choices == nil {
						return false
					}
					for i, v := range choices {
						raw, ok := resolveChoice(f, v)
						if !ok {
							return false
						}
						choices[i] = raw
					}
					data[key] = choices
				} else {
					raw, ok := resolveChoice(f, v)
					if !ok {
						return false
					}
					data[key] = raw
				}
			}
			if f.Type == "section" {
				o, ok := v.(map[string]any)
				if !ok || !allowedFields(f.Fields, o) {
					return false
				}
			}
			break
		}
		if !found {
			return false
		}
	}
	return true
}
