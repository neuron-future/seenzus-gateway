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

var ErrRestartRequired = config.NewError(4, "runtime_restart_required", "Restart Windows and sign in to the same account to continue runtime setup automatically.")

// ErrEnableDeclined is reserved for a refusal before any OS operation.
// A canceled or failed platform command may already have changed the host.
var ErrEnableDeclined = errors.New("runtime enablement declined before execution")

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
	Host                                    *hostState   `json:",omitempty"`
	Changes                                 *hostChanges `json:",omitempty"`
	Backend                                 string       `json:",omitempty"`
	ResumeArmed                             bool         `json:",omitempty"`
	DesktopResume                           bool         `json:",omitempty"`
	OpenWeb                                 bool         `json:",omitempty"`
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
	clean := state.Host == nil && state.Changes == nil
	valid := false
	switch state.Phase {
	case "idle":
		valid = clean && state.Pending == "" && state.Active == ""
	case "ready":
		valid = clean && state.Pending == "" && state.Identity != ""
	case "preparing", "reboot":
		valid = clean && state.Pending != ""
	case "staging", "reverting":
		valid = state.Host == nil && state.Changes != nil
	case "activating":
		valid = state.Host != nil && state.Identity != "" && state.Changes != nil &&
			(state.Pending == "" || state.ResumeArmed && state.Pending == state.Active)
	case "trial":
		valid = state.Host != nil && state.Pending != "" && state.Identity != ""
	}
	if state.Scope != scope || !valid || (state.ResumeArmed && state.Pending == "") || (state.Active != "" && !validDigest(state.Active)) || (state.Pending != "" && !validDigest(state.Pending)) {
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

func (p plan) clearPending(state *checkpoint) error {
	state.Phase, state.Pending, state.Backend = "ready", "", ""
	state.ResumeArmed, state.OpenWeb, state.DesktopResume = false, false, false
	if state.Active == "" {
		state.Phase, state.Identity = "idle", ""
	}
	return p.saveCheckpoint(state)
}

// provision runs under the same per-installation lock as install/uninstall.
// Only ready deployments become active. A crash during a trial always
// restores the prior deployment before retrying, even if the cache was lost.
func (p plan) provision(ctx context.Context, apply func(*transaction) error) error {
	state, err := p.checkpoint()
	if err != nil {
		return err
	}
	if state.Host != nil || state.Changes != nil {
		return bad("Recover the interrupted host transaction first.")
	}
	// Preparing has neither an armed resume hook nor uncommitted host
	// changes. A download failure cannot hold an existing deployment hostage.
	if state.Phase == "preparing" {
		if err = p.clearPending(&state); err != nil {
			return err
		}
	}
	bundle := p.Distribution
	if bundle == nil {
		if state.Pending != "" {
			return bad("Resume the pending runtime installation first.")
		}
		if !p.Uninstall {
			return p.transact(ctx, state, nil, apply)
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
	if err = bundle.Artifact.Validate(); err != nil {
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
	requirement, err := platform.Preflight(ctx)
	if err != nil {
		return p.failure("preflight", err)
	}
	repair := false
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
		repair = state.Active == target && cfg.Backend == bundle.Backend && cfg.Generation != ""
		if repair {
			if verify, ok := platform.(interface {
				Verify(string, io.Reader, string) error
			}); ok {
				file, e := bundle.Artifact.stage(ctx, dir, bundle.transport)
				if e != nil {
					return p.failure("artifact", e)
				}
				e = verify.Verify(p.data, file, target)
				file.Close()
				if e != nil {
					return p.failure("artifact", e)
				}
				if !file.complete() {
					return ErrIntegrity
				}
			}
		}
		if repair && state.Pending == "" && requirement == Available {
			return p.transact(ctx, state, nil, apply)
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	state.Pending, state.Backend = target, bundle.Backend
	// Until staging succeeds no side effects require package affinity.
	file, err := bundle.Artifact.stage(ctx, dir, bundle.transport)
	if err != nil {
		return p.failure("artifact", err)
	}
	defer file.Close()
	if requirement == NeedsEnable || requirement == WaitingForRestart {
		state.OpenWeb = p.OpenWeb != nil
		state.DesktopResume = p.Gateway != nil && p.Gateway.Resume != nil
		if err = save("reboot"); err != nil {
			return err
		}
		if err = platform.ArmResume(ctx); err != nil {
			return p.failure("resume", err)
		}
		if requirement == NeedsEnable {
			if err = platform.Enable(ctx); err != nil {
				if errors.Is(err, ErrEnableDeclined) {
					// Persist cancellation first. A leftover login entry can
					// then only perform cleanup, never another install.
					if e := p.clearPending(&state); e != nil {
						return e
					}
					if e := platform.DisarmResume(context.WithoutCancel(ctx)); e != nil {
						return e
					}
				}
				return p.failure("enable", err)
			}
			requirement, err = platform.Preflight(ctx)
			if err != nil {
				return p.failure("preflight", err)
			}
		}
		if requirement == WaitingForRestart {
			return ErrRestartRequired
		}
	}
	if requirement != Available {
		return p.failure("preflight", bad("Runtime prerequisites are not ready."))
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// Keep the hook through staging, activation and rollback. The durable
	// ready checkpoint is the commit point, even if browser launch fails.
	state.ResumeArmed = state.Phase == "reboot"
	trial := func(prior hostState) error {
		if prior.Running {
			if e := p.pause(ctx, false); e != nil {
				return e
			}
		}
		if e := platform.Trial(ctx, p.data, file, target); e != nil {
			return p.failure("trial", e)
		}
		if !file.complete() {
			return ErrIntegrity
		}
		return nil
	}
	// A reboot during same-package repair must preserve the generation
	// and capture an engine snapshot. Keep the pin until commit for retry.
	if repair {
		trial = nil
	}
	err = p.transact(ctx, state, trial, apply)
	if err == nil && state.ResumeArmed {
		// A leftover entry retries cleanup at next login. Never turn a
		// committed installation into a failure or skip the Web handoff.
		_ = platform.DisarmResume(context.WithoutCancel(ctx))
	}
	return err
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
func (p plan) openLocal(report map[string]any) error {
	cfg, err := config.Load(p.data)
	if err != nil {
		return err
	}
	address, err := config.LocalURL(cfg.Listen)
	u, e := url.Parse(address)
	if err != nil || e != nil || !config.Loopback(u.Hostname()) {
		return bad("No local Web listener available.")
	}
	report["local_web_url"] = address + "/"
	return p.OpenWeb(address + "/")
}
