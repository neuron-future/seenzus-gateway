package installer

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

type repairEngine struct {
	engine.Runtime
	running, failStop bool
	starts, stops     int
}

func (*repairEngine) Info() engine.RuntimeInfo {
	return engine.RuntimeInfo{Backend: "fixture", Managed: true, ContractVersion: 1}
}
func (r *repairEngine) Running(context.Context) (bool, error) { return r.running, nil }
func (r *repairEngine) Start(context.Context) error           { r.starts++; r.running = true; return nil }
func (r *repairEngine) Stop(context.Context) error {
	r.stops++
	if r.failStop {
		return errors.New("engine busy")
	}
	r.running = false
	return nil
}

func TestR4HostRuntimeRollback(t *testing.T) {
	for _, mode := range []string{"first", "stopped", "same-package", "crash", "restart", "retry-stop"} {
		t.Run(mode, func(t *testing.T) {
			p := sandbox(t)
			p.NoHosts = true
			rt := &repairEngine{}
			p.sandboxRuntime = rt
			p.Doctor = doctorReady
			if mode == "same-package" {
				p.Distribution = distribution(&fakePlatform{}, "installed")
			}
			if mode != "first" {
				if _, err := Run(t.Context(), p.Options); err != nil {
					t.Fatal(err)
				}
				if err := config.Update(p.data, func(s *config.Settings) { s.Desired = false }); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(p.Sandbox, "registration"), "stopped")
			}
			rt.running = mode == "restart"
			rt.failStop = mode == "retry-stop"
			p.Doctor = func(context.Context, string) (any, error) {
				// The daemon has already changed the engine, independently of whether
				// the host registration itself is still running.
				rt.running = !rt.running
				if mode == "crash" {
					panic("power loss")
				}
				return nil, errors.New("doctor failed")
			}
			if mode == "crash" {
				func() {
					defer func() {
						if recover() != "power loss" {
							t.Fatal("did not interrupt")
						}
					}()
					Run(t.Context(), p.Options)
				}()
			} else if _, err := Run(t.Context(), p.Options); err == nil {
				t.Fatal("failed doctor accepted")
			}
			if mode == "crash" || rt.failStop {
				state, e := p.checkpoint()
				if e != nil || state.Host == nil || state.Host.Engine == nil || state.Host.Engine.Running || !rt.running {
					t.Fatal("missing durable engine state", e)
				}
				rt.failStop = false
				retry, e := prepare(p.Options)
				if e != nil {
					t.Fatal(e)
				}
				if e = retry.recoverInstall(t.Context()); e != nil {
					t.Fatal(e)
				}
				if e = retry.recoverInstall(t.Context()); e != nil {
					t.Fatal(e)
				}
			}
			if mode == "restart" {
				if !rt.running || rt.starts != 1 {
					t.Fatal("original running engine not restored")
				}
			} else if rt.running || rt.stops == 0 {
				t.Fatal("orphaned trial engine")
			}
			cfg, err := config.Load(p.data)
			if err != nil || cfg.Desired {
				t.Fatal("lost stopped policy", err)
			}
			if mode == "first" {
				absent(t, p.state)
				absent(t, filepath.Join(p.Sandbox, "registration"))
			}
		})
	}
}

// The signed-package fixture's docker ps reports no container until Restore
// returns the old engine. A provisional receipt also requires the wrong ZIP.
type interruptedRetention struct {
	*fakePlatform
	t        *testing.T
	restored bool
}

func (f *interruptedRetention) Trial(ctx context.Context, root string, r io.Reader, sum string) error {
	if err := f.fakePlatform.Trial(ctx, root, r, sum); err != nil {
		return err
	}
	if !f.restored {
		f.t.Setenv("GATEWAY_STOPPED", "1")
	}
	return nil
}
func (f *interruptedRetention) Restore(ctx context.Context, root, prior string) error {
	f.t.Setenv("GATEWAY_STOPPED", "")
	f.restored = true
	return f.fakePlatform.Restore(ctx, root, prior)
}

func TestR4RetainedRetry(t *testing.T) {
	if privilegedDockerLookup {
		t.Skip("personal fixture requires unprivileged Docker lookup")
	}
	retainedRoot(t, "lf", true)
}

func retainedRetry(t *testing.T, p plan) {
	old, ok, err := p.load()
	if err != nil || !ok || old.RollbackImage != "" {
		t.Fatal("invalid retained baseline", err)
	}
	f := &interruptedRetention{fakePlatform: &fakePlatform{}, t: t}
	p.Distribution = distribution(f.fakePlatform, "next")
	p.Distribution.Platform = f
	p.Doctor = doctorReady
	func() {
		defer func() {
			if recover() != "power loss" {
				t.Fatal("expected interrupted install")
			}
		}()
		err = p.provision(t.Context(), func(tx *transaction) error {
			p.tx = tx
			if e := p.applyInstall(t.Context(), old, true, map[string]any{}); e != nil {
				return e
			}
			panic("power loss")
		})
		t.Fatal(err)
	}()
	pending, ok, err := p.load()
	if err != nil || !ok || pending.RollbackImage == "" || os.Getenv("GATEWAY_STOPPED") == "" {
		t.Fatal("interruption missing provisional receipt or stopped engine", err)
	}
	preview := p.Options
	preview.DryRun = true
	if _, e := Run(t.Context(), preview); e == nil || f.restored {
		t.Fatal("preview performed recovery")
	}
	marker := filepath.Join(p.Sandbox, "checked")
	t.Setenv("GATEWAY_RETAIN_CHECK", marker)
	if _, err = Run(t.Context(), p.Options); err != nil {
		t.Fatal(err)
	}
	if !f.restored || readFixture(t, marker) != "running" {
		t.Fatal("live retention validation did not follow recovery")
	}
	state, e := p.checkpoint()
	if e != nil || state.Phase != "ready" || state.Active != p.Distribution.Artifact.SHA256 {
		t.Fatal("retry incomplete", e)
	}
}
