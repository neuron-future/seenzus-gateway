package installer

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/gofrs/flock"
)

var errBoundary = errors.New("cannot purge across a link or mount boundary")

type purgeEntry struct {
	name     string
	info     os.FileInfo
	children []purgeEntry
}

// All traversal is one component at a time. Never pass a path containing
// a directory name to Remove: even links within the same root are unsafe.
func inspect(dir *os.Root, name string, mount uint64, want os.FileInfo) (os.FileInfo, error) {
	info, err := dir.Lstat(name)
	if err != nil || isLink(info) || (want != nil && !os.SameFile(info, want)) {
		return nil, errBoundary
	}
	id, err := mountID(dir, name)
	if err != nil || id != mount {
		return nil, errBoundary
	}
	return info, nil
}

func openPurgeDir(dir *os.Root, name string, mount uint64, want os.FileInfo) (*os.Root, error) {
	if _, err := inspect(dir, name, mount, want); err != nil {
		return nil, err
	}
	child, err := dir.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	// Check the actual directory handle as well as the name on both sides
	// of the open. A bind mount can have exactly the same device and inode.
	if _, err := inspect(child, ".", mount, want); err != nil {
		child.Close()
		return nil, err
	}
	if _, err := inspect(dir, name, mount, want); err != nil {
		child.Close()
		return nil, err
	}
	return child, nil
}

func inventory(dir *os.Root, mount uint64) ([]purgeEntry, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return nil, err
	}
	items := make([]purgeEntry, 0, len(names))
	for _, name := range names {
		info, err := inspect(dir, name, mount, nil)
		if err != nil {
			return nil, err
		}
		item := purgeEntry{name: name, info: info}
		if info.IsDir() {
			child, err := openPurgeDir(dir, name, mount, info)
			if err != nil {
				return nil, err
			}
			item.children, err = inventory(child, mount)
			child.Close()
			if err != nil {
				return nil, err
			}
		}
		items = append(items, item)
	}
	return items, nil
}

func purgeInventory(path string) ([]purgeEntry, error) {
	if err := checkPath(path); err != nil {
		return nil, err
	}
	parent, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	mount, err := mountID(parent, ".")
	if err != nil {
		return nil, err
	}
	name := filepath.Base(path)
	info, err := inspect(parent, name, mount, nil)
	if err != nil {
		return nil, err
	}
	dir, err := openPurgeDir(parent, name, mount, info)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return inventory(dir, mount)
}

func (item purgeEntry) remove(dir *os.Root, mount uint64) error {
	if item.info.IsDir() {
		child, err := openPurgeDir(dir, item.name, mount, item.info)
		if err != nil {
			return err
		}
		for _, entry := range item.children {
			if err = entry.remove(child, mount); err != nil {
				child.Close()
				return err
			}
		}
		child.Close()
	}
	if _, err := inspect(dir, item.name, mount, item.info); err != nil {
		return err
	}
	return dir.Remove(item.name)
}

func (p plan) clearIsolated(dir *os.Root, mount uint64) error {
	items, err := inventory(dir, mount)
	if err != nil {
		return err
	}
	stamp := filepath.Base(p.stamp())
	b, err := dir.ReadFile(stamp)
	if err != nil || string(b) != digest([]byte(p.data+"\n"+p.binary)) {
		return bad("Isolated directory ownership changed.")
	}
	var owner *purgeEntry
	for i := range items {
		if items[i].name == stamp {
			owner = &items[i]
		}
	}
	if owner == nil || !owner.info.Mode().IsRegular() {
		return errBoundary
	}
	for i := range items {
		if &items[i] != owner {
			if err = items[i].remove(dir, mount); err != nil {
				return err
			}
		}
	}
	return owner.remove(dir, mount)
}

func (p plan) purge() error {
	if err := checkPath(filepath.Join(p.data, ".daemon.lock")); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(p.data, ".daemon.lock"))
	if idle, e := lock.TryLock(); e != nil || !idle {
		return errors.New("stop the gateway before purging data")
	}
	defer lock.Unlock()
	dir := filepath.Dir(p.data)
	parent, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	base := filepath.Base(p.data)
	opened, err := parent.Open(base)
	if err != nil {
		return err
	}
	info, err := opened.Stat()
	opened.Close()
	if err != nil || !info.IsDir() || isLink(info) || !p.ownsData() {
		return bad("Data directory ownership changed.")
	}
	// NTFS refuses to rename a directory with an open child. Hand off
	// exclusivity under the daemon lock to the startup guard, checked by
	// RunWithOptions before it reads or initializes any gateway state.
	if runtime.GOOS == "windows" {
		guard := filepath.Join(base, ".seenzus-gateway-purging")
		f, e := parent.OpenFile(guard, os.O_EXCL|os.O_CREATE|os.O_WRONLY, 0600)
		if e != nil {
			return e
		}
		defer func() {
			if original, e := parent.Lstat(base); e == nil && os.SameFile(original, info) {
				_ = parent.Remove(guard)
			}
		}()
		if err = f.Close(); err != nil {
			return err
		}
		if err = lock.Unlock(); err != nil {
			return err
		}
	}
	isolated := ".seenzus-gateway-purge-" + rand.Text()
	if err = parent.Rename(base, isolated); err != nil {
		return err
	}
	restore := func(cause error) error {
		current, e := parent.Lstat(isolated)
		if e != nil || isLink(current) || !os.SameFile(current, info) {
			return errors.Join(cause, errBoundary)
		}
		if _, e := parent.Lstat(base); errors.Is(e, os.ErrNotExist) {
			return errors.Join(cause, parent.Rename(isolated, base))
		}
		return cause
	}
	mount, err := mountID(parent, ".")
	if err != nil {
		return restore(err)
	}
	tree, err := openPurgeDir(parent, isolated, mount, info)
	if err != nil {
		return restore(err)
	}
	err = p.clearIsolated(tree, mount)
	tree.Close()
	if err != nil {
		return restore(err)
	}
	if _, err = inspect(parent, isolated, mount, info); err != nil {
		return err
	}
	return parent.Remove(isolated)
}
