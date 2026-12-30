package installer

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/gofrs/flock"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

type unavailableRuntime struct{ repairEngine }

func (*unavailableRuntime) Preflight(context.Context) error { return errors.ErrUnsupported }

func TestDesktopPreflightBeforeReservation(t *testing.T) {
	p := sandbox(t)
	p.NoHosts = true
	p.Gateway = &EmbeddedGateway{Bytes: []byte("console"), SHA256: digest([]byte("console"))}
	p.sandboxRuntime = &unavailableRuntime{}
	p.Doctor = doctorReady
	p.OpenWeb = func(string) error { t.Fatal("unexpected browser"); return nil }
	if _, err := Run(t.Context(), p.Options); !errors.Is(err, errors.ErrUnsupported) {
		t.Fatal(err)
	}
	absent(t, p.data)
	absent(t, p.binary)
	absent(t, p.state)
}

func TestDesktopOfflineResume(t *testing.T) {
	p := sandbox(t)
	p.NoHosts = true
	p.Gateway = &EmbeddedGateway{Bytes: []byte("console"), SHA256: digest([]byte("console"))}
	p.Doctor = doctorReady
	opened := 0
	t.Setenv("SEENZUS_GATEWAY_LISTEN", "[::1]:19543")
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
	p.OpenWeb = func(url string) error {
		opened++
		if url != "http://[::1]:19543/" {
			t.Fatal(url)
		}
		return nil
	}
	f := &fakePlatform{requirement: NeedsEnable}
	p.Distribution = distribution(f, "payload")
	a := &p.Distribution.Artifact
	a.Sources = nil
	a.OfflinePath = filepath.Join(p.Sandbox, "runtime.bin")
	p.Distribution.transport = roundTrip(func(*http.Request) (*http.Response, error) { t.Fatal("unexpected network"); return nil, nil })
	writeFixture(t, a.OfflinePath, "changed")
	run := func() error { _, err := Run(t.Context(), p.Options); return err }
	var failure *StepError
	if err := run(); !errors.Is(err, ErrIntegrity) || !errors.As(err, &failure) ||
		failure.Step != "artifact" || failure.Reason != "integrity" || len(f.events) > 0 {
		t.Fatal("corrupt runtime enabled")
	}
	writeFixture(t, a.OfflinePath, "payload")
	if err := run(); !errors.Is(err, ErrRestartRequired) || opened != 0 {
		t.Fatal("missing restart", err)
	}
	// Simulate a relocated installer with only the core's authenticated cache.
	a.OfflinePath = filepath.Join(p.Sandbox, "missing.bin")
	p.ResumeOnly = true
	original := a.SHA256
	a.SHA256 = digest([]byte("changed"))
	if run() == nil {
		t.Fatal("resumed foreign package")
	}
	a.SHA256 = original
	f.requirement = Available
	lock := flock.New(p.state + ".lock")
	if ok, err := lock.TryLock(); err != nil || !ok {
		t.Fatal(err)
	}
	busy := run()
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	var fault *config.Fault
	if !errors.As(busy, &fault) || fault.Code != "install_busy" || !slices.Equal(f.events, []string{"arm", "enable"}) {
		t.Fatal("consumed busy login", busy, f.events)
	}
	p.Doctor = func(context.Context, string) (any, error) { return nil, context.DeadlineExceeded }
	if err := run(); !errors.Is(err, context.DeadlineExceeded) || opened != 0 || !slices.Equal(f.events, []string{"arm", "enable", "trial", "restore"}) {
		t.Fatal("lost login on transient doctor failure", err, f.events)
	}
	if state, err := p.checkpoint(); err != nil || state.Phase != "reboot" || state.Pending != original {
		t.Fatal(state.Phase, err)
	}
	p.Doctor = doctorReady
	if e := run(); e != nil || opened != 1 || readFixture(t, p.binary) != "console" {
		t.Fatal(e, opened)
	}
	if !slices.Equal(f.events, []string{"arm", "enable", "trial", "restore", "trial", "disarm"}) {
		t.Fatal(f.events)
	}
	if err := run(); err != nil || opened != 1 {
		t.Fatal("replayed completed login")
	}
}

type transientDisarm struct {
	*fakePlatform
	attempts int
}

func (f *transientDisarm) DisarmResume(ctx context.Context) error {
	f.attempts++
	if f.attempts == 1 {
		return errors.New("temporary login entry deletion failure")
	}
	return f.fakePlatform.DisarmResume(ctx)
}

func TestDesktopRetryDisarmAfterReady(t *testing.T) {
	p := sandbox(t)
	p.NoHosts = true
	p.Gateway = &EmbeddedGateway{Bytes: []byte("console"), SHA256: digest([]byte("console"))}
	p.Doctor = doctorReady
	t.Setenv("SEENZUS_GATEWAY_LISTEN", "127.0.0.1:19544")
	t.Setenv("SEENZUS_GATEWAY_TLS_CERT", "")
	var opened []string
	p.OpenWeb = func(url string) error { opened = append(opened, url); return nil }
	f := &transientDisarm{fakePlatform: &fakePlatform{requirement: WaitingForRestart}}
	p.Distribution = distribution(f.fakePlatform, "payload")
	p.Distribution.Platform = f
	if _, err := Run(t.Context(), p.Options); !errors.Is(err, ErrRestartRequired) {
		t.Fatal(err)
	}
	p.ResumeOnly = true
	f.requirement = Available
	if _, err := Run(t.Context(), p.Options); err != nil || f.attempts != 1 || !slices.Equal(opened, []string{"http://127.0.0.1:19544/"}) {
		t.Fatal("cleanup masked successful activation", err, f.attempts, opened)
	}
	if state, err := p.checkpoint(); err != nil || state.Phase != "ready" || state.Pending != "" {
		t.Fatal(state.Phase, err)
	}
	p.Doctor = func(context.Context, string) (any, error) { t.Fatal("repeated doctor"); return nil, nil }
	if _, err := Run(t.Context(), p.Options); err != nil || f.attempts != 2 || len(opened) != 1 ||
		!slices.Equal(f.events, []string{"arm", "trial", "disarm"}) {
		t.Fatal("expected cleanup only", err, f.events, opened)
	}
}

