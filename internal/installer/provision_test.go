package installer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(data string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data)), ContentLength: -1}
}
func artifact(data string) Artifact {
	return Artifact{SHA256: digest([]byte(data)), Size: int64(len(data)), Sources: []string{"https://cn.example.invalid/runtime", "https://backup.example.invalid/runtime"}}
}

func TestArtifactSourcesAndCache(t *testing.T) {
	a := artifact("verified")
	dir := t.TempDir()
	if err := config.RestrictDir(dir); err != nil {
		t.Fatal(err)
	}
	var calls []string
	tr := roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Cache-Control") != "no-cache, no-store" || r.Method != "GET" {
			t.Fatal("unexpected request")
		}
		calls = append(calls, r.URL.String())
		if r.URL.Host == "cn.example.invalid" {
			return response("corrupt!"), nil
		}
		return response("verified"), nil
	})
	for range 2 {
		f, err := a.stage(t.Context(), dir, tr)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(f)
		f.Close()
		if err != nil || string(b) != "verified" {
			t.Fatal("incorrect verified payload")
		}
	}
	if !slices.Equal(calls, a.Sources) {
		t.Fatal("unexpected source order or cache miss")
	}
	// Simulate a corrupt read-only entry without clearing its read-only bit.
	a = artifact("repaired")
	path := filepath.Join(dir, a.SHA256)
	if err := os.WriteFile(path, []byte("corrupt!"), 0400); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm()&0200 != 0 {
		t.Fatal("fixture must be read-only", err)
	}
	for _, payload := range []string{"corrupt!", "verified-extra", "short", "redirect"} {
		count := 0
		_, err := a.stage(t.Context(), dir, roundTrip(func(r *http.Request) (*http.Response, error) {
			count++
			res := response(payload)
			if payload == "redirect" {
				res.StatusCode = 302
				res.Header = http.Header{"Location": {"https://elsewhere.invalid/"}}
			}
			return res, nil
		}))
		if !errors.Is(err, ErrIntegrity) || count != 2 {
			t.Fatal("accepted invalid response or followed redirect", err)
		}
	}
	f, err := a.stage(t.Context(), dir, roundTrip(func(*http.Request) (*http.Response, error) { return response("repaired"), nil }))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(f)
	f.Close()
	st, e := os.Stat(path)
	if err != nil || string(b) != "repaired" || e != nil || st.Mode().Perm()&0200 != 0 || readFixture(t, path) != "repaired" {
		t.Fatal("read-only cache repair failed", err, e)
	}
	for _, source := range []string{"http://wrong.invalid/a", "https://wrong.invalid/a?x", "https://wrong.invalid/../a", "file:///tmp/blob", "https://wrong.invalid/a#b"} {
		b := a
		b.Sources = []string{source}
		if b.Validate() == nil {
			t.Fatal("invalid source")
		}
	}
}

type fakePlatform struct {
	requirement Prerequisite
	events      []string
	prior       string
	failRestore bool
	crash       bool
}

func (f *fakePlatform) Preflight(context.Context) (Prerequisite, error) { return f.requirement, nil }
func (f *fakePlatform) ArmResume(context.Context) error {
	f.events = append(f.events, "arm")
	return nil
}
func (f *fakePlatform) Enable(context.Context) error {
	f.events = append(f.events, "enable")
	f.requirement = WaitingForRestart
	return nil
}
func (f *fakePlatform) DisarmResume(context.Context) error {
	f.events = append(f.events, "disarm")
	return nil
}
func (f *fakePlatform) Trial(ctx context.Context, root string, r io.Reader, sha string) error {
	b, e := io.ReadAll(r)
	if e != nil || digest(b) != sha {
		return ErrIntegrity
	}
	f.events = append(f.events, "trial")
	if f.crash {
		panic("power loss")
	}
	return nil
}
func (f *fakePlatform) Restore(ctx context.Context, root, prior string) error {
	f.prior = prior
	f.events = append(f.events, "restore")
	if f.failRestore {
		return errors.New("restore failed")
	}
	return ctx.Err()
}

