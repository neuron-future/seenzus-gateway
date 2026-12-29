package updater

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

// The journal never contains a path or a command. Every filename is derived
// from this process's pinned executable or an independently validated digest.
type transaction struct {
	ID          string `json:"id"`
	PreviousSHA string `json:"previous_sha256"`
	SHA         string `json:"sha256"`
	Old         string `json:"previous_version"`
	Version     string `json:"version"`
	Receipt     bool   `json:"receipt"`
}

func (t transaction) valid() bool {
	return hashPattern.MatchString(t.ID) && hashPattern.MatchString(t.PreviousSHA) && hashPattern.MatchString(t.SHA) && t.SHA != t.PreviousSHA && newer(t.Version, t.Old)
}
func (t transaction) backup(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".prev"
	}
	return name + ".prev-" + t.PreviousSHA
}

type install struct {
	*os.Root
	name string
	lock *flock.Flock
}

func (i *install) close() {
	if i.lock != nil {
		i.lock.Unlock()
	}
	i.Close()
}
func (m *Manager) installation(lock bool) (*install, error) {
	dir := filepath.Dir(m.exe)
	d, e := directory(dir)
	if e != nil {
		return nil, e
	}
	name := filepath.Base(m.exe)
	l := name + ".install.json.lock"
	if !writable(d) || safeTarget(d, l) != nil || safeTarget(d, name) != nil || safeTarget(d, name+".install.json") != nil {
		d.Close()
		return nil, unsafe
	}
	i := &install{Root: d, name: name}
	if lock {
		lk := flock.New(filepath.Join(dir, l))
		ok, e := lk.TryLock()
		if e != nil || !ok {
			d.Close()
			return nil, unsafe
		}
		i.lock = lk
		if safeTarget(d, l) != nil {
			i.close()
			return nil, unsafe
		}
	}
	return i, nil
}
func (i *install) receipt(root string) (map[string]json.RawMessage, string, error) {
	raw, e := readFile(i.Root, i.name+".install.json", 64<<10)
	if errors.Is(e, os.ErrNotExist) {
		return nil, "", nil
	}
	var values map[string]json.RawMessage
	var r struct {
		Binary, Data, SHA256 string
		Deactivated          bool
	}
	if e != nil || json.Unmarshal(raw, &values) != nil || json.Unmarshal(raw, &r) != nil || r.Deactivated || r.Binary != filepath.Join(i.Name(), i.name) || r.Data != root || !hashPattern.MatchString(r.SHA256) {
		return nil, "", unsafe
	}
	for key := range values {
		if strings.EqualFold(key, "SHA256") && key != "SHA256" {
			return nil, "", unsafe
		}
	}
	return values, r.SHA256, nil
}
func (i *install) setReceipt(root string, t transaction, want string) error {
	values, current, e := i.receipt(root)
	if e != nil || (values != nil) != t.Receipt {
		return unsafe
	}
	if !t.Receipt || current == want {
		return nil
	}
	if current != t.SHA && current != t.PreviousSHA {
		return unsafe
	}
	values["SHA256"], _ = json.Marshal(want)
	raw, e := json.Marshal(values)
	if e != nil {
		return e
	}
	return atomicBytes(i.Root, i.name+".install.json", raw)
}
func match(d *os.Root, name, sha string) bool {
	actual, e := fingerprint(d, name)
	return e == nil && actual == sha
}
func copyTo(src *os.Root, name string, dst *os.Root, sha string) (string, error) {
	f, e := openFile(src, name)
	if e != nil {
		return "", e
	}
	defer f.Close()
	out, tmp, e := tempFile(dst, 0755)
	if e != nil {
		return "", e
	}
	n, e := io.Copy(out, io.LimitReader(f, maxArtifact+1))
	if e == nil && runtime.GOOS != "windows" {
		e = out.Chmod(0755)
	}
	if e = finish(out, e); e != nil || n > maxArtifact || !match(dst, tmp, sha) {
		dst.Remove(tmp)
		return "", unsafe
	}
	return tmp, nil
}
func (m *Manager) pending() (transaction, error) {
	var t transaction
	d, e := m.storage(false)
	if e != nil {
		return t, e
	}
	defer d.Close()
	raw, e := readFile(d, pendingFile, 4096)
	if e != nil {
		return t, e
	}
	if json.Unmarshal(raw, &t) != nil || !t.valid() {
		return t, unsafe
	}
	return t, nil
}
func (m *Manager) publish(t transaction) error {
	d, e := m.storage(true)
	if e != nil {
		return e
	}
	defer d.Close()
	if _, e = d.Lstat(pendingFile); !errors.Is(e, os.ErrNotExist) {
		return unsafe
	}
	raw, _ := json.Marshal(t)
	return atomicBytes(d, pendingFile, raw)
}
func (m *Manager) clearPending(t transaction) error {
	p, e := m.pending()
	if e != nil || p != t {
		return unsafe
	}
	d, e := m.storage(false)
	if e != nil {
		return e
	}
	defer d.Close()
	if e = d.Remove(pendingFile); e != nil {
		return e
	}
	return syncDir(d)
}
func moveRunning(d *os.Root, src, dst, sha string) error {
	for n := 0; n < 10; n++ {
		if !match(d, src, sha) {
			return unsafe
		}
		if _, e := d.Lstat(dst); !errors.Is(e, os.ErrNotExist) {
			return unsafe
		}
		if e := d.Rename(src, dst); e == nil {
			return syncDir(d)
		}
		time.Sleep(75 * time.Millisecond)
	}
	return unsafe
}
func (i *install) swap(ctx context.Context, tmp string, t transaction, old *transaction) error {
	backup := t.backup(i.name)
	if !match(i.Root, i.name, t.PreviousSHA) || !match(i.Root, tmp, t.SHA) || ctx.Err() != nil {
		return unsafe
	}
	if runtime.GOOS == "windows" {
		// Only retire the previous image at commit. It may still be mapped
		// by the original guardian, so deleting it is not an option.
		if _, e := i.Lstat(backup); !errors.Is(e, os.ErrNotExist) {
			if old == nil || !old.valid() || old.SHA != t.PreviousSHA ||
				moveRunning(i.Root, backup, i.name+".retired-"+old.ID, old.PreviousSHA) != nil {
				return unsafe
			}
		}
		if e := moveRunning(i.Root, i.name, backup, t.PreviousSHA); e != nil {
			return e
		}
	} else {
		copy, e := copyTo(i.Root, i.name, i.Root, t.PreviousSHA)
		if e != nil {
			return e
		}
		defer i.Remove(copy)
		if ctx.Err() != nil || replace(i.Root, copy, backup) != nil || !match(i.Root, i.name, t.PreviousSHA) {
			return unsafe
		}
	}
	if !match(i.Root, backup, t.PreviousSHA) || !match(i.Root, tmp, t.SHA) || ctx.Err() != nil {
		return unsafe
	}
	if replaceStopped(i.Root, tmp, i.name) != nil || !match(i.Root, i.name, t.SHA) {
		return unsafe
	}
	return nil
}
func (m *Manager) restore(i *install, t transaction, s state) error {
	return m.restoreImage(i, t, s, false)
}
func (m *Manager) restoreImage(i *install, t transaction, s state, live bool) error {
	values, sha, err := i.receipt(m.root)
	if !t.valid() || err != nil || (values != nil) != t.Receipt || t.Receipt && sha != t.SHA && sha != t.PreviousSHA {
		return unsafe
	}
	backup := t.backup(i.name)
	now, e := fingerprint(i.Root, i.name)
	if e != nil && !errors.Is(e, os.ErrNotExist) {
		return unsafe
	}
	if now != t.PreviousSHA && (now != "" && now != t.SHA || !match(i.Root, backup, t.PreviousSHA)) {
		return unsafe
	}
	// Even a restart between these steps must not expose the old program
	// to a template it cannot validate.
	if e = m.restoreTemplates(t, s, false); e != nil {
		return e
	}
	if now != t.PreviousSHA {
		if e = replaceStopped(i.Root, backup, i.name); e != nil {
			// A live Windows image can only be renamed. Never open this gap
			// during offline repair or for a dead trial.
			if !live || runtime.GOOS != "windows" || now == "" || !runningImage(i) {
				return e
			}
			if e = moveRunning(i.Root, i.name, i.name+".rejected-"+t.ID, t.SHA); e != nil {
				return e
			}
			if e = replaceStopped(i.Root, backup, i.name); e != nil {
				return e
			}
		}
		if !match(i.Root, i.name, t.PreviousSHA) {
			return unsafe
		}
	} else if match(i.Root, backup, t.PreviousSHA) {
		_ = i.Remove(backup)
	}
	if i.setReceipt(m.root, t, t.PreviousSHA) != nil {
		return unsafe
	}
	if !s.blocked(t.Version) {
		s.Failed = append(s.Failed, t.Version)
	}
	s.Phase = "rolled_back"
	s.Error = "rollback"
	s.Transaction = "rolled_back"
	// An interrupted second swap can leave the old rollback image in
	// place (or retired before the running image could be moved).
	if old := s.Previous; old != nil && old.valid() && old.SHA == t.PreviousSHA && old.Version == t.Old {
		prev := old.backup(i.name)
		if runtime.GOOS == "windows" && !match(i.Root, prev, old.PreviousSHA) {
			retired := i.name + ".retired-" + old.ID
			if match(i.Root, retired, old.PreviousSHA) && moveRunning(i.Root, retired, prev, old.PreviousSHA) != nil {
				return unsafe
			}
		}
		if !match(i.Root, prev, old.PreviousSHA) {
			s.Previous = nil
		}
	} else {
		s.Previous = nil
	}
	s.TrialTemplates = nil
	if s.Previous == nil {
		s.PreviousTemplates = nil
	}
	s.Signed = proof{}
	if e = m.save(s); e != nil {
		return e
	}
	if e = m.clearPending(t); e != nil {
		return e
	}
	m.clearStage(t.Version)
	if runtime.GOOS == "windows" && match(i.Root, i.name+".rejected-"+t.ID, t.SHA) {
		_ = i.Remove(i.name + ".rejected-" + t.ID)
	}
	return nil
}
func (m *Manager) apply(ctx context.Context, args map[string]any, rollback bool) (any, error) {
	if !rollback && !m.configured() {
		return nil, missingKey()
	}
	s, c := m.snapshot()
	dry := args["dry_run"] == true
	if m.mode != "native" || m.quit == nil {
		return nil, failure("notify_only")
	}
	if trial, err := engine.ReadTrial(m.root); err != nil || trial.Pending != nil {
		return nil, failure("pending")
	}
	if s.Phase == "applying" || ctx.Err() != nil {
		return nil, failure("busy")
	}
	if _, e := m.pending(); !errors.Is(e, os.ErrNotExist) {
		return nil, failure("pending")
	}
	if _, e := os.Lstat(filepath.Join(m.root, "runtime", "private", "backup-runtime.json")); !errors.Is(e, os.ErrNotExist) {
		return nil, failure("busy")
	}
	settings, e := config.Load(m.root)
	if e != nil || settings.Update != c {
		return nil, failure("settings")
	}
	disk, e := m.loadState()
	if e != nil {
		return nil, failure("storage")
	}
	var t transaction
	var doc manifest
	if rollback {
		if disk.Previous == nil || s.Previous == nil || *s.Previous != *disk.Previous || !disk.Previous.valid() || disk.Previous.Version != m.current {
			return nil, failure("no_backup")
		}
		t = *disk.Previous
	} else {
		doc, e = m.verify(disk.Signed, c.Channel)
		if e != nil || !c.Enabled || !bytes.Equal(s.Signed.Raw, disk.Signed.Raw) || !bytes.Equal(s.Signed.Signature, disk.Signed.Signature) || s.blocked(doc.Version) || disk.blocked(doc.Version) || args["version"] != nil && args["version"] != doc.Version {
			return nil, failure("verification")
		}
		// Never swap the signed program or alter settings unless its pinned
		// engine can be verified before the transaction. A different pin
		// requires the matching ZIP's independent preflight.
		if manualInstall(doc) {
			return nil, config.NewError(4, "update_manual_install", manualInstallHint)
		}
		if engine.ReleaseEngine != "" {
			if err := engine.VerifyReleaseEngine(ctx, m.root, doc.EngineImage, config.MachineGateway(m.root)); err != nil {
				return nil, failure("engine")
			}
		}
		if args["engine"] == true {
			current := m.runtimeVersion()
			if !m.canUpgradeEngine(doc, s, current, projectedImage(settings.EngineImage)) || disk.Phase != s.Phase ||
				args["engine_version"] != nil && args["engine_version"] != doc.EngineVersion {
				return nil, invalid()
			}
			if dry {
				return map[string]any{"dry_run": true, "engine_image": doc.EngineImage}, nil
			}
			err := m.engine(ctx, doc.EngineImage, doc.EngineVersion, current)
			if cfg, e := config.Load(m.root); e == nil && engine.ReleaseEngine == "" {
				m.mu.Lock()
				m.image = projectedImage(cfg.EngineImage)
				m.mu.Unlock()
			}
			if err != nil {
				if errors.Is(err, engine.ErrRolledBack) {
					return nil, failure("engine_rolled_back")
				}
				if errors.Is(err, engine.ErrRollbackFailed) {
					return nil, failure("engine_rollback_failed")
				}
				if engine.RecordPreflightFailure(m.root, doc.EngineVersion) != nil {
					return nil, failure("storage")
				}
				return nil, failure("engine")
			}
			return m.Status(), nil
		}
		if s.Phase != "ready" || disk.Phase != "ready" || !newer(doc.Version, m.current) || m.staged(doc) != nil {
			return nil, failure("verification")
		}
	}
	i, e := m.installation(!dry)
	if e != nil {
		return nil, failure("installation")
	}
	defer i.close()
	hash, e := fingerprint(i.Root, i.name)
	if e != nil || hash != m.runningSHA {
		return nil, failure("installation")
	}
	values, receiptSHA, e := i.receipt(m.root)
	if e != nil || values != nil && receiptSHA != hash {
		return nil, failure("receipt")
	}
	if rollback {
		if hash != t.SHA || (values != nil) != t.Receipt || !match(i.Root, t.backup(i.name), t.PreviousSHA) {
			return nil, failure("no_backup")
		}
		if m.restoreTemplates(t, disk, true) != nil {
			return nil, failure("no_backup")
		}
		s.PreviousTemplates = disk.PreviousTemplates
	} else {
		id, e := config.Random()
		if e != nil {
			return nil, failure("apply")
		}
		t = transaction{id, hash, doc.Targets[target].SHA, m.current, doc.Version, values != nil}
		if !t.valid() {
			return nil, failure("verification")
		}
		s.TrialTemplates, e = m.backupTemplates(t)
		if e != nil {
			return nil, failure("storage")
		}
		if _, e = i.Lstat(t.backup(i.name)); !errors.Is(e, os.ErrNotExist) {
			old := s.Previous
			if runtime.GOOS != "windows" || old == nil || disk.Previous == nil || *old != *disk.Previous || !old.valid() || old.SHA != hash || !match(i.Root, old.backup(i.name), old.PreviousSHA) {
				return nil, failure("storage")
			}
		}
	}
	plan := map[string]any{"dry_run": dry, "current_version": m.current, "version": t.Version, "rollback": rollback}
	if rollback {
		plan["version"] = t.Old
	}
	if dry {
		return plan, nil
	}
	var tmp string
	if !rollback {
		stage, e := m.stage(doc.Version, false)
		if e != nil {
			return nil, failure("storage")
		}
		tmp, e = copyTo(stage, "payload", i.Root, t.SHA)
		stage.Close()
		if e != nil {
			return nil, failure("verification")
		}
		defer i.Remove(tmp)
		if verifyFile(i.Root, tmp, doc.Targets[target]) != nil {
			return nil, failure("verification")
		}
	}
	if ctx.Err() != nil || m.publish(t) != nil {
		return nil, failure("storage")
	}
	if rollback {
		// Distinguish interrupted rollback from a committed upgrade whose
		// pending marker has not yet been removed.
		s.Transaction = "rolling_back"
		if m.save(s) != nil || m.restoreImage(i, t, s, true) != nil {
			return nil, failure("rollback")
		}
	} else {
		s.Phase = "applying"
		s.Transaction = "pending"
		if m.save(s) != nil || i.swap(ctx, tmp, t, s.Previous) != nil || i.setReceipt(m.root, t, t.SHA) != nil {
			if m.restore(i, t, s) != nil {
				return nil, failure("rollback")
			}
			return nil, failure("apply")
		}
	}
	plan["state"] = "applying"
	handoffs.Store(m.root, handoff{m, t, rollback})
	m.quit()
	return plan, nil
}

// Hand off only a transaction initiated by this daemon after its listener,
// workers and instance lock have been released.
type handoff struct {
	m        *Manager
	t        transaction
	rollback bool
}

var handoffs sync.Map
