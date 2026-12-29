package installer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Snapshot before the first stop, registration or change to Desired. Runtime
// restoration and host restoration must both be replayable after a crash.
type hostState struct {
	Registered, Running, Enabled bool
	Desired                      bool
	Backend, Generation          string
}

type trial struct {
	begin   func(hostState) error
	restore func() error
}

func (p plan) hostState(ctx context.Context) (hostState, error) {
	if p.Sandbox != "" {
		b, e := os.ReadFile(filepath.Join(p.Sandbox, "registration"))
		if errors.Is(e, os.ErrNotExist) {
			return hostState{}, nil
		}
		return hostState{Registered: true, Enabled: true, Running: string(b) == "running"}, e
	}
	return p.queryHost(ctx)
}

func (p plan) startHost(ctx context.Context, installed bool) error {
	if p.Sandbox != "" {
		if p.Doctor == nil {
			return nil
		}
		return atomicFile(filepath.Join(p.Sandbox, "registration"), []byte("running"), 0600)
	}
	return p.activate(ctx, installed)
}

// pause leaves a previously registered service installed. An unregistered
// host is removed on rollback only after platform-specific ownership checks.
func (p plan) pause(ctx context.Context, remove bool) error {
	current, err := p.hostState(ctx)
	if err != nil || !current.Registered {
		return err
	}
	if p.Sandbox != "" {
		path := filepath.Join(p.Sandbox, "registration")
		if remove {
			return os.Remove(path)
		}
		return atomicFile(path, []byte("stopped"), 0600)
	}
	return p.pauseHost(ctx, current, remove)
}

func (p plan) restoreHost(ctx context.Context, id string, prior hostState, restore func(context.Context) error) error {
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
	defer cancel()
	cfg, err := config.Load(p.data)
	if err != nil || id == "" || cfg.InstallID != id {
		return bad("Gateway changed before host rollback.")
	}
	if err = p.pause(recovery, !prior.Registered); err != nil {
		return err
	}
	if restore != nil {
		if err = restore(recovery); err != nil {
			return err
		}
	}
	matched := false
	if err = config.Update(p.data, func(s *config.Settings) {
		if s.InstallID == id {
			matched = true
			s.Desired, s.Backend, s.Generation = prior.Desired, prior.Backend, prior.Generation
		}
	}); err != nil {
		return err
	}
	if !matched {
		return bad("Gateway changed during host rollback.")
	}
	if !prior.Registered {
		return nil
	}
	if p.Sandbox != "" {
		if prior.Running {
			return p.startHost(recovery, true)
		}
		return nil
	}
	p.backend = prior.Backend
	return p.resumeHost(recovery, prior)
}
