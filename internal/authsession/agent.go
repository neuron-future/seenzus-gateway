package authsession

import (
	"context"
	"fmt"
	"maps"
	"math"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

type agentStep struct {
	fields []Field
	menu   []Option
	auto   object
}

type AgentInput struct {
	SessionID string `json:"session_id"`
	StepID    string `json:"step_id"`
	Revision  int    `json:"revision"`
	Data      object `json:"data"`
}

func (m *Manager) browserView(ctx context.Context, s *session) View {
	if s.req.Agent && s.proposal != nil && s.view.State == "waiting_user" {
		return s.page("agent_handoff")
	}
	return m.currentView(ctx, s)
}

func (s *session) authorized() bool {
	return s.issuer.Commit == nil || s.issuer.Commit(func() error { return nil }) == nil
}

func (m *Manager) SubmitAgent(ctx context.Context, owner string, in AgentInput) (Public, error) {
	s, err := m.find(in.SessionID)
	if err != nil {
		return Public{}, err
	}
	s.mu.Lock()
	defer m.release(s)
	if s.owner != owner || !s.req.Agent || s.ctx.Err() != nil || !s.authorized() {
		return Public{}, missing()
	}
	if s.proposal == nil || s.view.State != "waiting_user" || in.Data == nil || s.step != in.StepID || s.view.Revision != in.Revision {
		return Public{}, invalid()
	}
	// Never accept an answer against stale or unavailable sensitivity metadata.
	if m.refreshText(ctx, s, true) {
		return s.public(s.view), nil
	}
	if !s.authorized() || s.ctx.Err() != nil {
		return Public{}, missing()
	}
	var values object
	if s.view.Stage == "menu" {
		selected, _ := in.Data["next_step_id"].(string)
		for _, opt := range s.proposal.menu {
			if len(in.Data) == 1 && opt.Value == selected {
				values = object{"next_step_id": opt.raw}
				break
			}
		}
	} else {
		values = agentValues(s.proposal, in.Data)
		if values != nil {
			for k, v := range s.proposal.auto {
				values[k] = v
			}
		}
	}
	if values == nil {
		return Public{}, invalid()
	}
	op, done := context.WithCancel(flow.ExpectedSchema(ctx, s.schemaHash))
	stop := context.AfterFunc(s.ctx, done)
	defer stop()
	defer done()
	if err = m.flow(op, s, values); err != nil {
		return Public{}, err
	}
	if s.ctx.Err() != nil {
		return Public{}, missing()
	}
	return s.public(m.finishStep(ctx, s)), nil
}

func agentValues(step *agentStep, data object) object {
	out := object{}
	for _, f := range step.fields {
		v, present := data[f.Name]
		if !present {
			if f.Required {
				return nil
			}
			continue
		}
		switch f.Type {
		case "select":
			if f.Multiple {
				values, ok := v.([]any)
				if !ok || len(values) > len(f.Options) || f.Required && len(values) == 0 {
					return nil
				}
				selected := make([]any, 0, len(values))
				seen := map[string]bool{}
				for _, item := range values {
					key, ok := item.(string)
					if !ok || seen[key] {
						return nil
					}
					raw, ok := resolveChoice(f, key)
					if !ok {
						return nil
					}
					seen[key] = true
					selected = append(selected, raw)
				}
				out[f.Name] = selected
			} else {
				key, ok := v.(string)
				if !ok {
					return nil
				}
				value, ok := resolveChoice(f, key)
				if !ok {
					return nil
				}
				out[f.Name] = value
			}
		case "boolean":
			b, ok := v.(bool)
			if !ok {
				return nil
			}
			out[f.Name] = b
		case "number":
			n, ok := v.(float64)
			if !ok || !validNumber(f, n) {
				return nil
			}
			out[f.Name] = n
		case "text":
			x, ok := v.(string)
			if !ok || !plain(x, 128) {
				return nil
			}
			if (f.Name == "host" || f.Name == "ip_address" || f.Name == "ip") && net.ParseIP(x) == nil && !hostName.MatchString(x) {
				return nil
			}
			out[f.Name] = x
		default:
			return nil
		}
	}
	if len(out) != len(data) {
		return nil
	}
	return out
}

func validNumber(f Field, n float64) bool {
	if math.IsInf(n, 0) || math.IsNaN(n) || math.Abs(n) > 2147483647 || f.integer && math.Trunc(n) != n {
		return false
	}
	switch f.Name {
	case "latitude":
		return math.Abs(n) <= 90
	case "longitude":
		return math.Abs(n) <= 180
	case "elevation":
		return true
	case "port", "broker_port":
		return n >= 1 && n <= 65535 && math.Trunc(n) == n
	}
	return n >= 0
}

var hostName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)
var opaque = regexp.MustCompile(`[[:alnum:]_=-]{32,}`)

