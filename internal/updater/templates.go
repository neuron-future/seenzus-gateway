package updater

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// A 0.3.4 guardian can kill a trial at any time and only knows how to
// recover the executable and receipt. Keep its templates intact until the
// new process has durably committed its own rollback record.
func PrepareTemplates(root string) error {
	dir := filepath.Join(root, "deploy")
	if HasPending(root) {
		return deploy.CheckReleaseTemplates(dir, config.MachineGateway(root))
	}
	// Package installs (including Windows Service) have no OTA journal.
	// Keep the rollback sample until the daemon confirms a healthy startup.
	return deploy.PrepareStartup(dir)
}

// Saved with the corresponding transaction in one atomic state.json write.
// A nil file denotes a missing template, not a zero-length regular file.
type templateBackup struct {
	ID    string            `json:"id"`
	Files map[string][]byte `json:"files"`
	SHA   string            `json:"sha256"`
}

func (b *templateBackup) digest() string {
	data, _ := json.Marshal(b.Files)
	return sum(append([]byte(b.ID), data...))
}

// Only visit embedded names, using the same owner, link and handle checks
// as the binary transaction. Validate the entire set before restoring any file.
func (m *Manager) visitTemplates(visit func(*os.Root, string, string, []byte, []byte) error) error {
	managed, err := deploy.ManagedTemplates()
	if err != nil {
		return err
	}
	dir := filepath.Join(m.root, "deploy")
	if err := deploy.CheckReleaseTemplates(dir, config.MachineGateway(m.root)); err != nil {
		return err
	}
	dirs := make(map[string]*os.Root)
	for path, embedded := range managed {
		target := filepath.Join(dir, filepath.FromSlash(path))
		base, name := filepath.Dir(target), filepath.Base(target)
		parent, opened := dirs[base]
		if !opened {
			parent, err = directory(base)
			if err == nil {
				defer parent.Close()
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			dirs[base] = parent
		}
		var data []byte
		if parent != nil {
			data, err = readFile(parent, name, 64<<10)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		// CheckReleaseTemplates verifies this file only in complete legacy trees.
		if path == "mosquitto/mosquitto.conf" && data != nil && !bytes.Equal(data, embedded) &&
			!deploy.StockBaseline(dir) && !deploy.LegacyFull(dir) {
			return unsafe
		}
		if err := visit(parent, name, path, data, embedded); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) backupTemplates(t transaction) (*templateBackup, error) {
	b := &templateBackup{ID: t.ID, Files: make(map[string][]byte)}
	err := m.visitTemplates(func(_ *os.Root, _, path string, data, _ []byte) error {
		b.Files[path] = data
		return nil
	})
	if err != nil {
		return nil, err
	}
	b.SHA = b.digest()
	return b, nil
}

func (m *Manager) restoreTemplates(t transaction, s state, dry bool) error {
	b := s.TrialTemplates
	if s.Previous != nil && *s.Previous == t {
		b = s.PreviousTemplates
		if b == nil && newer(t.Version, "0.3.4") {
			return unsafe
		}
	}
	if b == nil {
		// Transactions created by older binaries never refreshed a template.
		return nil
	}
	if b.ID != t.ID || b.SHA != b.digest() {
		return unsafe
	}
	check := func(write bool) error {
		return m.visitTemplates(func(parent *os.Root, name, path string, data, embedded []byte) error {
			old, ok := b.Files[path]
			if !ok {
				return unsafe
			}
			if bytes.Equal(data, old) {
				return nil // Unchanged, or already restored before interruption.
			}
			if !bytes.Equal(data, embedded) || old != nil && !deploy.RestorableTemplate(path, old) {
				return unsafe
			}
			if !write {
				return nil
			}
			if old == nil {
				if err := parent.Remove(name); err != nil {
					return err
				}
				return syncDir(parent)
			}
			return atomicBytes(parent, name, old)
		})
	}
	if err := check(false); err != nil || dry {
		return err
	}
	return check(true)
}
