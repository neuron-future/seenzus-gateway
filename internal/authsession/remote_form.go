package authsession

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

var remoteName = regexp.MustCompile("^[a-zA-Z0-9_.:-]{1,64}$")

var remoteCodeField = regexp.MustCompile("(?i)(^|[^a-z0-9])(code|passcode|otp|pin)([^a-z0-9]|$)")
var remoteCamelBoundary = regexp.MustCompile("([a-z0-9])([A-Z])")
var remoteAcronymBoundary = regexp.MustCompile("([A-Z])([A-Z][a-z])")

func remoteSecret(text string) bool {
	words := remoteAcronymBoundary.ReplaceAllString(text, "$1 $2")
	words = remoteCamelBoundary.ReplaceAllString(words, "$1 $2")
	return credentialField(text) || credentialField(words) || remoteCodeField.MatchString(words)
}

func safeName(name string) bool {
	return remoteName.MatchString(name) && name != "__proto__" && name != "prototype" && name != "constructor"
}

func fits(s string, limit int) bool {
	return utf8.ValidString(s) && len(utf16.Encode([]rune(s))) <= limit
}

// A neutral caption can be a fallback for a filtered translation, or
// another language may be the only one that identifies a private value.
func (s *session) privateRemoteText(key, shown string) bool {
	full := "component." + s.req.Domain + "." + key
	return s.privateText(key, shown) || remoteSecret(shown) ||
		remoteSecret(s.translations[full]) || remoteSecret(s.otherLanguage[full])
}

func (s *session) privateRemoteHeading(v View) bool {
	prefix := "config.step." + s.step + "."
	return remoteSecret(s.step) || s.privateRemoteText(prefix+"title", v.Title) ||
		s.privateRemoteText(prefix+"description", v.Description)
}

var remoteLoginHint = regexp.MustCompile(`(?i)\b(log in|sign in|account|user name)\b|登录|用户名|账号|账户`)

// No slots for names, even when repeated elsewhere in the catalog.
func loginInstruction(text string) bool {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "login", "log in", "sign in", "login with your password",
		"log in and save your username and password", "登录", "登录并保存你的用户名及密码":
		return true
	}
	return false
}

func (s *session) privateHeadingText(v View, allowInstructions bool) bool {
	if remoteSecret(s.step) {
		return true
	}
	prefix := "component." + s.req.Domain + ".config.step." + s.step + "."
	for key, shown := range map[string]string{"title": v.Title, "description": v.Description} {
		for _, text := range []string{shown, s.translations[prefix+key], s.otherLanguage[prefix+key]} {
			if !sensitive(text) && !remoteSecret(text) && !remoteLoginHint.MatchString(text) {
				continue
			}
			if !allowInstructions || !loginInstruction(text) {
				return true
			}
		}
	}
	return false
}

func (s *session) remoteHeading(step object, v View) bool {
	if s.privateRemoteHeading(v) || step["kind"] == "form" && s.privateHeadingText(v, false) {
		return true // omit both optional strings, including any embedded code
	}
	if s.remote.echoesInput(v.Title, v.Description) {
		return false
	}
	if title := strings.TrimSpace(v.Title); caption(title) && fits(title, 120) {
		step["title"] = title
	}
	if desc := strings.TrimSpace(v.Description); plain(desc, 600) && fits(desc, 600) && !opaque.MatchString(desc) {
		step["description"] = desc
	}
	return true
}