func plain(s string, max int) bool {
	if strings.TrimSpace(s) == "" || !utf8.ValidString(s) || utf8.RuneCountInString(s) > max {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) && r != '\n' {
			return false
		}
	}
	return true
}
func caption(s string) bool {
	return plain(s, 180) && !strings.ContainsAny(s, "<>\r\n{}") && !strings.Contains(s, "](") && !strings.Contains(s, "://") && !opaque.MatchString(s)
}
func credentialField(s string) bool {
	key := strings.NewReplacer(" ", "_", "-", "_").Replace(strings.ToLower(s))
	for _, part := range []string{"密码", "密碼", "密钥", "密鑰", "秘钥", "金鑰", "令牌", "權杖", "验证码", "驗證碼", "凭据", "憑據", "凭证", "憑證", "口令", "授权码", "授權碼", "安全码", "安全碼", "verification_code", "authorization_code", "password", "passwd", "secret", "token", "api_key", "apikey", "credential", "passphrase", "cookie", "pin", "otp", "access_key", "private_key", "verification_code"} {
		if strings.Contains(key, part) {
			return true
		}
	}
	return false
}
func sensitive(s string) bool {
	if credentialField(s) {
		return true
	}
	n := strings.ToLower(s)
	for _, needle := range []string{"password", "passwd", "secret", "token", "api_key", "apikey", "credential", "passphrase", "cookie", "pin", "oauth", "auth_code", "verification", "challenge", "private_key", "access_key", "username", "email", "login", "eula", "license", "consent", "confirm", "passwd", "otp"} {
		if strings.Contains(n, needle) {
			return true
		}
	}
	return false
}
func (s *session) local(en, zh string) string {
	if strings.HasPrefix(s.req.Language, "zh") {
		return zh
	}
	return en
}
func humanize(s string) string {
	return strings.Join(strings.Fields(strings.NewReplacer("_", " ", "-", " ").Replace(s)), " ")
}

// A successful empty locale is a legitimate fallback. An unavailable locale
// cannot prove that a neutral field name does not actually request a password.
func (m *Manager) loadText(ctx context.Context, s *session) bool {
	previous, alternate := s.translations, s.otherLanguage
	s.translations, s.otherLanguage = nil, nil
	if m.Translations != nil {
		result := m.Translations(ctx, s.req.Domain, s.req.Language)
		s.translations, s.otherLanguage = result.Labels, result.Alternate
	}
	s.nextTextCheck = time.Now().Add(time.Second)
	return (previous == nil) != (s.translations == nil) || !maps.Equal(previous, s.translations) || !maps.Equal(alternate, s.otherLanguage)
}

// Recovery reclassifies the same in-memory form without starting or advancing
// an engine flow. A different classification invalidates the displayed revision.
func (m *Manager) refreshText(ctx context.Context, s *session, submit bool) bool {
	if !s.req.Agent || s.view.State != "waiting_user" || (s.view.Stage != "form" && s.view.Stage != "menu") || !submit && (s.translations != nil || time.Now().Before(s.nextTextCheck)) {
		return false
	}
	if !s.authorized() || !m.loadText(ctx, s) {
		return false
	}
	s.proposal = nil
	if s.view.Stage == "form" {
		s.view.Fields = fields(s.formRows)
		m.describeForm(s, &s.view, s.formRows)
	} else {
		s.view.MenuOptions = nil
		m.describeMenu(s, &s.view)
	}
	s.view.Revision++
	m.publish(s)
	return true
}

func (s *session) text(key, fallback string) string {
	value := s.translations["component."+s.req.Domain+"."+key]
	if plain(value, 1000) && !strings.ContainsAny(value, "<>{}") && !strings.Contains(value, "://") {
		return value
	}
	return fallback
}
func (s *session) label(name string) string {
	if s.remote != nil {
		// Delay deriving labels from engine keys until remoteForm has
		// classified the field. Xiaomi home selection has its own UI.
		fallback := ""
		if name == "home_infos" {
			fallback = s.local("Homes", "家庭")
		}
		return s.text("config.step."+s.step+".data."+name, fallback)
	}
	return s.text("config.step."+s.step+".data."+name, s.fallbackLabel(name))
}
func (s *session) fallbackLabel(name string) string {
	zh := map[string]string{"home_infos": "家庭", "host": "主机地址", "port": "端口", "ip": "IP 地址", "ip_address": "IP 地址", "name": "名称", "device": "设备", "devices": "设备", "region": "地区", "area": "区域", "language": "语言", "mode": "模式", "username": "用户名", "password": "密码", "api_key": "API 密钥", "token": "访问令牌", "eula": "用户协议", "cloud_server": "云地区", "advanced_options": "高级选项", "integration_language": "集成语言", "area_name_rule": "区域名称规则"}
	fallback := humanize(name)
	if strings.HasPrefix(s.req.Language, "zh") {
		if v := zh[name]; v != "" {
			fallback = v
		} else {
			fallback = "设置 · " + fallback
		}
	}
	return fallback
}
func (s *session) inputError(reply object) string {
	fallback := s.local("Check the values and try again.", "请核对输入后重试。")
	for _, v := range mapAt(reply["errors"]) {
		if key, ok := v.(string); ok && validID.MatchString(key) {
			return s.text("config.error."+key, fallback)
		}
	}
	return fallback
}

