package authsession

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

var regionNames = map[string][2]string{
	"cn": {"Chinese mainland", "中国大陆"}, "de": {"Europe", "欧洲"}, "i2": {"India", "印度"},
	"ru": {"Russia", "俄罗斯"}, "sg": {"Singapore", "新加坡"}, "us": {"United States", "美国"},
}

func regionOK(code string) bool { _, ok := regionNames[code]; return ok }
func (m *Manager) foldXiaomi(s *session) bool {
	return s.req.Domain == "xiaomi_home" && s.req.Kind == "integration" && s.req.Operation != "install" && (s.remote != nil || s.req.Agent || m.DefaultLanguage != "")
}
func (m *Manager) loginCard(s *session, license *License) {
	s.view = s.page("xiaomi_login")
	if license != nil {
		sum := sha256.Sum256([]byte(license.Text))
		commit, err := hex.DecodeString(license.Commit)
		if err != nil || len(commit) != 20 || !strings.EqualFold(hex.EncodeToString(sum[:]), license.SHA) {
			s.fail("install_failed")
			return
		}
	}
	s.view.License = license
	if s.req.CloudServer == "" {
		s.req.CloudServer = "us"
		if strings.HasPrefix(s.req.Language, "zh") {
			s.req.CloudServer = "cn"
		}
	}
	s.view.CloudServer = s.req.CloudServer
	for _, key := range []string{"cn", "de", "i2", "ru", "sg", "us"} {
		names := regionNames[key]
		s.view.Regions = append(s.view.Regions, Option{Value: key, Label: s.local(names[0], names[1])})
	}
}
func (m *Manager) xiaomiLogin(ctx context.Context, s *session, in Input) error {
	region := stringAt(in.Data, "cloud_server")
	if in.Action != "login" || len(in.Data) != 1 || !regionOK(region) {
		return invalid()
	}
	s.req.CloudServer = region
	s.xiaomiConsent = true
	var err error
	if s.view.License != nil {
		err = m.install(ctx, s, true)
	} else {
		err = m.flow(ctx, s, nil)
	}
	if err != nil {
		return err
	}
	for _, expected := range []string{"eula", "auth_config"} {
		if s.step != expected || s.view.Stage != "form" {
			continue
		}
		if s.view.Error != "" {
			return nil
		}
		values := object{"eula": true}
		if expected == "auth_config" {
			values = object{"cloud_server": region, "integration_language": s.req.Language, "oauth_redirect_url": "http://homeassistant.local:8123", "network_detect_config": false}
		}
		if !s.schemaExact || !matchesXiaomiLogin(expected, s.view.Fields) || !allowedFields(s.view.Fields, values) {
			return nil
		}
		if err = m.flow(flow.ExpectedSchema(ctx, s.schemaHash), s, values); err != nil {
			return err
		}
	}
	return nil
}

func matchesXiaomiLogin(step string, fields []Field) bool {
	switch step {
	case "eula":
		return matchesXiaomi(fields, map[string]string{"eula": "boolean"})
	case "auth_config":
		return matchesXiaomi(fields, map[string]string{"cloud_server": "select", "integration_language": "select", "oauth_redirect_url": "select", "network_detect_config": "boolean"})
	}
	return false
}

// The two folded forms carry protocol defaults, not operator input. In
// particular "false" matches skip_confirm=False and "en" matches client_id.
// Only recognize typed defaults on the consented, pre-OAuth login schema.
func (s *session) xiaomiLoginDefault(fields []Field, f Field, value any) bool {
	if !s.xiaomiConsent || s.req.Domain != "xiaomi_home" || s.req.Kind != "integration" || s.req.Operation != "connect" ||
		s.oauthEpoch != 0 || s.remote == nil || s.remote.submitted || !s.schemaExact || !matchesXiaomiLogin(s.step, fields) ||
		f.secret || !f.Required || f.Multiple || f.Default == nil || f.Default != value {
		return false
	}
	prefix := "config.step." + s.step + "."
	if s.privateRemoteText(prefix+"data."+f.Name, "") || s.privateRemoteText(prefix+"data_description."+f.Name, "") {
		return false
	}
	switch f.Name {
	case "eula", "network_detect_config":
		return value == false
	case "integration_language":
		// HA selects the default from Xiaomi's supported UI languages.
		switch value {
		case "de", "en", "es", "fr", "it", "ja", "nl", "pt", "pt-BR", "ru", "tr", "zh-Hans", "zh-Hant":
			return true
		}
	}
	return false
}

func matchesXiaomi(fs []Field, names map[string]string) bool {
	if len(fs) != len(names) {
		return false
	}
	seen := map[string]bool{}
	for _, f := range fs {
		if typ, ok := names[f.Name]; !ok || typ != f.Type || seen[f.Name] || f.Type == "select" && len(f.Options) == 0 {
			return false
		}
		seen[f.Name] = true
	}
	return true
}
func (m *Manager) homeStep(s *session, v *View, rows []object) {
	if !s.xiaomiConsent || len(rows) != 3 || !matchesXiaomi(v.Fields, map[string]string{"home_infos": "select", "area_name_rule": "select", "advanced_options": "boolean"}) {
		return
	}
	var home Field
	auto := object{"advanced_options": false}
	for i, f := range v.Fields {
		if row := rows[i]; row["schema"] != nil || row["fields"] != nil {
			return
		}
		switch f.Name {
		case "home_infos":
			if !f.Multiple || !s.publicChoices(&f, rows[i]) {
				return
			}
			if len(f.Options) == 1 {
				f.Default = []string{f.Options[0].Value}
			}
			home = f
		case "area_name_rule":
			if f.Multiple {
				return
			}
			value, ok := resolveChoice(f, f.Default)
			if !ok {
				return
			}
			auto[f.Name] = value
		}
	}
	if home.Name == "" {
		return
	}
	if s.req.Agent {
		s.proposal = &agentStep{fields: []Field{home}, auto: auto}
	} else {
		// Browser compatibility mode still uses upstream option values. It
		// displays only homes and supplies the validated technical defaults.
		for _, f := range v.Fields {
			if f.Name == "home_infos" {
				v.Fields = []Field{f}
				break
			}
		}
		if s.remote != nil {
			s.remote.homes = home.Options
		}
		s.xiaomiAuto = auto
	}
}
