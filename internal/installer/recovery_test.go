package installer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

type fixtureAdapter struct{ engine.Runtime }

func (fixtureAdapter) Info() engine.RuntimeInfo {
	return engine.RuntimeInfo{Backend: "fixture", ContractVersion: 1, Managed: true}
}
func (fixtureAdapter) Preflight(context.Context) error { return nil }
func init() {
	engine.RegisterRuntime("fixture", func(c *engine.Client) engine.Runtime { return fixtureAdapter{engine.Docker(c)} })
}

func TestR2NonDockerPreflightAndPersistence(t *testing.T) {
	old := engine.ReleaseEngine
	defer func() { engine.ReleaseEngine = old }()
	engine.ReleaseEngine = config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	t.Setenv("PATH", t.TempDir())
	p := sandbox(t)
	p.NoHosts = true
	p.Doctor = doctorReady
	f := &fakePlatform{requirement: NeedsEnable}
	p.Distribution = distribution(f, "fixture package")
	p.Distribution.Backend = "fixture"
	if _, err := Run(t.Context(), p.Options); !errors.Is(err, ErrRestartRequired) {
		t.Fatal(err)
	}
	f.requirement = Available
	if _, err := Run(t.Context(), p.Options); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p.data)
	if err != nil || cfg.Backend != "fixture" || cfg.Generation == "" || !p.checks(t.Context())["fixture"] {
		t.Fatal("wrong adapter", err)
	}
	p.Distribution = nil
	if _, err := Run(t.Context(), p.Options); err != nil {
		t.Fatal(err)
	}
	p.Distribution = distribution(f, "foreign")
	p.Distribution.Backend = "unknown"
	if _, err := Run(t.Context(), p.Options); err == nil {
		t.Fatal("unknown backend fell back to Docker")
	}
}

