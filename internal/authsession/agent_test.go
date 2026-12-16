package authsession

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/availability/availabilitytest"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func TestAmbiguousMixedCredentialAndMalformedSelectorsStayPrivate(t *testing.T) {
	m := &Manager{}
	for _, unknown := range []object{
		{"name": "api_key", "type": "string", "default": "private"},
		{"name": "host", "type": "string", "selector": object{"text": object{"type": "password"}}},
		{"name": "host", "type": "string", "format": "password"},
		{"name": "host", "type": "string", "selector": object{"text": []any{}}},
		{"name": "new_vendor_option", "type": "string"},
		{"name": "__proto__", "type": "string"},
	} {
		s := &session{req: Request{Agent: true, Domain: "test"}, step: "user", translations: map[string]string{}}
		rows := []object{{"name": "port", "type": "integer"}, unknown}
		v := View{State: "waiting_user", Stage: "form", Fields: fields(rows)}
		m.describeForm(s, &v, rows)
		if s.proposal != nil {
			t.Fatal("mixed or unrecognized schema was offered to Agent")
		}
	}
}
func TestSensitiveTranslatedInstructionsRequireBrowser(t *testing.T) {
	for _, tc := range []struct{ field, value string }{
		{"data.host", "密码"},
		{"data_description.host", "请填写访问凭据"},
		{"title", "输入设备的令牌"},
		{"description", "Please enter an API key for {device}."},
		{"data.host", "輸入驗證碼"},
		{"menu_options.local", "输入本地密码"},
	} {
		t.Run(tc.field+tc.value, func(t *testing.T) {
			s := &session{req: Request{Agent: true, Domain: "demo", Language: "zh-Hans"}, step: "user", translations: map[string]string{"component.demo.config.step.user." + tc.field: tc.value}}
			m := &Manager{}
			if strings.HasPrefix(tc.field, "menu_options") {
				v := View{Options: []string{"local", "cloud"}}
				m.describeMenu(s, &v)
			} else {
				rows := []object{{"name": "host", "type": "string", "required": true}}
				v := View{Fields: fields(rows)}
				m.describeForm(s, &v, rows)
				if v.Fields[0].Type != "password" {
					t.Fatal("browser input is not masked")
				}
			}
			if s.proposal != nil {
				t.Fatal("credential request offered to Agent")
			}
		})
	}
}

func TestAgentMenuRequiresOfferedCurrentChoice(t *testing.T) {
	s := &session{req: Request{Agent: true, Domain: "demo", Language: "en"}, step: "user", translations: map[string]string{"component.demo.config.step.user.menu_options.local": "Use the local network"}}
	v := View{Options: []string{"local", "cloud"}}
	m := &Manager{}
	m.describeMenu(s, &v)
	if s.proposal == nil || s.proposal.menu[0].Value != "choice_1" || s.proposal.menu[0].Label != "Use the local network" {
		t.Fatal("missing translated menu")
	}
	s.proposal = nil
	v = View{Options: []string{"local", "reset_credentials"}}
	m.describeMenu(s, &v)
	if s.proposal != nil {
		t.Fatal("ambiguous menu was offered")
	}
}

