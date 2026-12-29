package installer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestR3HostOnlyResume(t *testing.T) {
	for _, same := range []bool{false, true} {
		name := "plain"
		if same {
			name = "active-package"
		}
		t.Run(name, func(t *testing.T) {
			p := sandbox(t)
			p.NoHosts = true
			p.Doctor = doctorReady
			f := &fakePlatform{}
			if same {
				p.Distribution = distribution(f, "stable")
			}
			if _, err := Run(t.Context(), p.Options); err != nil {
				t.Fatal(err)
			}
			if err := config.Update(p.data, func(c *config.Settings) { c.Desired = false }); err != nil {
				t.Fatal(err)
			}
			registration := filepath.Join(p.Sandbox, "registration")
			writeFixture(t, registration, "stopped")
			p.Doctor = func(context.Context, string) (any, error) { panic("lost power") }
			func() {
				defer func() {
					if recover() != "lost power" {
						t.Fatal("did not interrupt")
					}
				}()
				Run(t.Context(), p.Options)
			}()
			state, err := p.checkpoint()
			if err != nil || state.Phase != "activating" || state.Host == nil || state.Host.Desired || state.Host.Running || !state.Host.Registered {
				t.Fatal("missing original state", err)
			}
			p.Doctor = func(context.Context, string) (any, error) { return nil, errors.New("not healthy") }
			if _, err = Run(t.Context(), p.Options); err == nil {
				t.Fatal("unexpected promotion")
			}
			cfg, err := config.Load(p.data)
			if err != nil || cfg.Desired || readFixture(t, registration) != "stopped" {
				t.Fatal("resumed with changed baseline", err)
			}
			if same && len(f.events) != 1 {
				t.Fatal("same package retried runtime switch", f.events)
			}
		})
	}
}

