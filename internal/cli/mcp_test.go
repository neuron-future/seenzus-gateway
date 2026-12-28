package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestConfigForFourClients(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SEENZUS_GATEWAY_AGENT_TOKEN", "test-secret-value")
	t.Setenv("SEENZUS_GATEWAY_MCP_URL", "http://127.0.0.1:3719/mcp")
	for _, client := range []string{"codex", "claude", "cursor", "generic"} {
		for _, transport := range []string{"http", "stdio"} {
			v, err := parse([]string{"mcp", "config", "--client", client, "--transport", transport, "--read-only"}, strings.NewReader(""))
			if err != nil {
				t.Fatal(err)
			}
			var out, diag bytes.Buffer
			if err := printMCPConfig(root, v, &out, &diag); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out.String()+diag.String(), "test-secret-value") {
				t.Fatal("secret in setup")
			}
			if client == "codex" {
				if !strings.HasPrefix(out.String(), "[mcp_servers.seenzus-gateway]") {
					t.Fatal("bad TOML")
				}
			} else {
				var m map[string]map[string]map[string]any
				if json.Unmarshal(out.Bytes(), &m) != nil || m["mcpServers"]["seenzus-gateway"] == nil {
					t.Fatal("bad client JSON")
				}
			}
			if transport == "http" {
				if !strings.Contains(out.String(), "http://127.0.0.1:3719/mcp") || !strings.Contains(out.String(), "SEENZUS_GATEWAY_AGENT_TOKEN") || !strings.Contains(out.String(), "X-seenzus-gateway-Read-Only") {
					t.Fatal("missing endpoint policy")
				}
			} else if !strings.Contains(out.String(), "--read-only") {
				t.Fatal("missing stdio policy")
			}
		}
	}
}
func TestStdioResolvedTargetMode(t *testing.T) {
	t.Setenv("SEENZUS_GATEWAY_AGENT_TOKEN", "")
	t.Setenv("SEENZUS_GATEWAY_MCP_URL", "")
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
	root := t.TempDir()
	t.Setenv("SEENZUS_GATEWAY_HOME", root)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := "local"
		if r.Header.Get("X-Seenzus-Gateway-Remote-Target") == "1" {
			target = "remote"
			if r.Header.Get("X-Seenzus-Gateway-Read-Only") != "1" {
				t.Error("unrestricted remote target")
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"structuredContent": map[string]any{"target_mode": target}}})
	}))
	defer server.Close()
	if err := config.Init(root, config.Settings{Listen: server.Listener.Addr().String(), EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	if err := config.ChangeTarget(root, "add", "other", server.URL, "fixture"); err != nil {
		t.Fatal(err)
	}
	if err := config.ChangeTarget(root, "use", "other", "", ""); err != nil {
		t.Fatal(err)
	}
	for flags, want := range map[string]string{"": "remote", "--target local": "local", "--target other": "remote"} {
		v, err := parse(strings.Fields("mcp serve "+flags), nil)
		if err != nil {
			t.Fatal(err)
		}
		input := strings.NewReader(`{"jsonrpc":"2.0","method":"tools/call","id":1,"params":{"name":"seenzus_gateway_get_status","arguments":{"section":"all"}}}`)
		var out bytes.Buffer
		if err := mcpCommand(t.Context(), v, input, &out, io.Discard); err != nil || !strings.Contains(out.String(), `"target_mode":"`+want+`"`) || strings.Contains(out.String(), "fixture") {
			t.Fatal("wrong status target", flags, err)
		}
	}
}

func TestStdioAuthRequiresExplicitMatchingEndpoint(t *testing.T) {
	t.Setenv("SEENZUS_GATEWAY_HOME", t.TempDir())
	t.Setenv("SEENZUS_GATEWAY_AGENT_TOKEN", "sample")
	t.Setenv("SEENZUS_GATEWAY_MCP_URL", "")
	v, err := parse([]string{"mcp", "serve"}, strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	if err = mcpCommand(t.Context(), v, strings.NewReader(""), io.Discard, io.Discard); err == nil {
		t.Fatal("env token without URL")
	}
	t.Setenv("SEENZUS_GATEWAY_MCP_URL", "http://127.0.0.1:3719/mcp")
	v.target = "office"
	if err = mcpCommand(t.Context(), v, strings.NewReader(""), io.Discard, io.Discard); err == nil {
		t.Fatal("env token used with target override")
	}
	v.target = ""
	t.Setenv("SEENZUS_GATEWAY_MCP_URL", "http://office.invalid/mcp")
	if err = mcpCommand(t.Context(), v, strings.NewReader(""), io.Discard, io.Discard); err == nil {
		t.Fatal("cleartext remote URL")
	}
}
func TestOutOfBandCLI(t *testing.T) {
	var path string
	var got map[string]any
	var status atomic.Value
	status.Store("pending")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		got = nil
		_ = json.NewDecoder(r.Body).Decode(&got)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": map[string]any{"status": status.Load()}})
	}))
	defer srv.Close()
	root := t.TempDir()
	t.Setenv("SEENZUS_GATEWAY_HOME", root)
	defaults, e := config.Defaults()
	if e != nil {
		t.Fatal(e)
	}
	if e = config.Init(root, defaults); e != nil {
		t.Fatal(e)
	}
	if e = config.ChangeTarget(root, "add", "test", srv.URL, "test-only"); e != nil {
		t.Fatal(e)
	}
	for _, test := range []struct {
		args               []string
		action, key, value string
	}{
		{[]string{"integration", "connect", "mqtt", "--out-of-band"}, "start", "domain", "mqtt"},
		{[]string{"integration", "connect", "mqtt"}, "start", "domain", "mqtt"},
		{[]string{"integration", "connect", "xiaomi_home", "--language", "zh-Hans", "--cloud-server", "cn"}, "start", "language", "zh-Hans"},
		{[]string{"integration", "connect", "xiaomi_home", "--cloud-server", "de"}, "start", "cloud_server", "de"},
		{[]string{"integration", "reauth", "existing", "--out-of-band"}, "start", "entry_id", "existing"},
		{[]string{"connector", "bind", "seenzus", "--out-of-band"}, "start", "kind", "connector"},
		{[]string{"auth", "status", "owned"}, "status", "session_id", "owned"},
	} {
		v, e := parse(append(test.args, "--target", "test"), strings.NewReader(""))
		if e != nil {
			t.Fatal(e)
		}
		env, code := execute(t.Context(), v, strings.NewReader(""), io.Discard, false)
		if code != 0 || path != "/v1/auth/"+test.action || got[test.key] != test.value {
			t.Fatal(test.args, code, env.Error, path, got)
		}
	}
	v, e := parse([]string{"integration", "connect", "--target", "test", "--session-id", "owned", "--step-id", "homes_select", "--revision", "3", "--stdin"}, strings.NewReader(`{"data":{"home_infos":["fixture"]}}`))
	if e != nil {
		t.Fatal(e)
	}
	status.Store("input_required")
	result, exit := execute(t.Context(), v, strings.NewReader(""), io.Discard, false)
	fields, _ := got["data"].(map[string]any)
	if exit != 3 || !result.OK || result.Data.(map[string]any)["status"] != "input_required" || path != "/v1/auth/submit" || got["session_id"] != "owned" || got["step_id"] != "homes_select" || got["revision"] != float64(3) || fields["home_infos"] == nil {
		t.Fatal("agent submission did not preserve the session, revision and structured inputs")
	}
	for _, args := range [][]string{{"mcp", "serve", "--stdin"}, {"device", "list", "--allow-destructive"}, {"integration", "connect", "mqtt", "--out-of-band", "--data-file", "none"}, {"mcp", "serve", "--broker", "example"}} {
		if _, e := parse(args, strings.NewReader("")); e == nil {
			t.Fatal("accepted policy override", args)
		}
	}
}