func TestAgentFieldsOwnerRevisionAndBrowserBoundary(t *testing.T) {
	root := t.TempDir()
	phase := 0
	m := New(root, 41000, func(ctx context.Context, g, a string, args object) (any, error) {
		switch g + "/" + a {
		case "device/list":
			return []object{}, nil
		case "integration/search":
			return []object{}, nil
		case "integration/connect":
			phase++
			step := "user"
			fs := []object{{"name": "port", "type": "integer", "required": true}, {"name": "region", "type": "select", "options": object{"opaque-provider-id": "North"}, "required": true}}
			if phase == 2 {
				data := mapAt(args["data"])
				if data["port"] != float64(80) || data["region"] != "opaque-provider-id" {
					t.Fatal("wrong safe values")
				}
				step = "login"
				fs = []object{{"name": "name", "type": "string", "selector": object{"text": object{"type": "password"}}, "default": "DO_NOT_PUBLISH"}}
			}
			if err := config.WritePrivate(root, "flow-form-fixed.json", object{"fields": fs}); err != nil {
				t.Fatal(err)
			}
			return object{"flow_id": "fixed", "type": "form", "step_id": step, "schema_file": "private"}, config.NewError(3, "flow_input_required", "test")
		}
		t.Fatal(g, a)
		return nil, nil
	})
	defer m.Close()
	m.Translations = func(context.Context, string, string) engine.ConfigText {
		return engine.ConfigText{Labels: map[string]string{"component.demo.config.step.user.data.port": "Network port"}}
	}
	v, err := m.Create(t.Context(), "issuer", base, Request{Kind: "integration", Domain: "demo", Agent: true, Language: "en"})
	if err != nil || v.Status != "input_required" || len(v.Fields) != 2 || v.Fields[0].Label != "Network port" || v.AuthURL != "" {
		t.Fatal("missing sanitized prompt", err, v)
	}
	assertHidden(t, v, "opaque-provider-id")
	page, err := m.View("browser", v.SessionID)
	if err != nil || page.Stage != "agent_handoff" || len(page.Fields) != 0 {
		t.Fatal("browser exposed Agent form")
	}
	if _, err = m.Submit(t.Context(), "browser", v.SessionID, Input{Action: "submit", Revision: v.Revision, Data: object{"port": float64(80)}}); err == nil {
		t.Fatal("browser submitted an Agent step")
	}
	input := AgentInput{SessionID: v.SessionID, StepID: v.StepID, Revision: v.Revision, Data: object{"port": float64(80), "region": v.Fields[1].Options[0].Value}}
	for _, bad := range []object{{"port": float64(70000), "region": "choice_1"}, {"port": float64(80), "region": "opaque-provider-id"}, {"region": "choice_1"}, {"pin": "0000", "region": "choice_1", "port": float64(80)}} {
		x := input
		x.Data = bad
		if _, err = m.SubmitAgent(t.Context(), "issuer", x); err == nil {
			t.Fatal("bad values accepted")
		}
	}
	x := input
	x.Revision++
	if _, err = m.SubmitAgent(t.Context(), "issuer", x); err == nil {
		t.Fatal("stale revision accepted")
	}
	if _, err = m.SubmitAgent(t.Context(), "other", input); err == nil {
		t.Fatal("foreign owner")
	}
	if phase != 1 {
		t.Fatal("bad inputs reached the upstream")
	}
	v, err = m.SubmitAgent(t.Context(), "issuer", input)
	if err != nil || v.Status != "action_required" || v.AuthURL == "" {
		t.Fatal("sensitive prompt escaped", err, v)
	}
	assertHidden(t, v, "DO_NOT_PUBLISH", "password", "fields")
	if _, err = m.SubmitAgent(t.Context(), "issuer", input); err == nil {
		t.Fatal("sensitive step accepted")
	}
}

