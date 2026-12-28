package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestUnbindAliasUsesConnectorChecks(t *testing.T) {
	for _, flags := range []string{"--target local", "--target local --dry-run", "--target local --force --yes"} {
		cmd := "unbind " + flags
		alias, err := parse(strings.Fields(cmd), nil)
		canonical, wantErr := parse(strings.Fields("connector "+cmd), nil)
		if err != nil || wantErr != nil || !reflect.DeepEqual(alias, canonical) {
			t.Fatal(cmd, err, wantErr)
		}
	}
	for _, bad := range []string{"device unbind", "unbind", "unbind --yes", "unbind --dry-run", "unbind --target remote --yes"} {
		if _, err := parse(strings.Fields(bad), nil); err == nil {
			t.Fatal("unsafe shortcut", bad)
		}
	}
}

func TestInstallOptionsAndReadyProbe(t *testing.T) {
	for _, cmd := range []string{"agent install --client codex", "agent uninstall --client claude", "mcp config --client generic"} {
		if _, err := parse(strings.Fields(cmd), nil); err != nil {
			t.Fatal(cmd, err)
		}
	}
	if _, err := parse(strings.Fields("status --client codex"), nil); err == nil || !strings.Contains(err.Error(), "agent install") {
		t.Fatal(err)
	}
	if _, err := parse(strings.Fields("status --require-ready"), nil); err == nil {
		t.Fatal("unexpected ready flag")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/doctor" {
			t.Errorf("unexpected probe %s", r.URL.Path)
		}
		io.WriteString(w, `{"ok":true,"data":{"engine":{"managed":true},"pool":{"ready":false},"runtime_recovery_pending":false,"checks":{"control_api":"ready","engine_api":"ready"}}}`)
	}))
	defer server.Close()
	root := t.TempDir()
	t.Setenv("SEENZUS_GATEWAY_HOME", root)
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
	if err := config.Init(root, config.Settings{Listen: server.Listener.Addr().String(), EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	if err := config.ChangeTarget(root, "add", "other", "https://example.invalid", "fixture"); err != nil {
		t.Fatal(err)
	}
	if err := config.ChangeTarget(root, "use", "other", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := parse(strings.Fields("doctor --require-ready --target other"), nil); err == nil {
		t.Fatal("accepted remote readiness")
	}
	ready, err := parse(strings.Fields("doctor --require-ready"), nil)
	if err != nil || ready.target != "local" {
		t.Fatal("readiness did not pin local", err)
	}
	if res, exit := execute(t.Context(), ready, strings.NewReader(""), io.Discard, false); exit != 4 || res.Error.Code != "startup_pending" {
		t.Fatal("wrong target", exit, res.Error)
	}
	for _, flag := range []string{"", "--require-ready"} {
		v, err := parse(strings.Fields("doctor --target local --json "+flag), nil)
		if err != nil || len(v.args) != 0 {
			t.Fatal(err, v.args)
		}
		res, exit := execute(t.Context(), v, strings.NewReader(""), io.Discard, false)
		if flag == "" && (!res.OK || exit != 0) || flag != "" && (exit != 4 || res.Error == nil || res.Error.Code != "startup_pending") {
			t.Fatal(flag, res, exit)
		}
	}
}

func TestCLIControlResponseLost(t *testing.T) {
	for _, code := range []string{"engine_unavailable", "timeout", "unavailable", "readback_timeout", "manual_action_required"} {
		t.Run(code, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("SEENZUS_GATEWAY_HOME", root)
			t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/device/call" {
					t.Error("wrong request", r.URL.Path)
				}
				calls.Add(1)
				if code == "unavailable" {
					panic(http.ErrAbortHandler)
				}
				exit, advice := "4", "Check the target and retry when the gateway is ready."
				if code == "manual_action_required" {
					exit, advice = "3", "Do not retry or use another command."
				}
				w.Header().Set("X-seenzus-gateway-Exit", exit)
				w.WriteHeader(503)
				json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": map[string]any{"code": code, "message": "fixture", "suggestion": advice}})
			}))
			defer server.Close()
			if err := config.Init(root, config.Settings{Listen: server.Listener.Addr().String(), EnginePort: 2, BrokerPort: 3}); err != nil {
				t.Fatal(err)
			}
			v, err := parse(strings.Fields("device call lamp switch.turn_on --target local --json"), nil)
			if err != nil {
				t.Fatal(err)
			}
			res, exit := execute(t.Context(), v, strings.NewReader(""), io.Discard, false)
			if calls.Load() != 1 || res.Error == nil || res.Error.Code != code || strings.Contains(res.Error.Suggestion, "retry when") {
				t.Fatal(calls.Load(), res.Error)
			}
			if code == "manual_action_required" {
				if exit != 3 || !strings.Contains(res.Error.Suggestion, "Do not retry") {
					t.Fatal(res.Error)
				}
			} else if exit != 4 || !strings.Contains(res.Error.Suggestion, "Never automatically retry") {
				t.Fatal(res.Error)
			}
		})
	}
}