func TestR2ResumeInitialIdentity(t *testing.T) {
	p := sandbox(t)
	p.NoHosts = true
	p.Doctor = doctorReady
	p.Distribution = distribution(&fakePlatform{}, "new")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	r := receipt{Installing: true, InitializingID: "seenzus-gateway-fixture", Binary: p.binary, Data: p.data, Mode: p.Mode, Scope: p.Scope, SHA256: digest(binary), UnitSHA256: digest(p.unitBytes()), LauncherSHA256: digest([]byte(launcherScript))}
	save := func(path string, value any) {
		b, e := json.Marshal(value)
		if e != nil {
			t.Fatal(e)
		}
		if e = atomicFile(path, b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	save(p.state, r)
	cfg := config.Settings{InstallID: "other", Initializing: true, Listen: "127.0.0.1:9792", EnginePort: 18123, BrokerPort: 1883, Update: config.DefaultUpdate()}
	save(filepath.Join(p.data, "config.json"), cfg)
	if _, e := Run(t.Context(), p.Options); e == nil {
		t.Fatal("foreign reservation accepted")
	}
	cfg.InstallID = r.InitializingID
	save(filepath.Join(p.data, "config.json"), cfg)
	if e := config.Init(p.data, cfg); e == nil {
		t.Fatal("unrelated initializer succeeded")
	}
	auth := filepath.Join(p.data, "private", "daemon.json")
	absent(t, auth)
	if _, e := Run(t.Context(), p.Options); e != nil {
		t.Fatal(e)
	}
	after, err := config.Load(p.data)
	if err != nil || after.Initializing || after.InstallID != cfg.InstallID || !p.ownsData() {
		t.Fatal("lost identity", err)
	}
	if err = os.Rename(auth, auth+".fixture"); err != nil {
		t.Fatal(err)
	}
	save(p.state, r)
	if _, e := Run(t.Context(), p.Options); e == nil {
		t.Fatal("stale receipt re-keyed completed gateway")
	}
	if e := config.InitInstall(p.data, cfg, cfg.InstallID); e == nil {
		t.Fatal("reopened completed gateway")
	}
	absent(t, auth)
}

func TestR2DoctorRollbackAndCrash(t *testing.T) {
	p := sandbox(t)
	p.NoHosts = true
	p.Distribution = distribution(&fakePlatform{}, "old")
	registration := filepath.Join(p.Sandbox, "registration")
	p.Doctor = func(ctx context.Context, root string) (any, error) {
		r, ok, e := p.load()
		if e != nil || !ok || !r.Installing || readFixture(t, registration) != "running" {
			t.Fatal("premature receipt", e)
		}
		return nil, errors.New("offline")
	}
	if _, e := Run(t.Context(), p.Options); e == nil {
		t.Fatal("not ready")
	}
	for _, path := range []string{registration, p.state, p.binary, p.unit, filepath.Join(p.Sandbox, "path.txt")} {
		absent(t, path)
	}
	p.Doctor = doctorReady
	if _, e := Run(t.Context(), p.Options); e != nil {
		t.Fatal(e)
	}
	old, _ := doctorReady(t.Context(), p.data)
	oldCfg, e := config.Load(p.data)
	if e != nil {
		t.Fatal(e)
	}
	writeFixture(t, registration, "stopped")
	if e = config.Update(p.data, func(s *config.Settings) { s.Desired = false }); e != nil {
		t.Fatal(e)
	}
	p.Distribution = distribution(&fakePlatform{}, "next")
	p.Doctor = func(context.Context, string) (any, error) { panic("interrupted after activation") }
	func() {
		defer func() {
			if recover() != "interrupted after activation" {
				t.Fatal("did not interrupt")
			}
		}()
		Run(t.Context(), p.Options)
	}()
	st, e := p.checkpoint()
	if e != nil || st.Phase != "trial" || st.Host == nil || st.Host.Running || st.Host.Desired || !st.Host.Registered || st.Host.Generation != oldCfg.Generation {
		t.Fatal("lost stopped state", e)
	}
	p.Doctor = func(context.Context, string) (any, error) { return old, nil }
	if _, e = Run(t.Context(), p.Options); e == nil {
		t.Fatal("old doctor promoted trial")
	}
	restored, e := config.Load(p.data)
	if e != nil || restored.Desired || restored.Generation != oldCfg.Generation || readFixture(t, registration) != "stopped" {
		t.Fatal("lost stopped registration", e)
	}
	p.Doctor = func(ctx context.Context, root string) (any, error) {
		data, _ := doctorReady(ctx, root)
		data.(map[string]any)["install_id"] = "other"
		return data, nil
	}
	if _, e = Run(t.Context(), p.Options); e == nil {
		t.Fatal("accepted another gateway")
	}
}

func TestR2CacheHandleAndChunks(t *testing.T) {
	dir := t.TempDir()
	if e := config.RestrictDir(dir); e != nil {
		t.Fatal(e)
	}
	payload := strings.Repeat("x", 1<<20) + "tail"
	a := artifact(payload)
	tr := roundTrip(func(*http.Request) (*http.Response, error) { return response(payload), nil })
	f, e := a.stage(t.Context(), dir, tr)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	path := filepath.Join(dir, a.SHA256)
	st, e := os.Stat(path)
	if e != nil || st.Mode().Perm()&0200 != 0 {
		t.Fatal("writable cache", e)
	}
	if _, ok := any(f).(io.Writer); ok {
		t.Fatal("writable input")
	}
	if e = os.Chmod(path, 0600); e != nil {
		t.Fatal(e)
	}
	writeFixture(t, path, strings.Repeat("x", 1<<20)+"edit")
	got, e := io.ReadAll(f)
	if !errors.Is(e, ErrIntegrity) || string(got) != payload[:1<<20] || f.complete() {
		t.Fatal("modified chunk escaped")
	}
	f.Close()
	link := filepath.Join(dir, "alias")
	if e = os.Link(path, link); e != nil {
		t.Fatal(e)
	}
	if _, e = a.stage(t.Context(), dir, tr); e == nil {
		t.Fatal("accepted hard-linked cache")
	}
}

func TestR2CacheLink(t *testing.T) {
	dir := t.TempDir()
	if e := config.RestrictDir(dir); e != nil {
		t.Fatal(e)
	}
	a := artifact("ok")
	target := filepath.Join(t.TempDir(), "foreign")
	writeFixture(t, target, "ok")
	if e := os.Symlink(target, filepath.Join(dir, a.SHA256)); e != nil {
		if runtime.GOOS != "windows" {
			t.Fatal(e)
		}
		// Without the symlink privilege exercise the same reparse boundary via
		// an unprivileged junction to another isolated directory.
		alias := filepath.Join(t.TempDir(), "linked-cache")
		if err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", alias, dir).Run(); err != nil {
			t.Fatal(err)
		}
		dir = alias
	}
	if _, e := a.stage(t.Context(), dir, roundTrip(func(*http.Request) (*http.Response, error) { t.Fatal("unsafe cache redownload"); return nil, nil })); e == nil {
		t.Fatal("accepted symlink")
	}
	if readFixture(t, target) != "ok" {
		t.Fatal("modified external file")
	}
}

func TestR2WildcardBrowser(t *testing.T) {
	p := sandbox(t)
	p.NoHosts = true
	p.Doctor = doctorReady
	t.Setenv("SEENZUS_GATEWAY_LISTEN", "[::]:9792")
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "fixture")
	var opened string
	p.OpenWeb = func(url string) error { opened = url; return nil }
	if _, e := Run(t.Context(), p.Options); e != nil || opened != "https://127.0.0.1:9792/" {
		t.Fatal(opened, e)
	}
}