// Inspect the original translation as well as the displayed text. A
// placeholder or markup can cause the UI to choose a neutral fallback.
func (s *session) privateText(key, shown string) bool {
	key = "component." + s.req.Domain + "." + key
	return sensitive(shown) || sensitive(s.translations[key]) || sensitive(s.otherLanguage[key])
}
func (s *session) privateHeading(v *View) bool {
	prefix := "config.step." + s.step + "."
	return s.privateText(prefix+"title", v.Title) || s.privateText(prefix+"description", v.Description)
}
func (s *session) privateField(f Field) bool {
	prefix := "config.step." + s.step + "."
	return s.privateText(prefix+"data."+f.Name, f.Label) || s.privateText(prefix+"data_description."+f.Name, f.Description)
}
func (s *session) headings(v *View) {
	prefix := "config.step." + s.step + "."
	// Remote headings are optional. Leave local UI fallbacks out of
	// the upstream text checked for reflected operator input.
	if s.remote != nil {
		v.Title = s.text(prefix+"title", "")
		v.Description = s.text(prefix+"description", "")
		return
	}
	v.Title = s.text(prefix+"title", s.local("Integration settings", "集成设置"))
	v.Description = s.text(prefix+"description", s.local("Choose the settings for this integration.", "请选择此集成的设置。"))
}
func (s *session) localizeFields(fs []Field) {
	for i := range fs {
		f := &fs[i]
		f.Label = s.label(f.Name)
		f.Description = s.text("config.step."+s.step+".data_description."+f.Name, "")
		s.localizeFields(f.Fields)
	}
}