type rejectingPlatform struct {
	*fakePlatform
	refusal error
}

func (f rejectingPlatform) Enable(context.Context) error { return f.refusal }

func TestDesktopDeclinedEnableReleasesReservation(t *testing.T) {
	for _, action := range []string{"other-package", "uninstall", "canceled-command"} {
		t.Run(action, func(t *testing.T) {
			p := sandbox(t)
			p.NoHosts = true
			p.Gateway = &EmbeddedGateway{Bytes: []byte("console"), SHA256: digest([]byte("console"))}
			p.Doctor = doctorReady
			p.OpenWeb = func(string) error { return nil }
			run := func() error { _, err := Run(t.Context(), p.Options); return err }
			if action == "uninstall" {
				p.Distribution = distribution(&fakePlatform{}, "prior")
				if err := run(); err != nil {
					t.Fatal(err)
				}
			}
			f := &fakePlatform{requirement: NeedsEnable}
			refusal := ErrEnableDeclined
			if action == "canceled-command" {
				refusal = context.Canceled
			}
			p.Distribution = distribution(f, "declined")
			p.Distribution.Platform = rejectingPlatform{f, refusal}
			if err := run(); !errors.Is(err, refusal) {
				t.Fatal(err)
			}
			state, err := p.checkpoint()
			if err != nil {
				t.Fatal(err)
			}
			if action == "canceled-command" {
				if state.Phase != "reboot" || state.Pending == "" || !slices.Equal(f.events, []string{"arm"}) {
					t.Fatal("abandoned potentially active command")
				}
				return
			}
			if state.Pending != "" || state.Backend != "" || state.ResumeArmed || !slices.Equal(f.events, []string{"arm", "disarm"}) {
				t.Fatal(state.Phase, f.events)
			}
			if action == "uninstall" {
				if state.Phase != "ready" || state.Active != artifact("prior").SHA256 || state.Identity == "" {
					t.Fatal("lost prior runtime")
				}
				p.Options = Options{Sandbox: p.Sandbox, Yes: true, Uninstall: true, NoHosts: true}
				if err := run(); err != nil {
					t.Fatal(err)
				}
				absent(t, p.state)
			} else {
				if state.Phase != "idle" {
					t.Fatal(state.Phase)
				}
				absent(t, p.data)
				p.Distribution = distribution(&fakePlatform{}, "different")
				if err := run(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestDesktopPreservesConfiguredGateway(t *testing.T) {
	p := sandbox(t)
	p.NoHosts = true
	p.Doctor = doctorReady
	p.Gateway = &EmbeddedGateway{Bytes: []byte("console"), SHA256: digest([]byte("invalid"))}
	opened := 0
	p.OpenWeb = func(string) error { opened++; return nil }
	run := func() error { _, err := Run(t.Context(), p.Options); return err }
	if !errors.Is(run(), ErrIntegrity) {
		t.Fatal("accepted changed gateway")
	}
	absent(t, p.data)
	p.Gateway.SHA256 = digest(p.Gateway.Bytes)
	if e := run(); e != nil {
		t.Fatal(e)
	}
	code, e := config.IssueOwnerCode(p.data)
	if e != nil {
		t.Fatal(e)
	}
	if e = config.AuthenticateOwner(p.data, "owner", "fixture password", code, true); e != nil {
		t.Fatal(e)
	}
	if e = config.Update(p.data, func(cfg *config.Settings) {
		cfg.OwnerSetup = false
		cfg.Connectors = []string{"fixture"}
	}); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"private/seenzus-binding.json", "devices.fixture", "permissions.fixture"} {
		writeFixture(t, filepath.Join(p.data, name), "preserved")
	}
	before := map[string]string{}
	for _, name := range []string{"config.json", "local-owner.json", "private/daemon.json", "private/seenzus-binding.json", "devices.fixture", "permissions.fixture"} {
		before[name] = digest([]byte(readFixture(t, filepath.Join(p.data, name))))
	}
	if e = run(); e != nil || opened != 2 {
		t.Fatal(e, opened)
	}
	p.Gateway = &EmbeddedGateway{Bytes: []byte("other"), SHA256: digest([]byte("other"))}
	if run() == nil || opened != 2 || readFixture(t, p.binary) != "console" {
		t.Fatal("changed existing installation")
	}
	if claimed, pending, err := config.OwnerState(p.data); err != nil || !claimed || pending {
		t.Fatal("owner lost", err)
	}
	if _, err := config.IssueOwnerCode(p.data); err == nil {
		t.Fatal("reopened initial setup")
	}
	for name, sum := range before {
		b, err := os.ReadFile(filepath.Join(p.data, name))
		if err != nil || digest(b) != sum {
			t.Fatal("changed", name)
		}
	}
}
