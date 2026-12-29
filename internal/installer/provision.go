package installer

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"

	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// A platform adapter must re-probe on every invocation, including after a
// reboot. ArmResume registers the trusted installer for this scope only.
// Enable is idempotent and never reboots the machine on its own.
type Prerequisite uint8

const (
	Available Prerequisite = iota
	NeedsEnable
	WaitingForRestart
)

var ErrRestartRequired = errors.New("restart required to continue runtime setup")

type Platform interface {
	Preflight(context.Context) (Prerequisite, error)
	ArmResume(context.Context) error
	Enable(context.Context) error
	DisarmResume(context.Context) error
	// Trial must retain the current deployment before any switch. Restore
	// must also work if the process died just before Trial or during Restore.
	Trial(ctx context.Context, root string, verified io.Reader, sha256 string) error
	Restore(ctx context.Context, root, previousSHA256 string) error
}

// Distribution is constructed by the trusted package entrypoint, never
// populated from remote requests, saved state or CLI arguments.
type Distribution struct {
	Backend   string
	Artifact  Artifact
	Platform  Platform
	transport http.RoundTripper
}

// Doctor waits for an authenticated local doctor snapshot from this root.
// It must never fall back to an active remote CLI target.
type Doctor func(ctx context.Context, root string) (any, error)

type checkpoint struct {
	Scope, Identity, Active, Pending, Phase string
	Host                                    *hostState `json:",omitempty"`
	Backend                                 string     `json:",omitempty"`
}

const checkpointName = "deployment.json"

func (p plan) runtimeDir() string { return p.state + ".runtime" }

func (p plan) checkpoint() (checkpoint, error) {
	dir := p.runtimeDir()
	var state checkpoint
	if err := checkPath(filepath.Join(dir, "private", checkpointName)); err != nil {
		return state, err
	}
	scope := digest([]byte(p.binary + "\n" + p.data + "\n" + p.Mode + "\n" + p.Scope))
	err := config.ReadPrivate(dir, checkpointName, &state)
	if errors.Is(err, os.ErrNotExist) {
		return checkpoint{Scope: scope}, nil
	}
	if err != nil {
		return state, err
	}
	valid := state.Phase == "ready" && state.Pending == "" && state.Active != "" && state.Identity != "" ||
		(state.Phase == "preparing" || state.Phase == "reboot" || state.Phase == "trial") && state.Pending != ""
	if state.Scope != scope || !valid || (state.Active != "" && !validDigest(state.Active)) || (state.Pending != "" && !validDigest(state.Pending)) {
		return state, bad("Invalid runtime checkpoint for this installation.")
	}
	if state.Identity != "" {
		cfg, e := config.Load(p.data)
		if e != nil || state.Identity != cfg.InstallID {
			return state, bad("Gateway identity changed during runtime setup.")
		}
	}
	return state, nil
}

