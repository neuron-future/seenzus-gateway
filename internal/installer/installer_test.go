package installer

import (
	"bytes"
	"encoding/xml"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func writeFixture(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}
func readFixture(t *testing.T, name string) string {
	t.Helper()
	b, e := os.ReadFile(name)
	if e != nil {
		t.Fatal(e)
	}
	return string(b)
}
func absent(t *testing.T, name string) {
	t.Helper()
	if _, e := os.Lstat(name); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("unexpected file", name, e)
	}
}
func sandbox(t *testing.T) plan {
	t.Helper()
	root := filepath.Join(t.TempDir(), "seenzus-gateway-m3-fixture")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(root, ".seenzus-gateway-sandbox"), "isolated-seenzus-gateway-install")
	writeFixture(t, filepath.Join(root, "hosts"), "127.0.0.1 localhost\r\n::1 localhost")
	p, e := prepare(Options{Sandbox: root, Yes: true})
	if e != nil {
		t.Fatal(e)
	}
	return p
}

func TestSandboxRoundTrip(t *testing.T) {
	p := sandbox(t)
	t.Setenv("SEENZUS_GATEWAY_PORT", "")
	hosts := filepath.Join(p.Sandbox, "hosts")
	original := readFixture(t, hosts)
	path := filepath.Join(p.Sandbox, "path.txt")
	writeFixture(t, path, "existing;%USERPROFILE%;")
	run := func(opts Options) {
		t.Helper()
		if _, err := Run(t.Context(), opts); err != nil {
			t.Fatal(err)
		}
	}
	preview := p.Options
	preview.DryRun = true
	preview.Yes = false
	run(preview)
	absent(t, filepath.Dir(p.binary))
	absent(t, p.data)
	run(p.Options)
	run(p.Options)
	if got := readFixture(t, path); got != "existing;%USERPROFILE%;;"+filepath.Dir(p.binary) {
		t.Fatal("PATH entry duplicated")
	}
	if got := readFixture(t, hosts); !strings.HasPrefix(got, "127.0.0.1 homeassistant.local # managed by seenzus-gateway\r\n") || strings.Count(got, "managed by seenzus-gateway") != 1 {
		t.Fatal("hosts ownership")
	}
	if got := readFixture(t, p.unit); !strings.Contains(got, "<Hidden>true</Hidden>") {
		t.Fatal("logon task missing")
	}
	if cfg, e := config.Load(p.data); e != nil || !cfg.Desired || cfg.EnginePort != 18123 {
		t.Fatal("managed startup settings", e)
	}
	writeFixture(t, filepath.Join(p.data, "keep.txt"), "unique")
	remove := p.Options
	remove.Uninstall = true
	remove.Yes = false
	if _, e := Run(t.Context(), remove); e == nil {
		t.Fatal("removed without confirmation")
	}
	remove.DryRun = true
	run(remove)
	if _, e := os.Stat(p.binary); e != nil {
		t.Fatal(e)
	}
	remove.DryRun = false
	remove.Yes = true
	run(remove)
	run(remove)
	for _, name := range []string{p.binary, p.state, p.unit, p.launcher} {
		absent(t, name)
	}
	if readFixture(t, path) != "existing;%USERPROFILE%;" || readFixture(t, hosts) != original || readFixture(t, filepath.Join(p.data, "keep.txt")) != "unique" {
		t.Fatal("uninstall did not restore the prior state")
	}
	run(p.Options)
	remove.PurgeData = true
	run(remove)
	absent(t, p.data)
}

func TestRetainedLegacyUpdateSettings(t *testing.T) {
	p := sandbox(t)
	run := func(opts Options) {
		t.Helper()
		if _, err := Run(t.Context(), opts); err != nil {
			t.Fatal(err)
		}
	}
	run(p.Options)
	u := config.DefaultUpdate()
	u.ManifestURL = "https://neuron-future.github.io/seenzus-gateway-ota/ota/stable/ota-manifest.json"
	u.AutoApply = true
	u.Channel = "beta"
	u.DismissedVersion = "1.2.3"
	if err := config.Update(p.data, func(s *config.Settings) { s.Update = u }); err != nil {
		t.Fatal(err)
	}
	old, _ := config.Load(p.data)
	remove := p.Options
	remove.Uninstall = true
	for range 2 {
		run(remove)
		run(p.Options)
		cfg, err := config.Load(p.data)
		if err != nil || cfg.Update != u || cfg.InstallID != old.InstallID || cfg.Update.ManifestEndpoint() != strings.Replace(config.DefaultManifest, "/stable/", "/beta/", 1) {
			t.Fatal("retained update preferences", err)
		}
		if !strings.Contains(readFixture(t, filepath.Join(p.data, "config.json")), u.ManifestURL) {
			t.Fatal("rollback address lost")
		}
	}
}

