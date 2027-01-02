package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/installer"
)

func TestDesktopPullConsentAndAdvice(t *testing.T) {
	old := engine.ReleaseEngine
	defer func() { engine.ReleaseEngine = old }()
	engine.ReleaseEngine = config.EngineRepository + "@sha256:" + strings.Repeat("d", 64)
	approved, ran := false, false
	command := "docker pull --platform linux/amd64 " + engine.ReleaseEngine
	show := func(message string, confirm bool) bool {
		if !strings.Contains(message, engine.ReleaseEngine) || !confirm && !strings.Contains(message, command) {
			t.Fatal(message)
		}
		return approved
	}
	run := func(context.Context, installer.Options, bool) (any, error) {
		ran = true
		return nil, &engine.InstallPullError{Command: command}
	}
	if install(t.Context(), installer.Options{}, "", show, run) != 0 || ran {
		t.Fatal("pull before consent")
	}
	approved = true
	if install(t.Context(), installer.Options{}, "", show, run) != 1 || !ran {
		t.Fatal("missing pull failure")
	}
}

func TestDesktopManifest(t *testing.T) {
	dir := t.TempDir()
	old, pin, size, urls := engine.ReleaseRuntime, engine.ReleaseEngine, installer.ReleaseRuntimeSize, installer.ReleaseRuntimeURL
	defer func() {
		engine.ReleaseRuntime, engine.ReleaseEngine, installer.ReleaseRuntimeSize, installer.ReleaseRuntimeURL = old, pin, size, urls
	}()
	engine.ReleaseEngine = config.EngineRepository + "@sha256:" + strings.Repeat("b", 64)
	installer.ReleaseRuntimeSize = "7"
	for _, target := range []string{"windows-amd64", "darwin-arm64"} {
		backend := engine.NativeBackend(strings.Split(target, "-")[0])
		engine.ReleaseRuntime, installer.ReleaseRuntimeURL = strings.Repeat("a", 64), ""
		raw := fmt.Sprintf(`{"target":%q,"gateway":"gateway","runtime":{"backend":%q,"size":7,"sha256":%q,"offline":true,"sources":[]}}`, target, backend, engine.ReleaseRuntime)
		opts, e := options([]byte(raw), []byte("console"), target, dir)
		if e != nil || opts.Scope != "user" || !opts.NoHosts || !opts.Yes || opts.PurgeData || opts.Uninstall || string(opts.Gateway.Bytes) != "console" {
			t.Fatal(opts, e)
		}
		expected := filepath.Join(dir, "runtime.bin")
		if target == "darwin-arm64" {
			expected = filepath.Join(filepath.Dir(dir), "Resources", "runtime.bin")
		}
		if opts.Distribution != nil || opts.Gateway.OfflinePath != expected || (opts.Mode == "task") != (target == "windows-amd64") {
			t.Fatal("unexpected scope or sidecar")
		}
		for _, bad := range []string{
			raw + "{}",
			strings.Replace(raw, backend, "missing", 1),
			strings.Replace(raw, engine.ReleaseRuntime, strings.Repeat("c", 64), 1),
			strings.Replace(raw, `"size":7`, `"size":8`, 1),
			strings.Replace(raw, target, "other", 1),
			strings.Replace(raw, `"size":7`, `"size":0`, 1),
			strings.Replace(raw, `"offline":true`, `"offline":false`, 1),
			strings.Replace(raw, `"sources":[]`, `"sources":["https://example.invalid/"]`, 1),
			strings.Replace(raw, `"size":7`, `"size":7,"command":"external"`, 1),
		} {
			if _, e = options([]byte(bad), nil, target, dir); e == nil {
				t.Fatal("accepted", bad)
			}
		}
		online := strings.Replace(strings.Replace(raw, `"offline":true`, `"offline":false`, 1), `"sources":[]`, `"sources":["https://example.invalid/runtime"]`, 1)
		installer.ReleaseRuntimeURL = "https://example.invalid/runtime"
		if _, e = options([]byte(online), nil, target, dir); e != nil {
			t.Fatal(e)
		}
		compat := []byte(fmt.Sprintf(`{"target":%q,"gateway":"gateway","runtime":null}`, target))
		if _, e = options(compat, nil, target, dir); e == nil {
			t.Fatal("native package dropped its runtime")
		}
		installer.ReleaseRuntimeURL = "https://other.invalid/runtime"
		if _, e = options([]byte(online), nil, target, dir); e == nil {
			t.Fatal("mirror mismatch")
		}
		engine.ReleaseRuntime, installer.ReleaseRuntimeURL = "", ""
		if _, e = options(compat, nil, target, dir); e != nil {
			t.Fatal(e)
		}
		if _, e = options([]byte(raw), nil, target, dir); e == nil {
			t.Fatal("unlinked runtime")
		}
	}
}

type fakeLogin struct {
	value           string
	writes, removes int
}

func (e *fakeLogin) read() (string, error) { return e.value, nil }
func (e *fakeLogin) put(v string) error    { e.value = v; e.writes++; return nil }
func (e *fakeLogin) remove() error         { e.value = ""; e.removes++; return nil }

