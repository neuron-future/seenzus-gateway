package authsession

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/adapter/xiaomi"
	"github.com/neuron-future/seenzus-gateway/internal/availability/availabilitytest"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

func startRemote(t *testing.T, m *Manager, body object) (object, error) {
	t.Helper()
	m.backgroundGate.Lock()
	defer m.backgroundGate.Unlock()
	return m.RemoteAuth(t.Context(), t.Context(), "start", "fixture", body)
}

func TestRemoteStartLanguage(t *testing.T) {
	for _, tc := range []struct{ fallback, requested, want string }{
		{"", "", "en"}, {"zh-Hans", "", "zh-Hans"},
		{"en", "zh-Hans", "zh-Hans"}, {"zh-Hans", "en", "en"},
	} {
		t.Run(tc.fallback+"-"+tc.requested, func(t *testing.T) {
			m := remoteFixture(t, func(object) (any, error) {
				return object{"type": "form", "flow_id": "fixture", "step_id": "login", "fields": []object{{"name": "account", "type": "string"}}}, nil
			})
			m.DefaultLanguage = tc.fallback
			body := object{"owner": "fixture", "domain": "midea"}
			if tc.requested != "" {
				body["language"] = tc.requested
			}
			if _, err := startRemote(t, m, body); err != nil {
				t.Fatal(err)
			}
			current := awaitRemote(t, m, "form")
			for _, lang := range []string{"zh-Hans", "en"} {
				body["language"] = lang
				v, err := startRemote(t, m, body)
				if err != nil || !reflect.DeepEqual(v, current) || m.remoteFor(t.Context(), "fixture").req.Language != tc.want {
					t.Fatal("start changed the existing snapshot or language", err)
				}
			}
			for _, val := range []any{"", "zh", "zh-CN", " zh-Hans ", "en ", "EN", nil, 123, true, []any{}, object{}} {
				body["language"] = val
				requireInvalidStart(t, m, body)
			}
			for _, bad := range []object{
				{"owner": "fixture", "domain": "midea", "extra": "en"},
				{"owner": "fixture", "domain": "midea", "language": "en", "extra": nil},
				{"domain": "midea", "language": "en"},
				{"owner": "fixture", "language": "en"},
				{"owner": "other", "domain": "midea"},
			} {
				requireInvalidStart(t, m, bad)
			}
		})
	}
}

func requireInvalidStart(t *testing.T, m *Manager, body object) {
	t.Helper()
	v, err := startRemote(t, m, body)
	var f *config.Fault
	if v != nil || !errors.As(err, &f) || f.Code != "invalid_authorization" {
		t.Fatalf("expected invalid start for %#v, got %v", body, err)
	}
}

func TestRemoteLicenseNotice(t *testing.T) {
	const raw = "  Original terms\r\n# Title\n---\n正文\n "
	for _, tc := range []struct {
		lang       string
		restricted bool
		notice     string
	}{
		{"en", false, "Review the terms in the original upstream license before installation."},
		{"en", true, "This integration has non-commercial or personal-use restrictions. Review the original license."},
		{"zh-Hans", false, "安装前请先阅读下方原始上游许可条款。"},
		{"zh-Hans", true, "此集成包含非商业或仅限个人使用限制，请先阅读下方原始许可条款。"},
	} {
		license := &License{Text: raw, Noncommercial: tc.restricted, Notice: "ignored"}
		s := &session{req: Request{Language: tc.lang}, remote: &remoteSession{}, view: View{Stage: "license", License: license}}
		if step := s.remoteStep(); step["kind"] != "license" || step["text"] != tc.notice+"\n"+raw {
			t.Fatal("wrong notice or altered upstream terms", tc)
		}
		license.Text = strings.Repeat("a", 16000-len([]rune(tc.notice))-1-2) + "😀"
		if s.remoteStep() == nil {
			t.Fatal("rejected 16000 UTF-16 units")
		}
		license.Text += " "
		if s.remoteStep() != nil {
			t.Fatal("oversized notice and license accepted")
		}
		license.Text = raw
		s.remote.inputs = map[string]struct{}{normalizedInput("Original terms"): {}}
		if s.remoteStep() != nil {
			t.Fatal("echoed input in license")
		}
	}
}