func TestLegacyUnbindRequiresConsent(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SEENZUS_GATEWAY_HOME", root)
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/connector/status" {
			io.WriteString(w, `{"ok":true,"data":{"bound":true,"bridge_id":"fixture"}}`)
			return
		}
		var args map[string]any
		if r.URL.Path != "/v1/connector/unbind" || json.NewDecoder(r.Body).Decode(&args) != nil || args["yes"] != true || args["bridge_id"] != "fixture" {
			t.Error("missing confirmation")
		}
		writes.Add(1)
		io.WriteString(w, `{"ok":true,"data":{"bound":false}}`)
	}))
	defer server.Close()
	if err := config.Init(root, config.Settings{Listen: server.Listener.Addr().String(), EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	for i, cmd := range []string{"unbind --target local", "connector unbind --target local", "unbind --target local --yes"} {
		v, err := parse(strings.Fields(cmd), nil)
		if err != nil {
			t.Fatal(err)
		}
		res, exit := execute(t.Context(), v, strings.NewReader(""), io.Discard, i == 1)
		if i < 2 && (exit != 3 || res.Error.Code != "confirmation_required" || writes.Load() != 0) || i == 2 && (exit != 0 || writes.Load() != 1) {
			t.Fatal(cmd, res.Error, writes.Load())
		}
	}
}

func TestConnectorForceUnbind(t *testing.T) {
	for _, argv := range []string{"connector status --force", "connector bind seenzus --force", "connector unbind --force=true", "connector unbind --stdin", "connector unbind --manual"} {
		if _, err := parse(strings.Fields(argv), strings.NewReader(`{"force":true}`)); err == nil {
			t.Fatal("accepted", argv)
		}
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/connector/status" {
			_, _ = io.WriteString(w, `{"ok":true,"data":{"bound":true}}`)
			return
		}
		var args map[string]any
		if r.URL.Path != "/v1/connector/unbind" || json.NewDecoder(r.Body).Decode(&args) != nil || args["force"] != true || (args["dry_run"] != true && args["yes"] != true) {
			t.Error("invalid CLI unbind request")
		}
		calls.Add(1)
		_, _ = io.WriteString(w, `{"ok":true,"data":{"local_only":true}}`)
	}))
	defer server.Close()
	root := t.TempDir()
	t.Setenv("SEENZUS_GATEWAY_HOME", root)
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
	if err := config.Init(root, config.Settings{Listen: server.Listener.Addr().String(), EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		flags     string
		exit      int
		wantCalls int32
	}{{"--read-only", 3, 0}, {"", 3, 0}, {"--dry-run", 0, 1}, {"--yes", 0, 2}} {
		v, err := parse(strings.Fields("connector unbind seenzus --force --target local --json "+tc.flags), strings.NewReader(""))
		if err != nil || !v.jsonOut {
			t.Fatal("CLI parse", err)
		}
		res, exit := execute(t.Context(), v, strings.NewReader(""), io.Discard, false)
		if tc.flags == "--yes" && len(res.Warnings) != 1 {
			t.Fatal("missing unsynced cloud warning")
		}
		if exit != tc.exit || calls.Load() != tc.wantCalls || exit == 0 && res.Data.(map[string]any)["local_only"] != true {
			t.Fatalf("exit %d and %d calls for %q", exit, calls.Load(), tc.flags)
		}
	}
}

func TestCloudUnbindConfirmationAndLanguage(t *testing.T) {
	for lang, want := range map[string][]string{
		"zh-Hans": {"删除 seenzus 云端数据源", "委托已撤销", "云端数据源尚未同步删除，请稍后在 seenzus App 中手动移除"},
		"en":      {"Remove this source", "delegation was revoked", "Cloud deletion was not synced"},
	} {
		t.Run(lang, func(t *testing.T) {
			root := t.TempDir()
			t.Setenv("SEENZUS_GATEWAY_HOME", root)
			t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
			id := strings.Repeat("a", 64)
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/connector/status" {
					_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"unbind_supported": true, "bridge_id": "fixture", "binding_id": id}})
					return
				}
				var args map[string]any
				if r.URL.Path != "/v1/connector/unbind" || json.NewDecoder(r.Body).Decode(&args) != nil || args["bridge_id"] != "fixture" || args["binding_id"] != id || args["yes"] != true {
					t.Error("missing preconditions")
				}
				calls.Add(1)
				if args["force"] == true {
					_, _ = io.WriteString(w, `{"ok":true,"data":{"local_only":true}}`)
					return
				}
				w.Header().Set("X-seenzus-gateway-Exit", "3")
				w.WriteHeader(403)
				_, _ = io.WriteString(w, `{"ok":false,"error":{"code":"insufficient_permission","message":"Permission denied or the pairing delegation was revoked."}}`)
			}))
			defer server.Close()
			if err := config.Init(root, config.Settings{Language: lang, Listen: server.Listener.Addr().String(), EnginePort: 2, BrokerPort: 3}); err != nil {
				t.Fatal(err)
			}
			for i, flags := range []string{"", "--yes", "--force --yes"} {
				v, err := parse(strings.Fields("connector unbind --json "+flags), strings.NewReader(""))
				if err != nil {
					t.Fatal(err)
				}
				env, code := execute(t.Context(), v, strings.NewReader(""), io.Discard, false)
				if calls.Load() != int32(i) || i < 2 && (code == 0 || env.Error == nil || !strings.Contains(env.Error.Message, want[i])) ||
					i == 2 && (code != 0 || len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], want[i])) {
					t.Fatalf("wrong CLI confirmation or language at step %d", i)
				}
			}
		})
	}
}