// Only explicit semantic names with a compatible upstream serializer are
// eligible. Empty, mixed, nested, password-masked and unknown schemas remain
// browser-only, including rows omitted by the browser presentation converter.
func (m *Manager) describeForm(s *session, v *View, rows []object) {
	s.headings(v)
	s.localizeFields(v.Fields)
	s.schemaHash = flow.SchemaHash("form", s.step, rows)
	s.schemaExact = len(rows) > 0 && len(rows) == len(v.Fields)
	private := s.privateHeading(v) || s.req.Agent && s.translations == nil
	for i := range v.Fields {
		f := &v.Fields[i]
		// Remote forms classify headings and individual fields separately
		// at projection time. Keep the browser and agent gates unchanged.
		if s.privateField(*f) || private && s.remote == nil {
			if f.Type == "text" {
				f.Type = "password"
				f.Default = nil
			}
		}
	}
	if s.remote != nil && s.schemaExact && s.privateHeadingText(*v, true) {
		m.matchPublicEnums(s, v, rows)
	}
	// Classify against both locales before any specialized view can drop
	// rows or publish choices from the original form.
	if s.remote != nil && !s.rememberPresets(rows, *v) {
		v.Fields = nil
		s.schemaExact = false
		return
	}
	if private {
		return
	}
	for _, f := range v.Fields {
		if s.privateField(f) {
			return
		}
	}
	if s.req.Domain == "xiaomi_home" && s.step == "homes_select" {
		m.homeStep(s, v, rows)
		return
	}
	if !s.req.Agent || len(rows) == 0 || len(rows) > 32 || len(rows) != len(v.Fields) || sensitive(s.step) || !validID.MatchString(s.step) {
		return
	}
	step := &agentStep{}
	seen := map[string]bool{}
	for i, row := range rows {
		f := v.Fields[i]
		if seen[f.Name] || !eligible(row, f) {
			return
		}
		seen[f.Name] = true
		if f.Type == "select" && !s.publicChoices(&f, row) {
			return
		}
		if f.Type != "select" {
			f.Default = nil
		}
		step.fields = append(step.fields, f)
	}
	s.proposal = step
}
func masked(row object) bool {
	for _, k := range []string{"format", "input_type", "type"} {
		if sensitive(stringAt(row, k)) {
			return true
		}
	}
	for _, key := range []string{"sensitive", "secret", "password", "writeOnly"} {
		if row[key] == true {
			return true
		}
	}
	for _, word := range []string{"密码", "密钥", "令牌", "验证码", "口令", "凭据", "访问密钥"} {
		if strings.Contains(stringAt(row, "label"), word) {
			return true
		}
	}
	return false
}
func eligible(row object, f Field) bool {
	sel := mapAt(row["selector"])
	typ := stringAt(row, "type")
	if masked(row) || sensitive(f.Name) || sensitive(f.Label) || row["schema"] != nil || row["fields"] != nil || len(sel) > 1 {
		return false
	}
	if row["selector"] != nil && len(sel) != 1 {
		return false
	}
	for kind, cfg := range sel {
		if mapAt(cfg) == nil || kind != f.Type || (kind == "text" && (stringAt(mapAt(cfg), "type") != "" && stringAt(mapAt(cfg), "type") != "text")) || kind == "select" && mapAt(cfg)["custom_value"] == true {
			return false
		}
	}
	switch f.Type {
	case "text":
		return (typ == "string" || typ == "text" || sel["text"] != nil) && slices.Contains([]string{"name", "display_name", "host", "ip", "ip_address", "location_name"}, f.Name)
	case "number":
		return slices.Contains([]string{"port", "broker_port", "scan_interval", "timeout", "interval", "latitude", "longitude", "elevation"}, f.Name)
	case "boolean":
		return slices.Contains([]string{"use_ssl", "ssl", "enabled", "discovery", "use_mqtt", "show_advanced_options"}, f.Name)
	case "select":
		return slices.Contains([]string{"home", "homes", "device", "devices", "device_id", "device_ids", "entities", "entity_id", "entity_ids", "room", "rooms", "area", "areas", "area_id", "area_ids", "region", "country", "language", "mode", "protocol", "unit", "timezone", "time_zone", "source", "model", "model_id"}, f.Name)
	}
	return false
}
func (s *session) publicChoices(f *Field, row object) bool {
	if len(f.Options) == 0 || len(f.Options) > 1024 {
		return false
	}
	options := make([]Option, 0, len(f.Options))
	seen := map[string]bool{}
	var chosen any
	key := stringAt(mapAt(mapAt(row["selector"])["select"]), "translation_key")
	for i, o := range f.Options {
		if seen[o.Value] {
			return false
		}
		seen[o.Value] = true
		label := o.Label
		if key != "" && validID.MatchString(key) && validID.MatchString(o.Value) {
			label = s.text("selector."+key+".options."+o.Value, label)
		}
		if label == o.Value && slices.Contains([]string{"home_infos", "home", "homes", "device", "devices", "device_id", "device_ids", "area_id", "area_ids", "entity_id", "entity_ids"}, f.Name) {
			if s.remote != nil && s.remote.echoesInput(s.text("config.step."+s.step+".data."+f.Name, "")) {
				return false
			}
			label = fmt.Sprintf("%s %d", f.Label, i+1)
		} else if s.remote != nil && s.remote.echoesInput(label) {
			return false
		}
		if !caption(label) || sensitive(label) || (key != "" && s.privateText("selector."+key+".options."+o.Value, label)) {
			return false
		}
		id := fmt.Sprintf("choice_%d", i+1)
		options = append(options, Option{raw: o.raw, Value: id, Label: label})
		if old, ok := f.Default.(string); ok && old == o.Value {
			chosen = id
		}
	}
	f.Options = options
	f.Default = chosen
	return true
}

func (m *Manager) describeMenu(s *session, v *View) {
	s.headings(v)
	s.schemaHash = flow.SchemaHash("menu", s.step, v.Options)
	if len(v.Options) == 0 || len(v.Options) > 64 {
		return
	}
	seen := map[string]bool{}
	safe := s.req.Agent && s.translations != nil && !sensitive(s.step) && validID.MatchString(s.step) && !s.privateHeading(v)
	for _, key := range v.Options {
		if !validID.MatchString(key) || seen[key] {
			safe = false
		}
		seen[key] = true
		label := s.text("config.step."+s.step+".menu_options."+key, humanize(key))
		v.MenuOptions = append(v.MenuOptions, Option{Value: key, Label: label})
		if s.privateText("config.step."+s.step+".menu_options."+key, label) || sensitive(key) || !slices.Contains([]string{"automatic", "manual", "user", "discovery", "select_device", "device", "devices", "select_area", "area", "areas", "select_home", "home", "homes", "local", "cloud", "network", "advanced", "basic", "options", "setup", "mqtt", "serial", "tcp", "usb", "bluetooth"}, key) {
			safe = false
		}
	}
	if safe {
		step := &agentStep{}
		for i, o := range v.MenuOptions {
			step.menu = append(step.menu, Option{raw: o.Value, Value: fmt.Sprintf("choice_%d", i+1), Label: o.Label})
		}
		s.proposal = step
	}
}