func (s *session) remoteMenu(v View) object {
	if len(v.MenuOptions) == 0 || len(v.MenuOptions) > 64 || s.privateRemoteHeading(v) || sensitive(s.step) {
		return nil
	}
	// Classify the whole menu before copying any text. A private value
	// identified in one caption may also appear in a sibling or heading.
	prefix := "config.step." + s.step + ".menu_options."
	seen := make(map[string]bool, len(v.MenuOptions))
	anonymous := false
	for _, o := range v.MenuOptions {
		if !validID.MatchString(o.Value) || seen[o.Value] || sensitive(o.Value) || remoteSecret(o.Value) {
			return nil
		}
		seen[o.Value] = true
		if s.privateRemoteText(prefix+o.Value, strings.TrimSpace(o.Label)) {
			anonymous = true
		}
	}
	options := make([]object, len(v.MenuOptions))
	step := object{"kind": "menu", "options": options}
	if anonymous {
		// Skip any engine targets already named option-N. Only aliases
		// may be submitted, and the snapshot index identifies the target.
		next := 0
		for i := range options {
			id := "option-" + strconv.Itoa(next)
			for seen[id] {
				next++
				id = "option-" + strconv.Itoa(next)
			}
			next++
			options[i] = object{"id": id, "name": s.local("Option ", "选项 ") + strconv.Itoa(i+1)}
		}
		return step
	}
	for i, o := range v.MenuOptions {
		label := strings.TrimSpace(o.Label)
		if !caption(label) || !fits(label, 120) || s.remote.echoesInput(o.Value, label) {
			return nil
		}
		options[i] = object{"id": o.Value, "name": label}
	}
	if !s.remoteHeading(step, v) {
		return nil
	}
	return step
}

// The browser can fall back to text for unknown selectors. A remote form must
// account for every original row and choice, including masked and nested rows.
func remoteFields(rows []object) []Field {
	if len(rows) == 0 || len(rows) > 16 {
		return nil
	}
	seen := make(map[string]bool)
	fields := make([]Field, len(rows))
	for i, row := range rows {
		f, ok := remoteField(row)
		if !ok || seen[f.Name] {
			return nil
		}
		seen[f.Name] = true
		fields[i] = f
	}
	return fields
}

func remoteField(row object) (Field, bool) {
	f := Field{Name: stringAt(row, "name")}
	if !safeName(f.Name) {
		return f, false
	}
	var ok bool
	if f.Required, ok = row["required"].(bool); !ok && row["required"] != nil {
		return f, false
	}
	typ, typed := row["type"].(string)
	if !typed && row["type"] != nil {
		return f, false
	}
	var cfg object
	if raw, exists := row["selector"]; exists {
		sel := mapAt(raw)
		if len(sel) != 1 {
			return f, false
		}
		for kind, value := range sel {
			cfg = mapAt(value)
			if cfg == nil || (typ != "" && typ != "selector" && typ != kind && !(typ == "string" && kind == "text")) {
				return f, false
			}
			switch kind {
			case "text":
				if _, ok := cfg["type"].(string); !ok && cfg["type"] != nil {
					return f, false
				}
				switch stringAt(cfg, "type") {
				case "", "text", "email", "tel", "url", "search":
					typ = "text"
				case "password":
					typ = "password"
				default:
					return f, false
				}
			case "number", "boolean", "select":
				typ = kind
			default:
				return f, false
			}
		}
	}
	for _, obj := range []object{row, cfg} {
		if obj["fields"] != nil || obj["schema"] != nil || obj["items"] != nil {
			return f, false
		}
		for _, key := range []string{"multiple", "custom_value"} {
			if _, ok := obj[key].(bool); !ok && obj[key] != nil {
				return f, false
			}
		}
		if obj["custom_value"] == true || typ != "select" && typ != "multi_select" && obj["multiple"] == true {
			return f, false
		}
	}
	key := strings.NewReplacer(".", "_", ":", "_").Replace(f.Name)
	secret := masked(row) || masked(cfg) || remoteSecret(key) || strings.Contains(strings.ToLower(key), "accesskey") ||
		remoteSecret(stringAt(row, "label")) || remoteSecret(stringAt(row, "description"))
	switch typ {
	case "string", "text", "password":
		f.Type = "text"
		if typ == "password" || secret {
			f.Type = "password"
		}
	case "boolean", "checkbox":
		f.Type = "boolean"
		if b, ok := row["default"].(bool); ok {
			f.Default = b
		}
	case "integer", "float", "number":
		f.Type = "number"
		f.integer = typ == "integer"
		if n, ok := row["default"].(float64); ok {
			f.Default = n
		}
	case "select", "multi_select":
		f.Type = "select"
		f.selectorKey = stringAt(cfg, "translation_key")
		f.Multiple = typ == "multi_select" || row["multiple"] == true || cfg["multiple"] == true
		opts := row["options"]
		if cfg["options"] != nil {
			if opts != nil {
				return f, false
			}
			opts = cfg["options"]
		}
		var count int
		switch list := opts.(type) {
		case []any:
			count = len(list)
		case object:
			count = len(list)
		}
		if count == 0 || count > 256 {
			return f, false
		}
		f.Options = selectOptions(opts)
		if len(f.Options) != count {
			return f, false
		}
		seen := make(map[string]bool)
		for _, o := range f.Options {
			if seen[o.Value] {
				return f, false
			}
			seen[o.Value] = true
			if !f.Multiple && row["default"] == o.raw {
				f.Default = o.Value
			}
		}
		f.serverEnum = fixedServerEnum(row, f)
	default:
		return f, false
	}
	if f.Type != "select" && (row["options"] != nil || cfg["options"] != nil) {
		return f, false
	}
	f.secret = secret
	return f, true
}

