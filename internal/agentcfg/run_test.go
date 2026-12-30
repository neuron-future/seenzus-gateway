package agentcfg

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func writeFile(t *testing.T, path, txt string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(txt), 0600); err != nil {
		t.Fatal(err)
	}
}

func sandbox(t *testing.T) (Options, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "seenzus-gateway-m3-Agent sandbox")
	writeFile(t, filepath.Join(root, ".seenzus-gateway-sandbox"), "isolated-seenzus-gateway-install\n")
	writeFile(t, filepath.Join(root, "bin", "seenzus-gateway.exe"), "fixture")
	return Options{Client: "all", Sandbox: root, ReadOnly: true}, filepath.Join(root, "user")
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

func checkRun(t *testing.T, opts Options, wantChanged bool) {
	t.Helper()
	result, err := Run(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.(map[string]any)["changed"] != wantChanged {
		t.Fatal("unexpected update count")
	}
}

func fileText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAgentAccessPreview(t *testing.T) {
	opts, _ := sandbox(t)
	opts.DryRun = true
	for _, ro := range []bool{false, true} {
		opts.ReadOnly = ro
		v, err := Run(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		report := v.(map[string]any)
		if (report["access_mode"] == "read_only") != ro || report["device_control"] != !ro || strings.Contains(strings.Join(report["args"].([]string), " "), "--read-only") != ro {
			t.Fatal("wrong preview")
		}
	}
}

func TestPreserveAndRestore(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SEENZUS_GATEWAY_HOME", root)
	if err := config.ChangeTarget(root, "add", "other", "https://example.invalid", "fixture"); err != nil {
		t.Fatal(err)
	}
	if err := config.ChangeTarget(root, "use", "other", "", ""); err != nil {
		t.Fatal(err)
	}
	opts, home := sandbox(t)
	before := map[string]string{
		"codex":  "# 注释\r\nmodel='preferred'\r\n[mcp_servers.other]\r\nargs = ['a'] # keep",
		"claude": " {\n\"x\":18446744073709551617, \"mcpServers\" : { \"other\" : {\"value\": \"\\u0026\"} } }\n",
		"cursor": "{\n  \"saved\": { \"other\":true } \n}",
		"agy":    "{\"mcpServers\":{  },\"setting\": 1.23e-05}\n",
	}
	for client, text := range before {
		writeFile(t, filepath.Join(home, clients[client]), text)
	}
	opts.DryRun = true
	checkRun(t, opts, true)
	if exists(t, filepath.Join(home, ".agents")) {
		t.Fatal("preview modified profile")
	}
	opts.DryRun = false
	checkRun(t, opts, true)
	checkRun(t, opts, false)
	skill := filepath.Join(home, skillPath)
	if fileText(t, skill) != gateway.GatewaySkill {
		t.Fatal("missing bundled Skill")
	}
	for client, text := range before {
		path := filepath.Join(home, clients[client])
		if fileText(t, path+".bak") != text || exists(t, path+".bak.1") {
			t.Fatalf("wrong backup %s", client)
		}
		if client == "codex" {
			data := fileText(t, path)
			if !strings.HasPrefix(data, text) || !strings.Contains(data, "[mcp_servers.seenzus-gateway]") {
				t.Fatal("TOML damaged")
			}
			continue
		}
		var settings struct {
			Servers map[string]entry `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(fileText(t, path)), &settings); err != nil {
			t.Fatal(err)
		}
		reg := settings.Servers["seenzus-gateway"]
		if reg.Command != filepath.Join(opts.Sandbox, "bin", "seenzus-gateway.exe") || strings.Join(reg.Args, " ") != "mcp serve --target local --read-only" {
			t.Fatal("invalid registration")
		}
	}
	opts.Client = "codex"
	opts.ReadOnly = false
	checkRun(t, opts, true)
	opts.Uninstall = true
	if _, err := Run(t.Context(), opts); err == nil {
		t.Fatal("removed without consent")
	}
	opts.Yes = true
	checkRun(t, opts, true)
	if !exists(t, skill) {
		t.Fatal("premature Skill deletion")
	}
	opts.Client = "all"
	checkRun(t, opts, true)
	checkRun(t, opts, false)
	if exists(t, skill) || exists(t, filepath.Join(home, receiptPath)) {
		t.Fatal("registration remained")
	}
	for client, text := range before {
		path := filepath.Join(home, clients[client])
		if fileText(t, path) != text || fileText(t, path+".bak") != text {
			t.Fatalf("did not restore %s", client)
		}
	}
}

func TestCleanAndEditedProfiles(t *testing.T) {
	opts, home := sandbox(t)
	opts.DryRun = true
	checkRun(t, opts, true)
	if exists(t, home) {
		t.Fatal("created dry-run home")
	}
	opts.DryRun = false
	checkRun(t, opts, true)
	modified := filepath.Join(home, clients["codex"])
	writeFile(t, modified, fileText(t, modified)+"\n[other]\nx = 1\n")
	opts.Uninstall, opts.Yes = true, true
	checkRun(t, opts, true)
	if fileText(t, modified) != "\n[other]\nx = 1\n" {
		t.Fatal("lost concurrent edit")
	}
	for _, client := range []string{"agy", "claude", "cursor"} {
		if exists(t, filepath.Join(home, clients[client])) {
			t.Fatal("left generated config")
		}
	}
}

func TestRejectConflictsBeforeChanges(t *testing.T) {
	for _, sample := range []string{`{"mcpServers":{"seenzus-gateway":{"command":"owned"}}}`, `{"mcpServers":{},"mcpServers":{}}`, `{"mcpServers":null}`, "bad json"} {
		opts, home := sandbox(t)
		path := filepath.Join(home, clients["cursor"])
		writeFile(t, path, sample)
		if _, err := Run(t.Context(), opts); err == nil {
			t.Fatal("accepted conflict")
		}
		if fileText(t, path) != sample || exists(t, filepath.Join(home, clients["codex"])) {
			t.Fatal("partial write")
		}
	}
	opts, home := sandbox(t)
	path := filepath.Join(home, clients["codex"])
	writeFile(t, path, "[mcp_servers.'seenzus-gateway']\ncommand='other'\n")
	if _, err := Run(t.Context(), opts); err == nil {
		t.Fatal("overwrote unowned server")
	}
}

func TestRollback(t *testing.T) {
	_, home := sandbox(t)
	path := filepath.Join(home, clients["codex"])
	writeFile(t, path, "# client")
	root, err := os.OpenRoot(home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	err = commit(root, []change{
		{path: clients["codex"], before: []byte("# client"), after: []byte("# changed"), backup: true},
		{path: clients["cursor"], before: []byte("stale"), after: []byte("x")},
	})
	if err == nil || fileText(t, path) != "# client" || exists(t, path+".bak") {
		t.Fatal("rollback failed")
	}
}

func TestLinkedPaths(t *testing.T) {
	opts, home := sandbox(t)
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(opts.Sandbox, "private")
	writeFile(t, target, "{}")
	if err := os.Symlink(target, filepath.Join(home, clients["claude"])); err != nil {
		t.Skip("no symlink privilege")
	}
	if _, err := Run(t.Context(), opts); err == nil || !bytes.Equal([]byte(fileText(t, target)), []byte("{}")) {
		t.Fatal("followed a link")
	}
}

func TestEmptyJSONConfigFile(t *testing.T) {
	opts, home := sandbox(t)
	opts.Client = "agy"
	path := filepath.Join(home, clients["agy"])
	writeFile(t, path, "")
	checkRun(t, opts, true)
	if !bytes.Contains([]byte(fileText(t, path)), []byte(`"seenzus-gateway"`)) {
		t.Fatal("missing seenzus-gateway entry after installing into 0-byte JSON file")
	}
	opts.Uninstall, opts.Yes = true, true
	checkRun(t, opts, true)
	if !exists(t, path) || fileText(t, path) != "{}" {
		t.Fatalf("expected existing empty JSON file to remain as {}, got %q", fileText(t, path))
	}
}
