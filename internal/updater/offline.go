package updater

import (
	"encoding/json"
	"errors"
	"github.com/gofrs/flock"
	"os"
	"path/filepath"
)

// Offline repairs an installed binary, never a path supplied by its journal.
// Installers already hold the receipt lock. Both locks are nonblocking.
func Offline(root, exe string, receiptLocked bool) error {
	m := &Manager{root: root, exe: exe}
	if serviceIdentity(root, exe) {
		return ServiceUpdateError()
	}
	i, err := m.installation(!receiptLocked)
	if err != nil {
		return failure("recovery")
	}
	defer i.close()
	d, err := directory(root)
	if err != nil {
		return failure("recovery")
	}
	defer d.Close()
	if safeTarget(d, ".daemon.lock") != nil {
		return failure("recovery")
	}
	lock := flock.New(filepath.Join(root, ".daemon.lock"))
	if ok, e := lock.TryLock(); e != nil || !ok {
		return failure("busy")
	}
	defer lock.Unlock()
	t, e := m.pending()
	if e != nil || !t.Receipt {
		return failure("recovery")
	}
	values, sha, e := i.receipt(root)
	if e != nil || values == nil || sha != t.PreviousSHA && sha != t.SHA {
		return failure("receipt")
	}
	var mode string
	if json.Unmarshal(values["Mode"], &mode) != nil {
		return failure("receipt")
	}
	if mode == "service" {
		return failure("recovery")
	}
	s, e := m.loadState()
	if e != nil {
		return failure("recovery")
	}
	if s.Transaction == "committed" && s.Previous != nil && *s.Previous == t && sha == t.SHA && match(i.Root, i.name, t.SHA) {
		return m.clearPending(t)
	}
	if m.restore(i, t, s) != nil {
		return failure("recovery")
	}
	return nil
}

// Only consider the known task installation. Never infer a writable program
// location from data-directory metadata.
func OfflineRollback(root, exe string) (bool, error) {
	if !HasPending(root) {
		return false, nil
	}
	if _, e := os.Lstat(exe); !errors.Is(e, os.ErrNotExist) {
		return false, nil
	}
	return true, Offline(root, exe, false)
}