func TestRejectUnmanagedAndRollback(t *testing.T) {
	p := sandbox(t)
	writeFixture(t, p.unit, "unrelated")
	if _, err := Run(t.Context(), p.Options); err == nil {
		t.Fatal("adopted unmanaged task")
	}
	if readFixture(t, p.unit) != "unrelated" {
		t.Fatal("changed unmanaged task")
	}
	absent(t, p.binary)
	absent(t, p.launcher)
	absent(t, p.data)
	if err := os.Remove(p.unit); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p.data, 0700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(p.data, "user.txt"), "valuable")
	if _, err := Run(t.Context(), p.Options); err == nil {
		t.Fatal("accepted unmanaged data")
	}
	p.Uninstall = true
	p.PurgeData = true
	if _, err := Run(t.Context(), p.Options); err == nil {
		t.Fatal("purged unmanaged data")
	}
	if readFixture(t, filepath.Join(p.data, "user.txt")) != "valuable" {
		t.Fatal("lost user data")
	}
}

func TestUninstallPreservesOtherOwners(t *testing.T) {
	for _, original := range []string{
		"127.0.0.1 homeassistant.local # managed by seenzus-gateway\r\n",
		"192.0.2.14 homeassistant.local\n",
	} {
		p := sandbox(t)
		hosts := filepath.Join(p.Sandbox, "hosts")
		writeFixture(t, hosts, original)
		path := filepath.Join(p.Sandbox, "path.txt")
		writeFixture(t, path, filepath.Dir(p.binary))
		if _, err := Run(t.Context(), p.Options); err != nil {
			t.Fatal(err)
		}
		r, ok, err := p.load()
		if err != nil || !ok || r.Hosts || r.AddedPath {
			t.Fatal("claimed pre-existing entries", err)
		}
		p.Uninstall = true
		if _, err := Run(t.Context(), p.Options); err != nil {
			t.Fatal(err)
		}
		if readFixture(t, hosts) != original || readFixture(t, path) != filepath.Dir(p.binary) {
			t.Fatal("removed a pre-existing entry")
		}
	}
}

func TestPurgeRejectsLinksAndTampering(t *testing.T) {
	p := sandbox(t)
	if _, err := Run(t.Context(), p.Options); err != nil {
		t.Fatal(err)
	}
	p.Uninstall = true
	p.PurgeData = true
	original := readFixture(t, p.unit)
	writeFixture(t, p.unit, "foreign")
	if _, err := Run(t.Context(), p.Options); err == nil {
		t.Fatal("removed changed task")
	}
	writeFixture(t, p.unit, original)
	writeFixture(t, p.stamp(), "wrong owner")
	if _, err := Run(t.Context(), p.Options); err == nil {
		t.Fatal("purged data after ownership changed")
	}
	if err := os.Remove(p.stamp()); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(p.Sandbox, "hosts"), p.stamp()); err == nil {
		if _, err := prepare(p.Options); err == nil {
			t.Fatal("followed marker link")
		}
	}
}

