package installer

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/hostmap"
)

// Only managed file slots may be replayed. Paths come from the locked plan,
// never from the journal. A prior executable can only be identical, so its
// bytes never need to enter the journal.
type fileChange struct {
	Before []byte
	After  []string
}

type fingerprints struct{ Before, After string }
type hostChanges struct {
	Files       map[string]*fileChange
	Path, Hosts *fingerprints
	MissingPath bool
	HostsLease  string `json:",omitempty"`
}

type transaction struct {
	state         *checkpoint
	save          func() error
	switchRuntime func(hostState) error
}

func (p plan) slots() map[string]string {
	return map[string]string{"receipt": p.state, "binary": p.binary, "launcher": p.launcher, "unit": p.unit}
}

func (p plan) replace(slot string, data []byte, mode os.FileMode, expected string) error {
	name := p.slots()[slot]
	old, err := config.ReadManagedFile(name)
	if err == nil {
		if expected == "" || digest(old) != expected {
			return bad("An existing file is unmanaged or has changed: " + name)
		}
		if bytes.Equal(old, data) {
			return nil
		}
		if slot == "binary" {
			return bad("Refusing to replace the installed executable.")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	changes := p.tx.state.Changes.Files
	entry := changes[slot]
	if entry == nil {
		entry = &fileChange{Before: old}
		changes[slot] = entry
	} else if !slices.Contains(entry.After, digest(old)) {
		return bad("Installation receipt changed.")
	}
	entry.After = append(entry.After, digest(data))
	if err = p.tx.save(); err != nil {
		return err
	}
	return atomicFile(name, data, mode)
}

func (p plan) restoreFiles(changes *hostChanges) error {
	slots := p.slots()
	for _, slot := range []string{"unit", "launcher", "binary", "receipt"} {
		entry := changes.Files[slot]
		if entry == nil {
			continue
		}
		name := slots[slot]
		if name == "" || checkPath(name) != nil || slot == "binary" && entry.Before != nil {
			return bad("Invalid managed rollback target.")
		}
		current, err := config.ReadManagedFile(name)
		if errors.Is(err, os.ErrNotExist) && entry.Before == nil {
			continue
		}
		if err != nil {
			return err
		}
		if entry.Before != nil && bytes.Equal(current, entry.Before) {
			continue
		}
		if !slices.Contains(entry.After, digest(current)) {
			return bad("Refusing to roll back a changed installation file.")
		}
		if entry.Before == nil {
			if err = os.Remove(name); err != nil {
				return err
			}
		} else {
			mode := os.FileMode(0600)
			if slot == "unit" {
				mode = 0644
			}
			if err = atomicFile(name, entry.Before, mode); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p plan) restorePath(changes *hostChanges) error {
	if changes.Path == nil {
		return nil
	}
	read, write := p.pathAccess()
	current, err := read()
	if err != nil {
		return err
	}
	if digest([]byte(current.text)) == changes.Path.Before && current.missing == changes.MissingPath {
		return nil
	}
	text, changed := pathEdit(current.text, filepath.Dir(p.binary), true)
	if !changed || digest([]byte(current.text)) != changes.Path.After || digest([]byte(text)) != changes.Path.Before {
		return bad("User PATH changed during installation.")
	}
	current.text, current.missing = text, changes.MissingPath
	return write(current)
}

func (p plan) saveCheckpoint(state *checkpoint) error {
	return config.WritePrivate(p.runtimeDir(), checkpointName, state)
}

// Recovery is itself restartable. Leave the journal intact on conflicts or
// failed restoration and never delete user data or replace a gateway identity.
func (p plan) restoreInstall(ctx context.Context, state *checkpoint) error {
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	if state.Changes != nil {
		if err := hostmap.Revoke(state.Changes.HostsLease); err != nil {
			return err
		}
	}
	if state.Phase == "staging" {
		// The initial settings may have been published just before power loss.
		// Finish only our own reserved identity before retiring the intent.
		if cfg, e := config.Load(p.data); e == nil && (cfg.Initializing || !p.ownsData()) {
			r, ok, err := p.load()
			if err != nil {
				return err
			}
			if ok && r.Installing && r.InitializingID != "" && cfg.InstallID == r.InitializingID {
				if err = p.initData(r.InitializingID); err != nil {
					return err
				}
			} else if cfg.Initializing && cfg.DaemonInitID == "" {
				return bad("Resume the original gateway initialization.")
			}
		} else if e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
	}
	if state.Host != nil {
		var restore func(context.Context) error
		if state.Phase == "trial" {
			bundle := p.Distribution
			if bundle == nil || bundle.Platform == nil || state.Pending != bundle.Artifact.SHA256 || state.Backend != bundle.Backend {
				return bad("Resume the original runtime package first.")
			}
			restore = func(c context.Context) error { return bundle.Platform.Restore(c, p.data, state.Active) }
		} else if state.Host.Engine != nil {
			restore = func(c context.Context) error { return p.restoreEngine(c, state.Identity, *state.Host) }
		}
		if err := p.restoreHost(recovery, state.Identity, *state.Host, restore); err != nil {
			return err
		}
		state.Host = nil
		if state.Changes == nil {
			state.Changes = &hostChanges{}
		}
		state.Phase = "reverting"
		if err := p.saveCheckpoint(state); err != nil {
			return err
		}
	}
	if changes := state.Changes; changes != nil {
		if hosts := changes.Hosts; hosts != nil {
			_, err := hostmap.ApplyGuarded(recovery, p.Sandbox, true, func(before, after, lease string) error {
				if before != hosts.After || after != hosts.Before {
					return bad("Hosts file changed during installation.")
				}
				changes.HostsLease = lease
				return p.saveCheckpoint(state)
			})
			if err != nil {
				return err
			}
		}
		if err := p.restorePath(changes); err != nil {
			return err
		}
		if err := p.restoreFiles(changes); err != nil {
			return err
		}
	}
	state.Changes = nil
	state.Phase = "ready"
	if state.ResumeArmed {
		state.Phase = "reboot"
	} else if state.Pending != "" {
		state.Phase = "preparing"
	} else if state.Active == "" {
		state.Phase = "idle"
		state.Identity = ""
	}
	return p.saveCheckpoint(state)
}

func (p plan) recoverInstall(ctx context.Context) error {
	state, err := p.checkpoint()
	if err != nil {
		return err
	}
	if state.Changes != nil || state.Host != nil {
		return p.restoreInstall(ctx, &state)
	}
	return nil
}

// All installs share one commit point, including host-only and same-version
// repairs. Reload the published record on error: a directory sync may have
// failed after a successful rename of the ready record.
func (p plan) transact(ctx context.Context, state checkpoint, switchRuntime func(hostState) error, apply func(*transaction) error) error {
	state.Phase = "staging"
	state.Changes = &hostChanges{Files: make(map[string]*fileChange)}
	tx := &transaction{state: &state, save: func() error { return p.saveCheckpoint(&state) }, switchRuntime: switchRuntime}
	if err := tx.save(); err != nil {
		return err
	}
	err := apply(tx)
	if err == nil {
		if switchRuntime != nil || state.ResumeArmed {
			state.Active, state.Pending = state.Pending, ""
		}
		state.ResumeArmed, state.OpenWeb, state.DesktopResume = false, false, false
		state.Phase, state.Host, state.Changes = "ready", nil, nil
		err = tx.save()
	}
	if err != nil {
		return errors.Join(err, p.recoverInstall(ctx))
	}
	return nil
}