var serviceSymbol = regexp.MustCompile(`^[\p{L}]{2,40}$`)

// The server control has a narrow schema contract independent of the
// translation catalog: an ordinal single choice with explicit display
// names on the schema itself. No free values, identifiers or selectors.
func fixedServerEnum(row object, f Field) bool {
	if f.Name != "server" || row["type"] != "select" || row["selector"] != nil || f.Multiple || f.Default == nil {
		return false
	}
	pairs, ok := row["options"].([]any)
	if !ok || len(pairs) < 2 || len(pairs) > 16 {
		return false
	}
	for i, item := range pairs {
		pair, ok := item.([]any)
		if !ok || len(pair) != 2 || pair[0] != float64(i+1) {
			return false
		}
		label, ok := pair[1].(string)
		if !ok || !serviceSymbol.MatchString(label) || !caption(label) || sensitive(label) ||
			remoteSecret(label) || remoteLoginHint.MatchString(label) {
			return false
		}
	}
	return true
}

// A private heading never authorizes siblings. Even the schema-only server
// control must not echo the heading or use a translated field caption.
func (s *session) showServerEnum(v View, f Field) bool {
	if !f.serverEnum || remoteSecret(s.step) {
		return false
	}
	var account, password bool
	for _, sibling := range v.Fields {
		if (sibling.Name == "account" || sibling.Name == "username") && (sibling.Type == "text" || sibling.Type == "password") {
			account = true
		}
		if sibling.Name == "password" && sibling.Type == "password" {
			password = true
		}
	}
	if !account || !password {
		return false
	}
	prefix := "component." + s.req.Domain + ".config.step." + s.step + "."
	for key, shown := range map[string]string{"title": v.Title, "description": v.Description} {
		for _, text := range []string{shown, s.translations[prefix+key], s.otherLanguage[prefix+key]} {
			if text == "" || loginInstruction(text) {
				continue
			}
			if !caption(text) || !remoteLoginHint.MatchString(text) && !strings.Contains(strings.ToLower(text), "login") ||
				remoteSecret(strings.NewReplacer("密码", "", "password", "").Replace(strings.ToLower(text))) {
				return false
			}
			for _, option := range f.Options {
				if strings.Contains(normalizedInput(text), normalizedInput(option.Label)) {
					return false
				}
			}
		}
	}
	return true
}