func TestTaskAndUnitGeneration(t *testing.T) {
	p := plan{binary: "/home/user name & <demo>/bin/seenzus-gateway", data: "/home/user name & <demo>/data", sid: "S-1-5-21-101", wscript: `C:\Windows\System32\wscript.exe`, launcher: `C:\A & B\launch.vbs`}
	for _, doc := range []string{strings.Replace(p.taskXML(), "UTF-16", "UTF-8", 1), p.plist()} {
		var tree any
		if err := xml.Unmarshal([]byte(doc), &tree); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(doc, "password") || strings.Contains(doc, "token") {
			t.Fatal("credential in startup definition")
		}
	}
	for _, s := range []string{"InteractiveToken", "LeastPrivilege", "<Hidden>true", "<RestartOnFailure>", "<ExecutionTimeLimit>PT0S", "//NoLogo", "S-1-5-21-101", "A &amp; B"} {
		if !strings.Contains(p.taskXML(), s) {
			t.Fatal("missing", s)
		}
	}
	for _, s := range []string{"ProgramArguments", "RunAtLoad", "SuccessfulExit", "KeepAlive", "Umask", "StandardErrorPath", "&lt;demo&gt;"} {
		if !strings.Contains(p.plist(), s) {
			t.Fatal("missing", s)
		}
	}
	p.Scope = "system"
	for _, s := range []string{"Restart=on-failure", "RestartSec=5", "NoNewPrivileges=yes", "multi-user.target", `ExecStart="/home/user name & <demo>/bin/seenzus-gateway" daemon`} {
		if !strings.Contains(p.systemdUnit(), s) {
			t.Fatal("missing", s)
		}
	}
	p.Scope = "user"
	if !strings.Contains(p.systemdUnit(), "WantedBy=default.target") || systemdQuote(`a %s $USER "`) != `"a %%s $$USER \""` {
		t.Fatal("unsafe systemd escaping")
	}
	if !strings.Contains(launcherScript, `" __launch-daemon", 0, True`) {
		t.Fatal("script must wait for the hidden native launcher")
	}
}

func TestSystemdOwnership(t *testing.T) {
	p := plan{unit: "/etc/systemd/system/seenzus-gateway.service"}
	for _, test := range []struct {
		fields         string
		exists, reject bool
	}{
		{"LoadState=loaded\nFragmentPath=" + p.unit + "\nDropInPaths=\n", true, false},
		{"LoadState=not-found\nFragmentPath=\n", false, false},
		{"LoadState=loaded\nFragmentPath=/run/systemd/system/seenzus-gateway.service\n", false, true},
		{"LoadState=loaded\nFragmentPath=" + p.unit + "\nDropInPaths=/etc/override.conf\n", false, true},
		{"", false, true},
	} {
		got, err := p.verifyUnit(test.fields)
		if got != test.exists || (err != nil) != test.reject {
			t.Fatalf("%q: %v %v", test.fields, got, err)
		}
	}
}

func TestLoadedAgentIdentity(t *testing.T) {
	p := plan{binary: "/Users/Example User/.local/bin/seenzus-gateway", unit: "/Users/Example User/Library/LaunchAgents/ai.seenzus.gateway.plist"}
	agent := "gui/501/ai.seenzus.gateway = {\n\tpath = " + p.unit + "\n\tprogram = " + p.binary + "\n\targuments = {\n\t\t" + p.binary + "\n\t\tdaemon\n\t}\n}\n"
	if err := p.verifyAgent(agent); err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{p.unit, "program = " + p.binary, "\t\t" + p.binary, "daemon"} {
		if err := p.verifyAgent(strings.Replace(agent, change, "foreign", 1)); err == nil {
			t.Fatal("accepted foreign LaunchAgent", change)
		}
	}
}

func TestSelfUninstall(t *testing.T) {
	// The installed test image invokes only this test, with an isolated root.
	if root := os.Getenv("SEENZUS_GATEWAY_INSTALLER_CHILD_FIXTURE"); root != "" {
		opts := Options{Uninstall: true, Yes: true, Sandbox: root}
		if _, err := Run(t.Context(), opts); err != nil {
			t.Fatal(err)
		}
		return
	}
	p := sandbox(t)
	if _, err := Run(t.Context(), p.Options); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), p.binary, "-test.run=^TestSelfUninstall$")
	config.HideWindow(cmd)
	if runtime.GOOS == "windows" && !windowsNoConsole(cmd) {
		t.Fatal("missing CREATE_NO_WINDOW")
	}
	cmd.Env = append(os.Environ(), "SEENZUS_GATEWAY_INSTALLER_CHILD_FIXTURE="+p.Sandbox)
	output, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("PASS")) {
		t.Fatalf("installed executable could not uninstall itself: %v %s", err, output)
	}
	absent(t, p.binary)
	deadline := time.Now().Add(40 * time.Second)
	for {
		names, err := filepath.Glob(filepath.Join(filepath.Dir(p.binary), ".seenzus-gateway-uninstall-*"))
		if err != nil {
			t.Fatal(err)
		}
		if len(names) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("deferred executable cleanup failed")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
