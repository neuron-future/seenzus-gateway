package authsession

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/neuron-future/seenzus-gateway/internal/adapter/xiaomi"
	"github.com/neuron-future/seenzus-gateway/internal/availability/availabilitytest"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

// Exercise the installed integration's forms and progress link through flow.Run.
func TestRemoteXiaomiProgress(t *testing.T) {
	for _, tc := range []struct {
		name, language string
		reject         bool
	}{
		{"zh-Hans", "zh-Hans", false},
		{"en", "en", false},
		{"unknown-default", "client_id", true},
		{"suggested-value", "en", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const state = "0123456789abcdef0123456789abcdef"
			const redirect = "http://homeassistant.local:8123"
			const login = "https://account.xiaomi.com/oauth2/authorize?redirect_uri=http%3A%2F%2Fhomeassistant.local%3A8123%2Fapi%2Fwebhook%2F12345&client_id=123&response_type=code&device_id=ha.456&state=" + state + "&skip_confirm=False"
			var posts, callbacks, readbacks atomic.Int32
			var up websocket.Upgrader
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/webhook/12345" {
					if r.URL.Query().Get("state") != state || r.URL.Query().Get("code") != "test" {
						t.Error("invalid callback")
					}
					callbacks.Add(1)
					return
				}
				if r.URL.Path == "/api/websocket" {
					conn, err := up.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					var msg object
					if conn.WriteJSON(object{"type": "auth_required"}) != nil || conn.ReadJSON(&msg) != nil || msg["access_token"] != "test-only" ||
						conn.WriteJSON(object{"type": "auth_ok"}) != nil || conn.ReadJSON(&msg) != nil || msg["type"] != "config_entries/get" || posts.Load() != 4 {
						t.Error("unexpected registry request")
						return
					}
					if err := conn.WriteJSON(object{"type": "result", "id": msg["id"], "success": true, "result": []object{{"entry_id": "entry", "domain": "xiaomi_home", "state": "loaded"}}}); err != nil {
						t.Error(err)
					}
					return
				}
				if r.URL.Path != "/api/config/config_entries/flow" && r.URL.Path != "/api/config/config_entries/flow/fixture" {
					t.Error("unexpected flow path")
					http.NotFound(w, r)
					return
				}
				if r.Method == "POST" {
					var data object
					if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
						t.Error(err)
					}
					switch posts.Add(1) {
					case 1:
						if data["handler"] != "xiaomi_home" {
							t.Error("wrong handler")
						}
					case 2:
						if data["eula"] != true {
							t.Error("wrong consent")
						}
					case 3:
						if data["cloud_server"] != "cn" || data["oauth_redirect_url"] != redirect || data["integration_language"] != "zh-Hans" || data["network_detect_config"] != false {
							t.Error("wrong auth config")
						}
					case 4:
						choices, _ := data["home_infos"].([]any)
						if len(choices) != 1 || choices[0] != "private_id" || data["area_name_rule"] != "room" || data["advanced_options"] != false {
							t.Error("wrong home selection")
						}
					default:
						t.Error("extra submission")
					}
				}
				page := object{"type": "form", "flow_id": "fixture", "errors": object{"base": ""}, "last_step": false}
				switch posts.Load() {
				case 1:
					page["step_id"] = "eula"
					page["data_schema"] = []object{{"name": "eula", "type": "boolean", "required": true, "default": false}}
				case 2:
					page["step_id"] = "auth_config"
					page["description_placeholders"] = object{"oauth_redirect_url": redirect}
					lang := object{"name": "integration_language", "type": "select", "required": true, "default": tc.language, "options": [][]string{{"en", "English"}, {"zh-Hans", "中文"}}}
					if tc.name == "unknown-default" {
						lang["options"] = append(lang["options"].([][]string), []string{tc.language, "Unknown"})
					}
					if tc.name == "suggested-value" {
						lang["suggested_value"] = "en"
					}
					page["data_schema"] = []object{
						{"name": "cloud_server", "type": "select", "required": true, "default": "cn", "options": [][]string{{"cn", "China"}, {"de", "Europe"}, {"i2", "India"}, {"ru", "Russia"}, {"sg", "Singapore"}, {"us", "USA"}}},
						lang,
						{"name": "oauth_redirect_url", "type": "select", "required": true, "default": redirect, "options": []string{redirect}},
						{"name": "network_detect_config", "type": "boolean", "required": true, "default": false},
					}
				case 3:
					if callbacks.Load() == 0 {
						page = object{"type": "progress", "step_id": "oauth", "flow_id": "fixture", "progress_action": "oauth", "description_placeholders": object{"link_left": "<a href=\"" + login + "\" target=\"_blank\">", "link_right": "</a>"}}
					} else if readbacks.Add(1) == 1 {
						page = object{"type": "progress_done", "flow_id": "fixture", "next_step_id": "homes_select"}
					} else {
						page["step_id"] = "homes_select"
						page["description_placeholders"] = object{"nick_name": "fixture"}
						page["data_schema"] = []object{
							{"name": "home_infos", "type": "multi_select", "required": true, "options": object{"private_id": "Home"}},
							{"name": "area_name_rule", "type": "select", "required": true, "options": [][]string{{"room", "Room"}}, "default": "room"},
							{"name": "advanced_options", "type": "boolean", "required": true, "default": false},
						}
					}
				case 4:
					page = object{"type": "create_entry", "flow_id": "fixture", "result": object{"entry_id": "entry"}}
				}
				if err := json.NewEncoder(w).Encode(page); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			root := t.TempDir()
			availabilitytest.Enable(t, root)
			dir := filepath.Join(root, "engine", "custom_components", "xiaomi_home")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"domain":"xiaomi_home","config_flow":true}`), 0600); err != nil {
				t.Fatal(err)
			}
			if err := config.WritePrivate(root, "engine.json", object{"token": "test-only"}); err != nil {
				t.Fatal(err)
			}
			port := server.Listener.Addr().(*net.TCPAddr).Port
			client := engine.New(root, "", port, 0)
			m := New(root, port, func(ctx context.Context, group, action string, args object) (any, error) {
				switch group + "/" + action {
				case "device/list":
					return []object{}, nil
				case "integration/search":
					return []object{{"domain": "xiaomi_home", "source": "community"}}, nil
				case "integration/connect":
					return flow.RunWithPackageCheck(ctx, client, action, args, verifiedFixture)
				}
				t.Error("unexpected request", group, action)
				return nil, invalid()
			})
			defer m.Close()
			m.startRelay = func(*xiaomi.Window) {}
			m.Translations = func(context.Context, string, string) engine.ConfigText {
				const k = "component.xiaomi_home.config.step.auth_config.description"
				return engine.ConfigText{Labels: map[string]string{k: "### 登录地区\n### OAuth2 认证跳转地址"}, Alternate: map[string]string{k: "### Login Region"}}
			}
			if _, err := startRemote(t, m, object{"owner": "fixture", "domain": "xiaomi_home", "language": "zh-Hans"}); err != nil {
				t.Fatal(err)
			}
			v := awaitRemote(t, m, "select")
			if v["revision"] != 2 || mapAt(v["step"])["field"] != "region" || mapAt(v["step"])["multiple"] != false || len(mapAt(v["step"])["options"].([]object)) != 6 {
				t.Fatal("expected revision 2 region")
			}
			v = remoteCall(t, m, "submit", v, object{"region": "cn"}, true)
			if v["revision"] != 3 || mapAt(v["step"])["kind"] != "waiting" {
				t.Fatal("expected revision 3 waiting")
			}
			deadline := time.After(5 * time.Second)
			for mapAt(v["step"])["kind"] == "waiting" {
				select {
				case <-m.Changes():
				case <-deadline:
					t.Fatal("no OAuth result")
				}
				v = remoteCall(t, m, "status", nil, nil, true)
			}
			step := mapAt(v["step"])
			if tc.reject {
				if v["revision"] != 4 || step["kind"] != "failed" || step["code"] != "unsupported_step" || posts.Load() != 3 || callbacks.Load() != 0 {
					t.Fatal("private preset reflected")
				}
				checkRemoteSnapshot(t, v, state, login)
				return
			}
			if v["revision"] != 4 || step["kind"] != "oauth" || step["url"] != login {
				t.Fatalf("after region and waiting: revision=%v kind=%v code=%v detail=%v posts=%d", v["revision"], step["kind"], step["code"], step["detail"], posts.Load())
			}
			remoteCall(t, m, "callback", v, object{"state": "wrong", "code": "test"}, false)
			remoteCall(t, m, "callback", v, object{"state": state, "code": "test"}, true)
			v = awaitRemote(t, m, "select")
			checkRemoteSnapshot(t, v, "private_id", state)
			remoteCall(t, m, "submit", v, object{"home_infos": []any{"home-0"}}, true)
			awaitRemote(t, m, "done")
			if callbacks.Load() != 1 || posts.Load() != 4 {
				t.Fatal("unexpected callback or form count")
			}
		})
	}
}

// Identical text from any other source must still block reflection.
func TestRemoteXiaomiPresetScope(t *testing.T) {
	for _, tc := range []string{"other-domain", "no-consent", "after-login", "submitted", "extra-field", "masked", "translated-secret", "string", "suggested", "nested", "previous"} {
		t.Run(tc, func(t *testing.T) {
			s := &session{req: Request{Domain: "xiaomi_home", Kind: "integration", Operation: "connect"}, remote: &remoteSession{}, xiaomiConsent: true, schemaExact: true, step: "eula"}
			row := object{"name": "eula", "type": "boolean", "required": true, "default": false}
			rows := []object{row}
			switch tc {
			case "other-domain":
				s.req.Domain = "other"
			case "no-consent":
				s.xiaomiConsent = false
			case "after-login":
				s.oauthEpoch = 1
			case "submitted":
				s.remote.submitted = true
			case "extra-field":
				rows = append(rows, object{"name": "extra", "type": "text"})
			case "masked":
				row["secret"] = true
			case "translated-secret":
				s.otherLanguage = map[string]string{"component.xiaomi_home.config.step.eula.data.eula": "Password"}
			case "string":
				row["default"] = "false"
			case "suggested":
				row["suggested_value"] = false
			case "nested":
				row["description"] = object{"suggested_value": false}
			case "previous":
				if !s.remote.rememberValues(map[string]struct{}{"false": {}}) {
					t.Fatal("input not recorded")
				}
			}
			if !s.rememberPresets(rows, View{Fields: remoteFields(rows)}) || !s.remote.echoesInput("skip_confirm=False") {
				t.Fatal("private value no longer protected")
			}
		})
	}
}