func (s *session) privateRemoteField(v View, f Field, private bool) bool {
	prefix := "config.step." + s.step + "."
	return f.secret || f.Type == "password" || sensitive(f.Name) || remoteSecret(f.Name) ||
		s.privateRemoteText(prefix+"data."+f.Name, strings.TrimSpace(f.Label)) ||
		s.privateRemoteText(prefix+"data_description."+f.Name, f.Description) ||
		private && !s.showServerEnum(v, f)
}

// Only exact, fixed captions may override the local label of a private
// field. In particular, never copy a value appended by a translation.
func fixedRemoteLabel(label string) bool {
	switch label {
	case "Account", "Username", "Host", "Email", "Password", "API Key", "Token", "PIN", "Code",
		"用户名", "主机地址", "邮箱", "密码", "API 密钥", "访问令牌", "验证码":
		return true
	}
	return false
}

// Preserve only exact protocol keys whose meaning is fixed. Unknown
// private keys can contain values and must stay on the engine side.
func (s *session) fixedSecretLabel(name string) string {
	switch name {
	case "username":
		return s.local("Username", "用户名")
	case "password":
		return s.local("Password", "密码")
	case "token":
		return s.local("Token", "访问令牌")
	case "api_key":
		return s.local("API Key", "API 密钥")
	case "code":
		return s.local("Code", "验证码")
	case "pin":
		return "PIN"
	}
	return ""
}

func (s *session) remoteForm() object {
	fields := make([]object, len(s.view.Fields))
	// Reserve all original keys, even optional and hidden ones. No wire
	// alias can ever be mistaken for a different field's engine key.
	reserved := make(map[string]bool, len(fields))
	for _, f := range s.view.Fields {
		if !safeName(f.Name) || reserved[f.Name] {
			return nil
		}
		reserved[f.Name] = true
	}
	nextAlias := 0
	private := s.privateHeadingText(s.view, true)
	prefix := "config.step." + s.step + "."
	for i, f := range s.view.Fields {
		name := f.Name
		label := strings.TrimSpace(f.Label)
		key := prefix + "data." + f.Name
		rawTrans := strings.TrimSpace(s.text(key, ""))
		secret := s.privateRemoteField(s.view, f, private)
		if secret {
			fallback := s.fixedSecretLabel(f.Name)
			// Private selects also get aliases so wire choice IDs are
			// unambiguous even when an engine value looks like choice-N.
			if fallback == "" || f.Type == "select" || s.remote.echoesInput(f.Name) {
				for reserved[name] {
					name = "field-" + strconv.Itoa(nextAlias)
					nextAlias++
				}
				reserved[name] = true
			}
			if fallback == "" {
				fallback = s.local("Field ", "字段 ") + strconv.Itoa(i+1)
			}
			label = fallback
			if rawTrans != "" && fixedRemoteLabel(rawTrans) {
				if s.remote.echoesInput(rawTrans) {
					return nil
				}
				label = rawTrans
			}
		} else {
			if private {
				label = humanize(name)
			}
			if s.remote.echoesInput(name, humanize(name), label, rawTrans) {
				return nil
			}
			if label == "" && s.remote != nil {
				label = humanize(name)
			}
		}
		if !caption(label) || !fits(label, 120) {
			return nil
		}
		field := object{"name": name, "label": label, "type": f.Type, "required": f.Required, "secret": secret}
		// Once input has been sent the engine may reflect it as a suggested
		// value, even on another step. Never project free-form defaults.
		defaults := !secret && !s.remote.submitted
		switch f.Type {
		case "text", "password":
			if secret {
				field["type"] = "password"
			}
		case "number", "boolean":
			if f.Type == "boolean" {
				field["type"] = "checkbox"
			}
			if defaults && f.Default != nil {
				field["default"] = f.Default
			}
		case "select":
			if f.Multiple {
				field["type"] = "multiselect"
			}
			options := make([]object, len(f.Options))
			for j, o := range f.Options {
				id := "choice-" + strconv.Itoa(j)
				name := strings.TrimSpace(o.Label)
				if !secret && validID.MatchString(f.selectorKey) && plain(o.Value, 512) && !strings.ContainsAny(o.Value, "\r\n") {
					key := "selector." + f.selectorKey + ".options." + o.Value
					name = strings.TrimSpace(s.text(key, name))
					if s.privateRemoteText(key, name) {
						name = ""
					}
				}
				// Never fall back to raw device identifiers, opaque values or
				// a secret field's option values as labels.
				if secret || !caption(name) || sensitive(name) || remoteSecret(name) || !fits(name, 120) ||
					strings.Contains(name, "@") || strings.Contains(name, o.Value) && (!safeName(o.Value) || identifierChoice(f.Name)) {
					name = s.local("Option ", "选项 ") + strconv.Itoa(j+1)
				} else if s.remote.echoesInput(name) {
					return nil
				}
				options[j] = object{"id": id, "name": name}
				if defaults && f.Default == o.Value {
					field["default"] = id
				}
			}
			field["options"] = options
		default:
			return nil
		}
		fields[i] = field
	}
	step := object{"kind": "form", "fields": fields}
	if !s.remoteHeading(step, s.view) {
		return nil
	}
	if s.view.Error != "" {
		step["error"] = s.local("Check the values and try again.", "请核对输入后重试。")
	}
	return step
}