func doctorReady(_ context.Context, root string) (any, error) {
	cfg, _ := config.Load(root)
	if cfg.Backend == "" {
		cfg.Backend = "docker"
	}
	return map[string]any{"install_id": cfg.InstallID, "runtime_backend": cfg.Backend, "runtime_generation": cfg.Generation, "engine": map[string]any{"managed": true}, "pool": map[string]any{"ready": true}, "runtime_recovery_pending": false, "checks": map[string]any{"control_api": "ready", "engine_api": "ready", "recovery_mode": false, "safe_mode": false}}, nil
}
func distribution(f *fakePlatform, data string) *Distribution {
	return &Distribution{Platform: f, Artifact: artifact(data), transport: roundTrip(func(*http.Request) (*http.Response, error) { return response(data), nil })}
}

func TestProvisionRebootAndDesktop(t *testing.T) {
	p := sandbox(t)
	p.NoHosts = true
	t.Setenv("SEENZUS_GATEWAY_LISTEN", "127.0.0.1:19011")
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
	f := &fakePlatform{requirement: NeedsEnable}
	p.Distribution = distribution(f, "runtime")
	p.Doctor = doctorReady
	var opened []string
	p.OpenWeb = func(url string) error { opened = append(opened, url); return nil }
	if _, err := Run(t.Context(), p.Options); !errors.Is(err, ErrRestartRequired) {
		t.Fatal(err)
	}
	absent(t, p.data)
	absent(t, p.binary)
	state, err := p.checkpoint()
	if err != nil || state.Phase != "reboot" || !state.OpenWeb || !slices.Equal(f.events, []string{"arm", "enable"}) || len(opened) != 0 {
		t.Fatal("no durable reboot checkpoint", err)
	}
	// A new installer process reconstructs the trusted plan. No network is needed.
	p.ResumeWeb, p.OpenWeb = p.OpenWeb, nil
	f = &fakePlatform{}
	p.Distribution = distribution(f, "runtime")
	p.Distribution.transport = roundTrip(func(*http.Request) (*http.Response, error) { t.Fatal("redownloaded verified content"); return nil, nil })
	if _, err = Run(t.Context(), p.Options); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(opened, []string{"http://127.0.0.1:19011/"}) || !slices.Equal(f.events, []string{"trial", "disarm"}) {
		t.Fatal(opened, f.events)
	}
	p.OpenWeb = nil
	if _, err = Run(t.Context(), p.Options); err != nil {
		t.Fatal(err)
	}
	if state, e := p.checkpoint(); e != nil || state.OpenWeb {
		t.Fatal("stale desktop intent")
	}
	if len(f.events) != 2 || len(opened) != 1 {
		t.Fatal("agent repeated trial or launched browser")
	}
}

func TestProvisionCrashRollbackAndOwnership(t *testing.T) {
	p := sandbox(t)
	p.NoHosts = true
	f := &fakePlatform{}
	p.Distribution = distribution(f, "stable")
	p.Doctor = doctorReady
	if _, err := Run(t.Context(), p.Options); err != nil {
		t.Fatal(err)
	}
	if err := config.Update(p.data, func(s *config.Settings) { s.Desired = false }); err != nil {
		t.Fatal(err)
	}
	before, err := config.Load(p.data)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"private/seenzus-binding.json", "private/agents.json", "devices.db"} {
		writeFixture(t, filepath.Join(p.data, name), "keep")
	}
	f.events = nil
	f.crash = true
	p.Distribution = distribution(f, "new")
	func() {
		defer func() {
			if recover() != "power loss" {
				t.Fatal("expected interrupted trial")
			}
		}()
		Run(t.Context(), p.Options)
	}()
	state, e := p.checkpoint()
	if e != nil || state.Phase != "trial" || state.Active != artifact("stable").SHA256 {
		t.Fatal("lost active runtime", e)
	}
	f.crash = false
	f.failRestore = true
	if _, e = Run(t.Context(), p.Options); e == nil || !slices.Equal(f.events, []string{"trial", "restore"}) {
		t.Fatal("failed rollback allowed activation")
	}
	f.failRestore = false
	p.OpenWeb = func(string) error { t.Fatal("opened browser before health check"); return nil }
	p.Doctor = func(context.Context, string) (any, error) { return nil, nil }
	if _, e = Run(t.Context(), p.Options); e == nil {
		t.Fatal("unhealthy trial committed")
	}
	state, e = p.checkpoint()
	if got, err := config.Load(p.data); err != nil || got.Desired {
		t.Fatal("did not restore stopped deployment", err)
	}
	if e != nil || state.Active != artifact("stable").SHA256 || state.Phase != "preparing" || f.prior != state.Active || !slices.Equal(f.events, []string{"trial", "restore", "restore", "trial", "restore"}) {
		t.Fatal("rollback state", e, f.events)
	}
	if e = config.Update(p.data, func(s *config.Settings) { s.InstallID = "other" }); e != nil {
		t.Fatal(e)
	}
	if _, e = Run(t.Context(), p.Options); e == nil || len(f.events) != 5 {
		t.Fatal("wrong gateway resumed")
	}
	if e = config.Update(p.data, func(s *config.Settings) { s.InstallID = before.InstallID }); e != nil {
		t.Fatal(e)
	}
	p.Doctor = doctorReady
	p.OpenWeb = nil
	if _, e = Run(t.Context(), p.Options); e != nil {
		t.Fatal(e)
	}
	after, e := config.Load(p.data)
	if e != nil || before.InstallID != after.InstallID {
		t.Fatal("identity changed")
	}
	for _, name := range []string{"private/seenzus-binding.json", "private/agents.json", "devices.db"} {
		if readFixture(t, filepath.Join(p.data, name)) != "keep" {
			t.Fatal("lost gateway data")
		}
	}
}

