package installer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/gofrs/flock"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

// Snapshot before the first stop, registration or change to Desired. Runtime
// restoration and host restoration must both be replayable after a crash.
type hostState struct {
	Registered, Running, Enabled   bool
	Desired                        bool
	Backend, Generation            string
	DockerTarget, ActivationTarget string               `json:",omitempty"`
	Engine                         *engine.RuntimeState `json:",omitempty"`
	EnginePort, BrokerPort         int                  `json:",omitempty"`
}

func (p plan) hostRuntime(cfg config.Settings) (engine.Runtime, error) {
	if p.Sandbox != "" {
		return p.sandboxRuntime, nil
	}
	client := engine.New(p.data, filepath.Join(p.data, "deploy"), cfg.EnginePort, cfg.BrokerPort)
	client.InstallDockerTarget = p.dockerTarget
	if client.InstallDockerTarget == "" {
		client.InstallDockerTarget = cfg.DockerTarget
	}
	return engine.ResolveRuntime(client, cfg.Backend)
}

func (p plan) restoreEngine(ctx context.Context, id string, prior hostState) error {
	// Wait until the daemon has finished its startup/shutdown work, even
	// for service managers whose stop command can return early.
	lock := flock.New(filepath.Join(p.data, ".daemon.lock"))
	ok, err := lock.TryLockContext(ctx, 100*time.Millisecond)
	if err != nil {
		return err
	}
	if !ok {
		return bad("Gateway is still shutting down.")
	}
	defer lock.Unlock()
	cfg, err := config.Load(p.data)
	if err != nil || cfg.InstallID != id || cfg.Backend != prior.Backend || cfg.Generation != prior.Generation || cfg.EnginePort != prior.EnginePort || cfg.BrokerPort != prior.BrokerPort {
		return bad("Gateway changed before engine rollback.")
	}
	p.dockerTarget = prior.ActivationTarget
	backend, err := p.hostRuntime(cfg)
	if err != nil {
		return err
	}
	if backend == nil {
		return bad("Runtime unavailable for rollback.")
	}
	return prior.Engine.RestoreRuntime(ctx, backend)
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

func (p plan) installHostState(ctx context.Context, installed bool) (hostState, error) {
	host, err := p.hostState(ctx)
	if err == nil && host.Registered && !installed && p.Mode != "systemd" {
		return hostState{}, bad("Installation registration already exists.")
	}
	return host, err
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
			s.DockerTarget = prior.DockerTarget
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
			return atomicFile(filepath.Join(p.Sandbox, "registration"), []byte("running"), 0600)
		}
		return nil
	}
	p.backend = prior.Backend
	return p.resumeHost(recovery, prior)
}