func TestFoldXiaomiLicenseAndRealHomesShape(t *testing.T) {
	root := t.TempDir()
	availabilitytest.Enable(t, root)
	license := "Synthetic licensing terms."
	hash := sha256.Sum256([]byte(license))
	commit := strings.Repeat("a", 40)
	phase := 0
	installed := false
	m := New(root, 41000, func(ctx context.Context, g, a string, args object) (any, error) {
		switch g + "/" + a {
		case "device/list":
			return []object{}, nil
		case "integration/search":
			return []object{{"domain": "xiaomi_home", "source": "community"}}, nil
		case "integration/install":
			if args["dry_run"] == true {
				return object{"commit": commit, "repository": "https://github.com/example/example", "license_url": "https://example.invalid/license", "license_text": license, "license_sha256": hex.EncodeToString(hash[:])}, nil
			}
			if args["yes"] != true || args["approved_commit"] != commit || args["approved_license_sha256"] != hex.EncodeToString(hash[:]) {
				t.Fatal("approval was not bound to preview")
			}
			installed = true
			return object{"installed": true}, nil
		case "integration/connect":
			if !installed {
				t.Fatal("flow before approval")
			}
			phase++
			data := mapAt(args["data"])
			var step string
			var rows []object
			switch phase {
			case 1:
				step = "eula"
				rows = []object{{"name": "eula", "type": "boolean"}}
			case 2:
				if data["eula"] != true {
					t.Fatal("EULA not accepted")
				}
				step = "auth_config"
				rows = []object{{"name": "cloud_server", "type": "select", "options": object{"cn": "Mainland", "de": "Europe"}}, {"name": "integration_language", "type": "select", "options": object{"zh-Hans": "中文"}}, {"name": "oauth_redirect_url", "type": "select", "options": []any{"http://homeassistant.local:8123"}}, {"name": "network_detect_config", "type": "boolean"}}
			case 3:
				if data["cloud_server"] != "de" || data["integration_language"] != "zh-Hans" || data["oauth_redirect_url"] != "http://homeassistant.local:8123" || data["network_detect_config"] != false {
					t.Fatal("wrong technical defaults")
				}
				if err := config.WritePrivate(root, "flow-auth-fixed.json", object{"url": "https://example.invalid/oauth?state=SYNTHETIC"}); err != nil {
					t.Fatal(err)
				}
				return object{"type": "external", "flow_id": "fixed", "step_id": "oauth"}, config.NewError(3, "flow_input_required", "test")
			case 4:
				step = "homes_select"
				rows = []object{{"name": "home_infos", "type": "multi_select", "required": true, "options": object{"internal_home": "My home [ 11 devices ]"}}, {"name": "area_name_rule", "type": "select", "options": object{"room": "Room"}, "default": "room"}, {"name": "advanced_options", "type": "boolean"}}
			case 5:
				if data["area_name_rule"] != "room" || data["advanced_options"] != false || data["home_infos"].([]any)[0] != "internal_home" {
					t.Fatal("wrong final choices")
				}
				return object{"entry_id": "account", "state": "loaded"}, nil
			default:
				t.Fatal("unexpected flow call", phase)
			}
			if err := config.WritePrivate(root, "flow-form-fixed.json", object{"fields": rows}); err != nil {
				t.Fatal(err)
			}
			return object{"flow_id": "fixed", "step_id": step, "type": "form", "schema_file": "private", "errors": object{"base": ""}}, config.NewError(3, "flow_input_required", "test")
		}
		t.Fatal(g, a)
		return nil, nil
	})
	defer m.Close()
	m.Translations = func(context.Context, string, string) engine.ConfigText {
		return engine.ConfigText{Labels: map[string]string{}}
	}
	p, err := m.Create(t.Context(), "owner", base, Request{Kind: "integration", Domain: "xiaomi_home", Agent: true, Language: "zh-Hans"})
	if err != nil || p.Status != "action_required" {
		t.Fatal(err, p)
	}
	v, err := m.View("browser", p.SessionID)
	if err != nil || v.Stage != "xiaomi_login" || v.CloudServer != "cn" || v.License == nil || v.License.SHA == "" || installed {
		t.Fatal("missing one-screen preview", v, err)
	}
	v = submit(t, m, p.SessionID, v.Revision, "login", object{"cloud_server": "de"})
	if v.Stage != "oauth" || phase != 3 {
		t.Fatal("technical forms escaped", v.Stage, phase)
	}
	p, err = m.Poll(t.Context(), "owner", p.SessionID)
	if err != nil || p.Status != "input_required" || len(p.Fields) != 1 || p.Fields[0].Options[0].Label != "My home [ 11 devices ]" {
		t.Fatal("missing homes", p, err)
	}
	assertHidden(t, p, "internal_home", "area_name_rule", "advanced_options", "SYNTHETIC")
	v, _ = m.View("browser", p.SessionID)
	if v.Stage != "agent_handoff" || len(v.Fields) != 0 {
		t.Fatal("homes stayed in browser")
	}
	p, err = m.SubmitAgent(t.Context(), "owner", AgentInput{p.SessionID, p.StepID, p.Revision, object{"home_infos": []any{p.Fields[0].Options[0].Value}}})
	if err != nil || p.Status != "completed" {
		t.Fatal(err, p)
	}
}