func TestRemoteXiaomiLanguageAndFold(t *testing.T) {
	for _, tc := range []struct {
		name       string
		eula, auth any
		posts      int32
	}{
		{"empty", "", "", 3},
		{"code", "eula_not_agree", "", 1},
		{"text", "", "something failed", 2},
		{"number", "", 123, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const original = "  Original terms\r\n# License\n---\n"
			sum := sha256.Sum256([]byte(original))
			digest := hex.EncodeToString(sum[:])
			commit := strings.Repeat("b", 40)
			login := "https://account.xiaomi.com/oauth2/authorize?" + url.Values{
				"state": {"synthetic-return-state"}, "redirect_uri": {"http://homeassistant.local:8123/api/webhook/fixture"}, "response_type": {"code"},
			}.Encode()
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
							t.Error("missing EULA acceptance")
						}
					case 3:
						if data["integration_language"] != "zh-Hans" || data["cloud_server"] != "cn" || data["network_detect_config"] != false || data["oauth_redirect_url"] != "http://homeassistant.local:8123" {
							t.Error("wrong Xiaomi auth_config submission")
						}
					default:
						t.Error("unexpected submission")
					}
				}
				page := object{"type": "form", "flow_id": "fixture"}
				switch posts.Load() {
				case 1:
					page["step_id"], page["errors"] = "eula", object{"base": tc.eula}
					page["data_schema"] = []object{{"name": "eula", "type": "boolean"}}
				case 2:
					page["step_id"], page["errors"] = "auth_config", object{"base": tc.auth}
					page["data_schema"] = []object{
						{"name": "cloud_server", "type": "select", "options": []string{"cn", "us"}},
						{"name": "integration_language", "type": "select", "options": []string{"en", "zh-Hans"}},
						{"name": "oauth_redirect_url", "type": "select", "options": []string{"http://homeassistant.local:8123"}},
						{"name": "network_detect_config", "type": "boolean"},
					}
				case 3:
					page["type"], page["step_id"], page["url"] = "external", "oauth", login
				}
				if err := json.NewEncoder(w).Encode(page); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			root := t.TempDir()
			availabilitytest.Enable(t, root)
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
				case "integration/install":
					if args["dry_run"] == true {
						return object{"license_url": "https://example.invalid/license", "license_text": original, "noncommercial": true, "commit": commit, "license_sha256": digest}, nil
					}
					if args["approved_license_sha256"] != digest || args["approved_commit"] != commit || args["yes"] != true {
						t.Error("unpinned approval")
					}
					return object{"installed": true}, nil
				case "integration/connect":
					return flow.RunWithPackageCheck(ctx, client, action, args, verifiedFixture)
				}
				t.Error("unexpected call", group, action)
				return nil, invalid()
			})
			defer m.Close()
			m.startRelay = func(*xiaomi.Window) {}
			if _, err := startRemote(t, m, object{"owner": "fixture", "domain": "xiaomi_home", "language": "zh-Hans"}); err != nil {
				t.Fatal(err)
			}
			v := awaitRemote(t, m, "license")
			if mapAt(v["step"])["text"] != "此集成包含非商业或仅限个人使用限制，请先阅读下方原始许可条款。\n"+original {
				t.Fatal("wrong license preview")
			}
			remoteCall(t, m, "submit", v, object{"accepted": true}, true)
			v = awaitRemote(t, m, "select")
			regions := mapAt(v["step"])["options"].([]object)
			if len(regions) != 6 || regions[0]["name"] != "中国大陆" || regions[5]["name"] != "美国" {
				t.Fatal("expected Chinese regions")
			}
			remoteCall(t, m, "submit", v, object{"region": "cn"}, true)
			if tc.posts == 3 {
				if mapAt(awaitRemote(t, m, "oauth")["step"])["url"] != login {
					t.Fatal("wrong OAuth URL")
				}
			} else if mapAt(awaitRemote(t, m, "form")["step"])["error"] != "请核对输入后重试。" {
				t.Fatal("missing safe localized error")
			}
			if posts.Load() != tc.posts {
				t.Fatal("unexpected number of submissions", posts.Load())
			}
		})
	}
}