func TestCLIInputPolicy(t *testing.T) {
	v, err := parse([]string{"device", "call", "switch.test", "turn_on", "--stdin", "--dry-run"}, strings.NewReader(`{"yes":true,"target":"other","read_only":false,"data":{"transition":2}}`))
	if err != nil || v.args["dry_run"] != true || v.args["service"] != "turn_on" {
		t.Fatal("invalid device invocation", err)
	}
	for _, key := range []string{"yes", "target", "read_only"} {
		if _, exists := v.args[key]; exists {
			t.Fatal("input overrides policy", key)
		}
	}
	for _, argv := range [][]string{{"connector", "bind", "--password", "example"}, {"status", "--json=true"}, {"status", "--stdin", "--data-file", "x"}, {"device", "list", "--limit", "-1"}} {
		if _, err := parse(argv, strings.NewReader("{}")); err == nil {
			t.Fatal("accepted invalid input", argv[0])
		}
	}
	for _, input := range []string{"[]", "{} {}", "null", strings.Repeat("a", (1<<20)+1)} {
		if _, err := readObject(strings.NewReader(input)); err == nil {
			t.Fatal("accepted malformed input")
		}
	}
	for _, c := range [][]string{{"integration", "ls"}, {"integration", "rm", "x"}} {
		v, err := parse(c, strings.NewReader(""))
		if err != nil || v.cmd.Action == c[1] {
			t.Fatal("alias resolution failed")
		}
	}
	b, err := json.Marshal(schema())
	if err != nil || strings.Contains(string(b), `"action":"ls"`) || strings.Contains(string(b), `"action":"rm"`) {
		t.Fatal("machine schema exposes aliases")
	}
}

func TestMissingOrReadOnlyBeforeIO(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		exit int
	}{{[]string{"device", "get"}, 2}, {[]string{"device", "call", "switch.test", "turn_on", "--read-only"}, 3}} {
		v, err := parse(tc.argv, strings.NewReader(""))
		if err != nil {
			t.Fatal(err)
		}
		res, code := execute(context.Background(), v, strings.NewReader(""), io.Discard, false)
		if code != tc.exit || res.OK || res.Error == nil {
			t.Fatal("unexpected envelope", code)
		}
	}
}

func TestRelayEnvironmentFlags(t *testing.T) {
	for _, env := range []string{"cn", "global"} {
		v, err := parse([]string{"connector", "bind", "seenzus", "--mode", "relay", "--environment", env, "--callback-scope", "local"}, strings.NewReader(""))
		if err != nil || v.args["kind"] != "seenzus" || v.args["mode"] != "relay" || v.args["environment"] != env || v.args["callback_scope"] != "local" {
			t.Fatal("relay flags", env, err)
		}
	}
}

func TestCustomEnvironmentOnlyForLocalPairing(t *testing.T) {
	t.Setenv("SEENZUS_GATEWAY_CUSTOM_ENVIRONMENT", "staging-lab")
	for _, tc := range []struct {
		options     string
		local, want bool
	}{
		{"--environment custom --api-base https://example.invalid/api/seenzus", true, true},
		{"--environment custom --api-base https://example.invalid/api/seenzus", false, false},
		{"--environment custom", true, false},
		{"--api-base https://example.invalid/api/seenzus", true, false},
		{"--environment cn", true, false},
		{"--environment global", true, false},
	} {
		v, err := parse(strings.Fields("connector bind seenzus --mode relay --stdin "+tc.options),
			strings.NewReader(`{"custom_environment":"untrusted"}`))
		if err != nil {
			t.Fatal(err)
		}
		setPairingLabel(v, tc.local)
		label, ok := v.args["custom_environment"]
		if ok != tc.want || ok && label != "staging-lab" {
			t.Fatal(tc, label)
		}
	}
}