func TestProvisionRejectsInvalidInput(t *testing.T) {
	p := sandbox(t)
	f := &fakePlatform{}
	p.Distribution = distribution(f, "bad")
	p.Doctor = doctorReady
	p.Distribution.Artifact = artifact("new")
	if _, e := Run(t.Context(), p.Options); !errors.Is(e, ErrIntegrity) || len(f.events) != 0 {
		t.Fatal("unchecked trial", e)
	}
	absent(t, p.binary)
	absent(t, p.data)
	p.Distribution = distribution(f, "different")
	if _, e := Run(t.Context(), p.Options); e != nil {
		t.Fatal("failed download retained package affinity", e)
	}
	p = sandbox(t)
	p.Doctor = doctorReady
	p.Distribution = distribution(f, "new")
	p.DryRun = true
	if _, e := Run(t.Context(), p.Options); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(p.binary); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("dry run wrote files")
	}
}

func TestResumeInterruptedHostInstall(t *testing.T) {
	p := sandbox(t)
	p.NoHosts = true
	if _, e := Run(t.Context(), p.Options); e != nil {
		t.Fatal(e)
	}
	r, ok, e := p.load()
	if e != nil || !ok || r.Installing {
		t.Fatal("initial receipt", e)
	}
	before, e := config.Load(p.data)
	if e != nil {
		t.Fatal(e)
	}
	r.Installing = true
	intent, e := json.Marshal(r)
	if e != nil {
		t.Fatal(e)
	}
	if e = atomicFile(p.state, intent, 0600); e != nil {
		t.Fatal(e)
	}
	if e = os.Remove(p.unit); e != nil {
		t.Fatal(e)
	}
	writeFixture(t, p.launcher, "foreign")
	if _, e = Run(t.Context(), p.Options); e == nil {
		t.Fatal("modified launcher adopted")
	}
	if readFixture(t, p.launcher) != "foreign" {
		t.Fatal("modified launcher overwritten")
	}
	if e = os.Remove(p.launcher); e != nil {
		t.Fatal(e)
	}
	if _, e = Run(t.Context(), p.Options); e != nil {
		t.Fatal(e)
	}
	after, ok, e := p.load()
	if e != nil || !ok || after.Installing || p.verifyFiles(after) != nil || !after.AddedPath {
		t.Fatal("incomplete resumed install", e)
	}
	current, e := config.Load(p.data)
	if e != nil || current.InstallID != before.InstallID {
		t.Fatal("changed identity")
	}
	// A configured root without its authority must never be initialized again.
	auth := filepath.Join(p.data, "private", "daemon.json")
	if e = os.Rename(auth, auth+".fixture"); e != nil {
		t.Fatal(e)
	}
	if _, e = Run(t.Context(), p.Options); e == nil {
		t.Fatal("reopened gateway authority")
	}
	absent(t, auth)
}