func identifierChoice(field string) bool {
	key := strings.ToLower(field)
	return strings.Contains(key, "device") || strings.Contains(key, "home") ||
		strings.Contains(key, "entity") || strings.Contains(key, "entities") ||
		strings.HasSuffix(key, "_id") || strings.HasSuffix(key, "_ids")
}

// Keep a bounded, session-only set of free text and sensitive values. Never
// evict earlier values on retries. cleanup drops the entire set.
func (r *remoteSession) remember(step, data object, schema []Field) bool {
	values := make(map[string]struct{})
	if step["kind"] == "credentials" {
		for _, v := range data {
			values[v.(string)] = struct{}{}
		}
	} else {
		fields := step["fields"].([]object)
		if len(fields) != len(schema) {
			return false
		}
		for i, field := range fields {
			if field["type"] != "text" && field["secret"] != true {
				continue
			}
			// Validated Input.Data uses the original keys. A wire alias
			// never overlaps any original key in the same schema.
			raw, present := data[schema[i].Name]
			if !present {
				wire, supplied := data[stringAt(field, "name")]
				if !supplied {
					continue
				}
				var valid bool
				raw, valid = remoteValue(field, schema[i], wire)
				if !valid {
					return false
				}
			}
			// Selection IDs have already been resolved to engine values.
			items, multiple := raw.([]any)
			if !multiple {
				items = []any{raw}
			}
			for _, item := range items {
				if v, ok := displayValue(item); ok && v != "" {
					values[v] = struct{}{}
					if number, ok := item.(float64); ok {
						values[strconv.FormatFloat(number, 'f', -1, 64)] = struct{}{}
					}
				}
			}
		}
	}
	return r.rememberValues(values)
}

// Engine-provided text can already be reflected on the very first page.
// Apply the same bounded guard as for submitted text without marking the
// form submitted or suppressing unrelated initial selection defaults.
func (s *session) rememberPresets(rows []object, view View) bool {
	if len(rows) != len(view.Fields) {
		return false
	}
	values := make(map[string]struct{})
	private := s.privateHeadingText(view, true)
	for i, f := range view.Fields {
		if f.Type != "text" && !s.privateRemoteField(view, f, private) {
			continue
		}
		row := rows[i]
		for _, raw := range []any{row["default"], row["suggested_value"], mapAt(row["description"])["suggested_value"]} {
			items, ok := raw.([]any)
			if !ok {
				items = []any{raw}
			}
			for _, item := range items {
				if v, ok := displayValue(item); ok && v != "" {
					values[v] = struct{}{}
				}
				if n, ok := item.(float64); ok {
					values[strconv.FormatFloat(n, 'f', -1, 64)] = struct{}{}
				}
			}
		}
	}
	return s.remote.rememberValues(values)
}