func TestDesktopResume(t *testing.T) {
	entry := new(fakeLogin)
	dir := t.TempDir()
	hook, e := newResume(dir, []byte("setup"), entry)
	if e != nil {
		t.Fatal(e)
	}
	allow := false
	platform := windowsResume{hook, func(msg string, confirm bool) bool {
		return allow && confirm && strings.Contains(msg, "UAC") && strings.Contains(msg, "不会自动重启")
	}}
	ctx := t.Context()
	if platform.ArmResume(ctx) != nil || platform.ArmResume(ctx) != nil || entry.writes != 1 || entry.value != `"`+hook.path+`" --resume` {
		t.Fatal("duplicate or malformed registration", entry)
	}
	if platform.ConfirmEnable() {
		t.Fatal("enabled without approval")
	}
	allow = true
	if !platform.ConfirmEnable() {
		t.Fatal("missing enable")
	}
	if hook.check() != nil || hook.check() != nil || entry.removes != 0 {
		t.Fatal("consumed login before installation lock")
	}
	if platform.DisarmResume(ctx) != nil || hook.check() == nil || platform.DisarmResume(ctx) != nil || entry.removes != 1 {
		t.Fatal("resume was not single-use")
	}
	entry.value = "other"
	if hook.arm() == nil || hook.disarm() == nil || entry.value != "other" {
		t.Fatal("overwrote foreign registration")
	}
	entry.value = ""
	if e = os.WriteFile(hook.path, []byte("other"), 0600); e != nil {
		t.Fatal(e)
	}
	if hook.arm() == nil || entry.value != "" {
		t.Fatal("armed changed launcher")
	}
	for _, bad := range []string{"relative", filepath.Join(dir, "%USER%"), filepath.Join(dir, strings.Repeat("a", 260))} {
		if _, err := newResume(bad, []byte("setup"), entry); err == nil {
			t.Fatal(bad)
		}
	}
}

func TestDesktopFailureAdvice(t *testing.T) {
	var message string
	show := func(s string, confirm bool) bool {
		if !confirm {
			message = s
		}
		return true
	}
	run := func(context.Context, installer.Options, bool) (any, error) {
		return nil, errors.Join(context.DeadlineExceeded, errors.New("private diagnostic"))
	}
	if install(t.Context(), installer.Options{}, "", show, run) != 1 || !strings.Contains(message, "timeout") || strings.Contains(message, "private diagnostic") {
		t.Fatal("missing safe reason")
	}
}

func TestDesktopConfirmationAndBrowserFailure(t *testing.T) {
	calls := 0
	var messages []string
	allow := false
	show := func(msg string, confirm bool) bool { messages = append(messages, msg); return allow }
	run := func(_ context.Context, o installer.Options, desktop bool) (any, error) {
		calls++
		if !desktop {
			t.Fatal("unattended")
		}
		if o.ResumeOnly {
			return nil, installer.ErrRestartRequired
		}
		return map[string]any{"local_web_url": "http://[::1]:9876/", "dashboard_url": "https://remote.invalid"}, errors.New("private diagnostics")
	}
	if install(t.Context(), installer.Options{}, "", show, run) != 0 || calls != 0 || !strings.Contains(messages[0], "无需注册") {
		t.Fatal("proceeded after cancel")
	}
	allow = true
	if install(t.Context(), installer.Options{}, "", show, run) != 1 || calls != 1 || !strings.Contains(messages[2], "http://[::1]:9876/") || strings.Contains(messages[2], "remote") || strings.Contains(messages[2], "private") {
		t.Fatal(messages)
	}
	if install(t.Context(), installer.Options{ResumeOnly: true}, "", show, run) != 0 || len(messages) != 4 || !strings.Contains(messages[3], "手动重启") {
		t.Fatal(messages)
	}
}

func TestDesktopWSLPolicyAdvice(t *testing.T) {
	dir := t.TempDir()
	for _, code := range []string{"runtime_wsl_policy", "runtime_wsl_probe", "runtime_wsl_mount_cancelled"} {
		fault := config.NewError(4, code, "private diagnostic")
		msg := failureAdvice(installer.StepFailure("install", fault), dir)
		data, err := os.ReadFile(filepath.Join(dir, "private", "last-install.json"))
		var log map[string]string
		if err != nil || json.Unmarshal(data, &log) != nil || len(log) != 3 ||
			log["step"] != "install" || log["reason"] != code || !strings.Contains(msg, "install/"+code) ||
			strings.Contains(msg+string(data), "private diagnostic") {
			t.Fatal("missing or unsafe WSL diagnosis", code, err)
		}
		if _, err := time.Parse("2006-01-02T15:04:05Z", log["utc"]); err != nil {
			t.Fatal("invalid UTC timestamp", err)
		}
	}
}

func TestDesktopSafeLog(t *testing.T) {
	dir := t.TempDir()
	err := &installer.StepError{Step: "private diagnostic", Reason: "private diagnostic", Err: errors.New("private diagnostic")}
	for range 3 {
		msg := failureAdvice(err, dir)
		if strings.Contains(msg, "private diagnostic") || strings.Contains(msg, dir) || !strings.Contains(msg, "%LOCALAPPDATA%") {
			t.Fatal("unsafe advice")
		}
	}
	path := filepath.Join(dir, "private")
	files, errRead := os.ReadDir(path)
	data, e := os.ReadFile(filepath.Join(path, "last-install.json"))
	if errRead != nil || e != nil || len(files) != 1 || len(data) > 256 || strings.Contains(string(data), "private diagnostic") {
		t.Fatal("unsafe log")
	}
}
