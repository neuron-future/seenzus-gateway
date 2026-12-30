package installer

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/gofrs/flock"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func runtimeArchive(t *testing.T, names ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, name := range names {
		h := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0755, Size: 4}
		if name == "link" {
			h.Typeflag = tar.TypeSymlink
			h.Size = 0
			h.Linkname = "../private"
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Size != 0 {
			if _, err := w.Write([]byte("test")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// Exercise the same synthetic bytes used by the release job on every host.
// No guest, runtime command or foreign executable is started.
func TestNativeArtifactPayloads(t *testing.T) {
	python := "python3"
	if runtime.GOOS == "windows" {
		python = "python"
	}
	if _, err := exec.LookPath(python); err != nil {
		t.Skip("Python required for release fixtures")
	}
	for _, target := range []string{"linux-amd64", "linux-arm64", "darwin-arm64", "windows-amd64"} {
		t.Run(target, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), python, "-B", "-c",
				"import sys, test_native_artifacts as fixtures; sys.stdout.buffer.write(fixtures.payload(sys.argv[1]))", target)
			cmd.Dir = filepath.Join("..", "..", "scripts")
			data, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			platform, _, _ := strings.Cut(target, "-")
			root, sum := t.TempDir(), digest(data)
			if err := publishRuntime(t.Context(), root, platform, bytes.NewReader(data), sum); err != nil {
				t.Fatal(err)
			}
			// Revalidate each platform's published files from the same
			// source-free cache reader used by the installed offline CLI.
			cache := t.TempDir()
			if err := config.RestrictDir(cache); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cache, sum), data, 0600); err != nil {
				t.Fatal(err)
			}
			a := Artifact{SHA256: sum, Size: int64(len(data)), cacheOnly: true}
			file, err := a.stage(t.Context(), cache, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			if err := engine.VerifyPayload(root, platform, sum, file); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestNativeAtomicPayload(t *testing.T) {
	for _, tc := range []struct {
		platform, path string
		data           []byte
	}{
		{"linux", "bin/podman", runtimeArchive(t, "bin/podman", "bin/conmon")},
		{"darwin", "bin/limactl", runtimeArchive(t, "bin/limactl", "base.img", "share/lima/guestagent")},
		{"windows", "rootfs.tar", []byte("test")},
	} {
		t.Run(tc.platform, func(t *testing.T) {
			root := t.TempDir()
			sum := digest(tc.data)
			publish := func(ctx context.Context, b []byte) error {
				return publishRuntime(ctx, root, tc.platform, bytes.NewReader(b), sum)
			}
			path := filepath.Join(engine.RuntimeDir(root, sum), tc.path)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if publish(ctx, tc.data) == nil {
				t.Fatal("cancelled trial published")
			}
			if publish(t.Context(), append(tc.data, 1)) == nil {
				t.Fatal("wrong digest")
			}
			absent(t, path)
			for range 2 {
				if e := publish(t.Context(), tc.data); e != nil {
					t.Fatal(e)
				}
			}
			if readFixture(t, path) != "test" {
				t.Fatal("wrong bytes")
			}
			verify := func() error { return engine.VerifyPayload(root, tc.platform, sum, bytes.NewReader(tc.data)) }
			if e := verify(); e != nil {
				t.Fatal(e)
			}
			writeFixture(t, path, "owner")
			if !errors.Is(verify(), engine.ErrRuntimeIntegrity) {
				t.Fatal("modified payload accepted")
			}
			if !errors.Is(publish(t.Context(), tc.data), ErrIntegrity) || readFixture(t, path) != "owner" {
				t.Fatal("overwrote modified package")
			}
			if e := os.Rename(path, path+".held"); e != nil {
				t.Fatal(e)
			}
			if !errors.Is(verify(), engine.ErrRuntimeIntegrity) {
				t.Fatal("missing file accepted")
			}
			if e := os.Mkdir(path, 0700); e != nil {
				t.Fatal(e)
			}
			if !errors.Is(verify(), engine.ErrRuntimeIntegrity) {
				t.Fatal("directory accepted")
			}
		})
	}
	for _, name := range []string{"../escape", "bin/../escape", "bin/podman", "link", "/bin/helper", "private/file", "bin/a:b"} {
		b := runtimeArchive(t, "bin/podman", name)
		root := t.TempDir()
		if publishRuntime(t.Context(), root, "linux", bytes.NewReader(b), digest(b)) == nil {
			t.Fatal("unsafe archive", name)
		}
		absent(t, engine.RuntimeDir(root, digest(b)))
	}
}

func TestNativeSelection(t *testing.T) {
	old, oldPin, oldURL, oldSize := engine.ReleaseRuntime, engine.ReleaseEngine, ReleaseRuntimeURL, ReleaseRuntimeSize
	defer func() {
		engine.ReleaseRuntime, engine.ReleaseEngine, ReleaseRuntimeURL, ReleaseRuntimeSize = old, oldPin, oldURL, oldSize
	}()
	engine.ReleaseRuntime = digest([]byte("test"))
	engine.ReleaseEngine = config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	ReleaseRuntimeURL, ReleaseRuntimeSize = "https://example.invalid/runtime", "4"
	p := sandbox(t)
	p.Doctor = doctorReady
	// Only exercise pure selection with paths under the isolated test root.
	p.Sandbox = ""
	fresh := p
	if e := fresh.selectPackage(); e != nil || fresh.Distribution == nil || fresh.Distribution.Backend != engine.NativeBackend(runtime.GOOS) {
		t.Fatal("missing native package", e)
	}
	if e := os.MkdirAll(p.data, 0700); e != nil {
		t.Fatal(e)
	}
	writeFixture(t, p.stamp(), "previous")
	if p.selectPackage() == nil {
		t.Fatal("adopted partial installation")
	}
	for _, name := range []string{"", "docker"} {
		const raw = `{"install_id":"keep","listen":"127.0.0.1:9792","engine_port":18123,"broker_port":1883,"runtime_backend":"NAME"}`
		path := filepath.Join(p.data, "config.json")
		before := strings.Replace(raw, "NAME", name, 1)
		writeFixture(t, path, before)
		if e := p.selectPackage(); e != nil || p.Distribution != nil || readFixture(t, path) != before {
			t.Fatal("changed Docker identity", e)
		}
	}
	state, e := p.checkpoint()
	if e != nil {
		t.Fatal(e)
	}
	state.Phase, state.Pending, state.Backend = "reboot", digest([]byte("other")), engine.NativeBackend(runtime.GOOS)
	if err := os.MkdirAll(p.runtimeDir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := p.saveCheckpoint(&state); err != nil {
		t.Fatal(err)
	}
	if p.selectPackage() == nil {
		t.Fatal("wrong resume package accepted")
	}
}

func TestNativeDockerGuard(t *testing.T) {
	p := sandbox(t)
	p.NoHosts = true
	if _, e := Run(t.Context(), p.Options); e != nil {
		t.Fatal(e)
	}
	before := readFixture(t, filepath.Join(p.data, "config.json"))
	p.Doctor = doctorReady
	platform := &fakePlatform{}
	p.Distribution = distribution(platform, "trial")
	p.Distribution.Backend = engine.NativeBackend(runtime.GOOS)
	if _, e := Run(t.Context(), p.Options); e == nil || len(platform.events) != 0 || readFixture(t, filepath.Join(p.data, "config.json")) != before {
		t.Fatal("existing Docker root entered a native trial")
	}
}

func TestNativeUnits(t *testing.T) {
	p := plan{Options: Options{Scope: "user"}, backend: "podman"}
	if text := p.systemdUnit(); strings.Contains(text, "docker.service") || strings.Contains(text, "NoNewPrivileges=yes") {
		t.Fatal("rootless runtime cannot map IDs")
	}
	p.Scope = "system"
	if !strings.Contains(p.systemdUnit(), "NoNewPrivileges=yes") {
		t.Fatal("system policy changed")
	}
}

func TestNativeRepairAfterReboot(t *testing.T) {
	p := sandbox(t)
	p.NoHosts, p.Doctor = true, doctorReady
	f := &fakePlatform{}
	p.Distribution = distribution(f, "stable")
	p.Distribution.Backend = "fixture"
	if _, err := Run(t.Context(), p.Options); err != nil {
		t.Fatal(err)
	}
	before, err := config.Load(p.data)
	if err != nil {
		t.Fatal(err)
	}
	f.requirement, f.events = NeedsEnable, nil
	if _, err = Run(t.Context(), p.Options); !errors.Is(err, ErrRestartRequired) {
		t.Fatal(err)
	}
	f.requirement = Available
	p.Doctor = func(context.Context, string) (any, error) { return nil, context.DeadlineExceeded }
	if _, err = Run(t.Context(), p.Options); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("expected a failed repair", err)
	}
	if state, e := p.checkpoint(); e != nil || state.Phase != "reboot" || state.Pending != state.Active || state.Pending == "" {
		t.Fatal("repair lost its retry after rollback", state.Phase, e)
	}
	p.Doctor = doctorReady
	if _, err = Run(t.Context(), p.Options); err != nil {
		t.Fatal(err)
	}
	after, err := config.Load(p.data)
	if err != nil || after.InstallID != before.InstallID || after.Generation != before.Generation || strings.Join(f.events, ",") != "arm,enable,disarm" {
		t.Fatal("unexpected retrial", f.events, err)
	}
}

type desktopRetry struct{ attempts int }

func (*desktopRetry) ArmResume(context.Context) error { return errors.ErrUnsupported }
func (*desktopRetry) ConfirmEnable() bool             { return false }
func (r *desktopRetry) DisarmResume(context.Context) error {
	r.attempts++
	if r.attempts == 1 {
		return errors.New("retry login cleanup")
	}
	return nil
}

// Exercise the real linked selector, adapter, verified cache and GUI handoff.
// The sandbox marker prevents host operations or VM startup.
func TestDesktopNativePackage(t *testing.T) {
	p := sandbox(t)
	p.NoHosts, p.Doctor = true, doctorReady
	t.Setenv("SEENZUS_GATEWAY_LISTEN", "127.0.0.1:19546")
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
	old, pin, size, urls := engine.ReleaseRuntime, engine.ReleaseEngine, ReleaseRuntimeSize, ReleaseRuntimeURL
	defer func() {
		engine.ReleaseRuntime, engine.ReleaseEngine, ReleaseRuntimeSize, ReleaseRuntimeURL = old, pin, size, urls
	}()
	payload := runtimeArchive(t, "bin/podman", "bin/limactl", "base.img")
	if runtime.GOOS == "linux" {
		payload = runtimeArchive(t, "bin/podman")
	}
	engine.ReleaseEngine = config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	engine.ReleaseRuntime, ReleaseRuntimeSize, ReleaseRuntimeURL = digest(payload), strconv.Itoa(len(payload)), ""
	if err := p.selectPackage(); err == nil {
		t.Fatal("allowed a source-free first install")
	}
	sidecar := filepath.Join(p.Sandbox, "runtime.bin")
	// The same installed program must be able to run install --yes later.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cli, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	p.Gateway = &EmbeddedGateway{Bytes: cli, SHA256: digest(cli), OfflinePath: sidecar}
	var opened []string
	p.OpenWeb = func(url string) error { opened = append(opened, url); return nil }
	writeFixture(t, sidecar, "bad")
	if _, err := Run(t.Context(), p.Options); !errors.Is(err, ErrIntegrity) || len(opened) != 0 {
		t.Fatal("accepted corrupt sidecar", err)
	}
	absent(t, p.binary)
	writeFixture(t, sidecar, string(payload))
	hook := new(desktopRetry)
	if runtime.GOOS == "windows" {
		// Simulate a GUI-owned checkpoint after WSL enablement. A normal
		// CLI invocation must not take over this transaction.
		state, e := p.checkpoint()
		if e != nil {
			t.Fatal(e)
		}
		state.Phase, state.Pending, state.Backend = "reboot", engine.ReleaseRuntime, "wsl2"
		state.OpenWeb, state.DesktopResume = true, true
		if e = p.saveCheckpoint(&state); e != nil {
			t.Fatal(e)
		}
		agent := p
		agent.Gateway, agent.OpenWeb = nil, nil
		ReleaseRuntimeURL = "https://example.invalid/runtime.tar"
		if agent.selectPackage() == nil {
			t.Fatal("CLI took over desktop resume")
		}
		ReleaseRuntimeURL = ""
		p.Gateway.Resume, p.ResumeOnly = hook, true
	}
	result, err := Run(t.Context(), p.Options)
	if err != nil {
		t.Fatal(err)
	}
	report := result.(map[string]any)
	state, err := p.checkpoint()
	if err != nil || state.Phase != "ready" || state.Active != engine.ReleaseRuntime || report["runtime_backend"] != engine.NativeBackend(runtime.GOOS) ||
		report["runtime_sha256"] != engine.ReleaseRuntime || digest([]byte(readFixture(t, p.binary))) != p.Gateway.SHA256 || len(opened) != 1 || opened[0] != "http://127.0.0.1:19546/" {
		t.Fatal("native desktop handoff", state.Phase, opened, err)
	}
	if runtime.GOOS == "windows" {
		if hook.attempts != 1 || state.DesktopResume || state.OpenWeb {
			t.Fatal("native adapter lost GUI cleanup")
		}
		if _, err = Run(t.Context(), p.Options); err != nil || hook.attempts != 2 || len(opened) != 1 {
			t.Fatal("leftover login should only disarm", err)
		}
	}

	t.Run("offline-cli-repair", func(t *testing.T) {
		agent := p.Options
		agent.Gateway, agent.OpenWeb, agent.ResumeOnly = nil, nil, false
		if err := os.Rename(sidecar, sidecar+".held"); err != nil {
			t.Fatal(err)
		}
		before, err := config.Load(p.data)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = Run(t.Context(), agent); err != nil {
			t.Fatal("same-package repair failed", err)
		}
		after, err := config.Load(p.data)
		if err != nil || after.InstallID != before.InstallID || after.Generation != before.Generation || len(opened) != 1 {
			t.Fatal("repair changed installation or reopened Web", err)
		}
		cache := filepath.Join(p.runtimeDir(), engine.ReleaseRuntime)
		if err := os.Rename(cache, cache+".held"); err != nil {
			t.Fatal(err)
		}
		if _, err = Run(t.Context(), agent); !errors.Is(err, ErrIntegrity) {
			t.Fatal("missing cache", err)
		}
		payload[0] ^= 1
		writeFixture(t, cache, string(payload))
		if _, err = Run(t.Context(), agent); !errors.Is(err, ErrIntegrity) {
			t.Fatal("modified cache", err)
		}
	})
}

func TestDesktopDockerConsent(t *testing.T) {
	old := engine.ReleaseRuntime
	defer func() { engine.ReleaseRuntime = old }()
	engine.ReleaseRuntime = digest([]byte("runtime"))
	for _, backend := range []string{"", "docker"} {
		p := sandbox(t)
		if err := os.MkdirAll(p.data, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(p.data, "config.json")
		raw := `{"listen":"127.0.0.1:9792","engine_port":18123,"broker_port":1883,"runtime_backend":"` + backend + `"}`
		writeFixture(t, path, raw)
		calls := 0
		p.Doctor = doctorReady
		p.OpenWeb = func(string) error { t.Fatal("unexpected launch"); return nil }
		p.Gateway = &EmbeddedGateway{Bytes: []byte("fixture"), SHA256: digest([]byte("fixture")), ConfirmDocker: func() bool {
			calls++
			lock := flock.New(p.state + ".lock")
			if ok, err := lock.TryLock(); err != nil || ok {
				if ok {
					_ = lock.Unlock()
				}
				t.Fatal("consent outside installation lock", err)
			}
			return false
		}}
		_, err := Run(t.Context(), p.Options)
		if !errors.Is(err, ErrDockerDeclined) || calls != 1 || readFixture(t, path) != raw {
			t.Fatal("Docker cancellation failed", err)
		}
		p.Gateway.ConfirmDocker = func() bool { calls++; return true }
		if p.selectPackage() != nil || calls != 2 || p.Distribution != nil || readFixture(t, path) != raw {
			t.Fatal("Docker choice failed")
		}
	}
}

func TestInstallerSteps(t *testing.T) {
	cause := os.ErrPermission
	err := StepFailure("install", errors.Join(StepFailure("binary", cause), errors.New("private diagnostic")))
	var f *StepError
	if !errors.Is(err, cause) || !errors.As(err, &f) || f.Step != "binary" || f.Reason != "permission" {
		t.Fatal("lost step or cause")
	}
	_, err = Run(t.Context(), Options{Gateway: &EmbeddedGateway{}})
	if !errors.As(err, &f) || f.Step != "prepare" {
		t.Fatal("missing validation step")
	}
}