func (r *remoteSession) rememberValues(values map[string]struct{}) bool {
	normalized := make(map[string]struct{}, len(values))
	for v := range values {
		if text := normalizedInput(v); text != "" {
			normalized[text] = struct{}{}
		}
	}
	r.inputsMu.Lock()
	defer r.inputsMu.Unlock()
	if r.inputsClosed {
		return false
	}
	if r.inputs == nil {
		r.inputs = make(map[string]struct{})
	}
	count, size := len(r.inputs), 0
	for value := range r.inputs {
		size += len(value)
	}
	for value := range normalized {
		if _, seen := r.inputs[value]; !seen {
			count++
			size += len(value)
		}
	}
	if count > 4096 || size > 256<<10 {
		return false
	}
	for value := range normalized {
		r.inputs[value] = struct{}{}
	}
	return true
}

// Independent of the daemon gate. A concurrent, late submit cannot recreate
// the set after expiry or revocation.
func (r *remoteSession) clearInputs() {
	r.inputsMu.Lock()
	defer r.inputsMu.Unlock()
	r.inputsClosed = true
	r.inputs = nil
}

// Check only upstream strings at their projection sites, before mixing in
// generated IDs, labels or retry hints. A generated-looking engine string
// still gets checked.
func (r *remoteSession) echoesInput(texts ...string) bool {
	if r == nil {
		return false
	}
	r.inputsMu.Lock()
	defer r.inputsMu.Unlock()
	if r.inputsClosed {
		return true
	}
	if len(r.inputs) == 0 {
		return false
	}
	for _, text := range texts {
		v := normalizedInput(text)
		for input := range r.inputs {
			if strings.Contains(v, input) {
				return true
			}
		}
	}
	return false
}

func (s *session) remoteFormInput(step, data object) (Input, bool) {
	values := mapAt(data["values"])
	fields := step["fields"].([]object)
	if len(data) != 1 || values == nil || len(values) > len(fields) || len(fields) != len(s.view.Fields) {
		return Input{}, false
	}
	out := make(object)
	for i, field := range fields {
		name := stringAt(field, "name")
		raw, exists := values[name]
		if !exists && field["required"] == false {
			continue
		}
		value, ok := remoteValue(field, s.view.Fields[i], raw)
		if !ok {
			return Input{}, false
		}
		out[s.view.Fields[i].Name] = value
	}
	return Input{Action: "submit", Data: out}, len(out) == len(values)
}

func remoteValue(field object, f Field, raw any) (any, bool) {
	switch field["type"] {
	case "text", "password":
		v, ok := raw.(string)
		limit := remoteLimits[f.Name]
		if limit == 0 {
			limit = 4096
		}
		return v, ok && (!f.Required || v != "") && fits(v, limit) && !strings.ContainsRune(v, 0)
	case "checkbox":
		v, ok := raw.(bool)
		return v, ok
	case "number":
		n, ok := raw.(float64)
		return n, ok && !math.IsNaN(n) && !math.IsInf(n, 0) && (!f.integer || math.Trunc(n) == n)
	case "select", "multiselect":
		ids := []any{raw}
		if f.Multiple {
			var ok bool
			ids, ok = raw.([]any)
			if !ok || len(ids) > len(f.Options) || f.Required && len(ids) == 0 {
				return nil, false
			}
		}
		allowed := make(map[string]string, len(f.Options))
		for i, o := range field["options"].([]object) {
			allowed[stringAt(o, "id")] = f.Options[i].Value
		}
		// allowedFields restores the original primitive type before submission.
		values := make([]any, len(ids))
		for i, x := range ids {
			id, _ := x.(string)
			v, ok := allowed[id]
			if !ok {
				return nil, false
			}
			delete(allowed, id)
			values[i] = v
		}
		if !f.Multiple {
			return values[0], true
		}
		return values, true
	}
	return nil, false
}