func TestR3RollbackBeforeReady(t *testing.T) {
	for _, mode := range []string{"power-loss", "write-failure", "after-rename"} {
		t.Run(mode, func(t *testing.T) {
			p := sandbox(t)
			path := filepath.Join(p.Sandbox, "path.txt")
			hosts := filepath.Join(p.Sandbox, "hosts")
			original := readFixture(t, hosts)
			writeFixture(t, path, "prior;")
			p.Doctor = doctorReady
			f := &fakePlatform{}
			p.Distribution = distribution(f, "candidate")
			failure := errors.New("ready write failed")
			run := func() error {
				return p.provision(t.Context(), func(tx *transaction) error {
					p.tx = tx
					if err := p.applyInstall(t.Context(), receipt{}, false, map[string]any{}); err != nil {
						return err
					}
					r, exists, e := p.load()
					if e != nil || !exists || !r.AddedPath || !r.Hosts || r.Installing || readFixture(t, path) == "prior;" || readFixture(t, hosts) == original {
						t.Fatal("did not reach commit boundary", e)
					}
					save := tx.save
					tx.save = func() error {
						if mode == "power-loss" {
							panic("lost power")
						}
						if mode == "after-rename" {
							if err := save(); err != nil {
								t.Fatal(err)
							}
						}
						return failure
					}
					return nil
				})
			}
			if mode == "power-loss" {
				func() {
					defer func() {
						if recover() != "lost power" {
							t.Fatal("missing interruption")
						}
					}()
					run()
				}()
				replay, err := prepare(p.Options)
				if err != nil {
					t.Fatal(err)
				}
				if err = replay.recoverInstall(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err = replay.recoverInstall(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else if err := run(); !errors.Is(err, failure) {
				t.Fatal("missing commit error", err)
			}
			state, err := p.checkpoint()
			if err != nil || state.Host != nil || state.Changes != nil {
				t.Fatal("unfinished replay", err)
			}
			if mode == "after-rename" {
				if state.Phase != "ready" || state.Active != p.Distribution.Artifact.SHA256 || len(f.events) != 1 || readFixture(t, path) == "prior;" || readFixture(t, hosts) == original {
					t.Fatal("rolled back published ready record")
				}
				return
			}
			if len(f.events) != 2 || f.events[1] != "restore" || state.Active != "" {
				t.Fatal("did not restore deployment")
			}
			if readFixture(t, path) != "prior;" || readFixture(t, hosts) != original {
				t.Fatal("leaked host changes")
			}
			for _, file := range []string{p.binary, p.state, p.launcher, p.unit, filepath.Join(p.Sandbox, "registration")} {
				absent(t, file)
			}
			cfg, err := config.Load(p.data)
			if err != nil || cfg.Desired || cfg.Generation != "" {
				t.Fatal("lost retained data or Desired", err)
			}
		})
	}
}

func TestR3RestoreExistingReceipt(t *testing.T) {
	p := sandbox(t)
	p.NoHosts = true
	p.Doctor = doctorReady
	if _, err := Run(t.Context(), p.Options); err != nil {
		t.Fatal(err)
	}
	before := readFixture(t, p.state)
	old, installed, err := p.load()
	if err != nil || !installed {
		t.Fatal(err)
	}
	p.NoHosts = false
	hosts := filepath.Join(p.Sandbox, "hosts")
	original := readFixture(t, hosts)
	failure := errors.New("interrupted")
	err = p.provision(t.Context(), func(tx *transaction) error {
		p.tx = tx
		if e := p.applyInstall(t.Context(), old, true, map[string]any{}); e != nil {
			return e
		}
		if readFixture(t, p.state) == before {
			t.Fatal("receipt unchanged")
		}
		return failure
	})
	if !errors.Is(err, failure) || readFixture(t, p.state) != before || readFixture(t, hosts) != original {
		t.Fatal("did not restore original receipt", err)
	}
}

func TestR3FailedDownloadDoesNotReserveHost(t *testing.T) {
	for _, action := range []string{"install", "uninstall", "other-package"} {
		t.Run(action, func(t *testing.T) {
			p := sandbox(t)
			p.NoHosts = true
			if _, err := Run(t.Context(), p.Options); err != nil {
				t.Fatal(err)
			}
			before := readFixture(t, p.state)
			opts := p.Options
			f := &fakePlatform{}
			p.Doctor = doctorReady
			p.Distribution = distribution(f, "corrupt")
			p.Distribution.Artifact = artifact("desired")
			if _, err := Run(t.Context(), p.Options); !errors.Is(err, ErrIntegrity) {
				t.Fatal(err)
			}
			state, err := p.checkpoint()
			if err != nil || state.Pending != "" || len(f.events) != 0 || readFixture(t, p.state) != before {
				t.Fatal("failed download touched deployment", err)
			}
			// Simulate the older installer which persisted preparing before download.
			state.Pending, state.Phase = artifact("desired").SHA256, "preparing"
			if err = p.saveCheckpoint(&state); err != nil {
				t.Fatal(err)
			}
			switch action {
			case "uninstall":
				opts.Uninstall = true
			case "other-package":
				opts.Doctor = doctorReady
				opts.Distribution = distribution(f, "different")
			}
			if _, err = Run(t.Context(), opts); err != nil {
				t.Fatal(err)
			}
			state, err = p.checkpoint()
			if err != nil || state.Pending != "" {
				t.Fatal("stale download retained", err)
			}
			if opts.Uninstall {
				absent(t, p.state)
			}
			if opts.Distribution != nil && state.Active != opts.Distribution.Artifact.SHA256 {
				t.Fatal("new package not activated")
			}
		})
	}
}

func TestR3ArmedResumeStillPinned(t *testing.T) {
	p := sandbox(t)
	p.Doctor = doctorReady
	p.Distribution = distribution(&fakePlatform{requirement: WaitingForRestart}, "reserved")
	if _, e := Run(t.Context(), p.Options); !errors.Is(e, ErrRestartRequired) {
		t.Fatal(e)
	}
	for _, next := range []*Distribution{nil, distribution(&fakePlatform{}, "other")} {
		p.Distribution = next
		if _, err := Run(t.Context(), p.Options); err == nil {
			t.Fatal("abandoned armed restart")
		}
	}
	absent(t, p.state)
	if _, err := os.Stat(p.data); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created data")
	}
}