// provision runs under the same per-installation lock as install/uninstall.
// Only ready deployments become active. A crash during a trial always
// restores the prior deployment before retrying, even if the cache was lost.
func (p plan) provision(ctx context.Context, apply func(*trial) error) error {
	state, err := p.checkpoint()
	if err != nil {
		return err
	}
	bundle := p.Distribution
	if bundle == nil {
		if state.Pending != "" {
			return bad("Resume the pending runtime installation first.")
		}
		if err = apply(nil); err != nil {
			return err
		}
		if p.PurgeData && state.Phase != "" {
			return os.Remove(filepath.Join(p.runtimeDir(), "private", checkpointName))
		}
		return nil
	}
	if p.Uninstall || bundle.Platform == nil || p.Doctor == nil {
		return bad("Runtime setup requires a platform and local doctor.")
	}
	if err = bundle.Artifact.validate(); err != nil {
		return err
	}
	target := bundle.Artifact.SHA256
	if state.Pending != "" && (state.Pending != target || state.Backend != bundle.Backend) {
		return bad("Resume the original runtime package first.")
	}
	dir := p.runtimeDir()
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	save := func(phase string) error {
		state.Phase = phase
		return config.WritePrivate(dir, checkpointName, state)
	}
	platform := bundle.Platform
	restore := func() error {
		if state.Host == nil {
			return bad("Missing prior host snapshot.")
		}
		if e := p.restoreHost(ctx, state.Identity, *state.Host, func(recovery context.Context) error {
			return platform.Restore(recovery, p.data, state.Active)
		}); e != nil {
			return e
		}
		state.Host = nil
		return save("preparing")
	}
	if state.Phase == "trial" {
		if err = restore(); err != nil {
			return err
		}
	}
	requirement, err := platform.Preflight(ctx)
	if err != nil {
		return err
	}
	if cfg, e := config.Load(p.data); e == nil {
		state.Identity = cfg.InstallID
		if cfg.Initializing {
			r, exists, readErr := p.load()
			if readErr != nil || !exists || !r.Installing || r.InitializingID == "" || r.InitializingID != cfg.InstallID {
				return bad("Resume the original gateway initialization.")
			}
		} else if _, e = os.Lstat(filepath.Join(p.data, "private", "daemon.json")); e != nil {
			return bad("Restore the original gateway authorization before runtime setup.")
		}
		if state.Active == target && state.Pending == "" && requirement == Available && cfg.Backend == bundle.Backend && cfg.Generation != "" {
			return apply(nil)
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	state.Pending, state.Backend = target, bundle.Backend
	if state.Phase != "reboot" {
		if err = save("preparing"); err != nil {
			return err
		}
	}
	file, err := bundle.Artifact.stage(ctx, dir, bundle.transport)
	if err != nil {
		return err
	}
	defer file.Close()
	if requirement == NeedsEnable || requirement == WaitingForRestart {
		if err = save("reboot"); err != nil {
			return err
		}
		if err = platform.ArmResume(ctx); err != nil {
			return err
		}
		if requirement == NeedsEnable {
			if err = platform.Enable(ctx); err != nil {
				return err
			}
			requirement, err = platform.Preflight(ctx)
			if err != nil {
				return err
			}
		}
		if requirement == WaitingForRestart {
			return ErrRestartRequired
		}
	}
	if requirement != Available {
		return bad("Runtime prerequisites are not ready.")
	}
	if state.Phase == "reboot" {
		if err = platform.DisarmResume(ctx); err != nil {
			return err
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// Validate the host receipt, files and root before touching any live
	// deployment. A new gateway now has an identity to pin across restarts.
	attempt := &trial{}
	attempt.begin = func(prior hostState) error {
		cfg, e := config.Load(p.data)
		if e != nil || cfg.InstallID == "" || state.Identity != "" && state.Identity != cfg.InstallID {
			return bad("Gateway identity changed before runtime trial.")
		}
		state.Identity, state.Host = cfg.InstallID, &prior
		if e = save("trial"); e != nil {
			return e
		}
		attempt.restore = restore
		if prior.Running {
			if e = p.pause(ctx, false); e != nil {
				return e
			}
		}
		if e = platform.Trial(ctx, p.data, file, target); e != nil {
			return e
		}
		if !file.complete() {
			return ErrIntegrity
		}
		return nil
	}
	if err = apply(attempt); err != nil {
		return err
	}
	state.Host = nil
	state.Active, state.Pending = target, ""
	if err = save("ready"); err != nil {
		// A failed directory sync can leave the new record visible. Never
		// revert the runtime behind an already published active pointer.
		onDisk, readErr := p.checkpoint()
		if readErr == nil && onDisk.Phase == "trial" {
			state = onDisk
			return errors.Join(err, restore())
		}
		return errors.Join(err, readErr)
	}
	return nil
}

func (p plan) ready(ctx context.Context, expected config.Settings) error {
	check, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	data, err := p.Doctor(check, p.data)
	if err != nil {
		return err
	}
	if !ReadyFor(data, expected) {
		return config.NewError(4, "startup_pending", "The local gateway is not ready.")
	}
	return check.Err()
}

// Open only the installed loopback UI. A browser error never rolls back a
// healthy install. The UI performs its normal local authorization flow.
func (p plan) openLocal() error {
	cfg, err := config.Load(p.data)
	if err != nil {
		return err
	}
	address, err := config.LocalURL(cfg.Listen)
	u, e := url.Parse(address)
	if err != nil || e != nil || !config.Loopback(u.Hostname()) {
		return bad("No local Web listener available.")
	}
	return p.OpenWeb(address + "/")
}
