package agentcfg

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const maxConfig = 16 << 20

var errPath = errors.New("unsafe path in Agent configuration")

// Do not follow a link even if its destination happens to be inside home.
// os.Root also confines subsequent operations if a parent gets replaced.
func checkPath(root *os.Root, file string) error {
	if !filepath.IsLocal(file) {
		return errPath
	}
	var path string
	for _, name := range strings.Split(filepath.ToSlash(file), "/") {
		path = filepath.Join(path, name)
		info, err := root.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || linked(info) {
			return errPath
		}
	}
	return nil
}

// nil denotes an absent file. Keep zero-length files distinct during rollback.
func read(root *os.Root, path string) ([]byte, error) {
	if err := checkPath(root, path); err != nil {
		return nil, err
	}
	info, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxConfig {
		return nil, errPath
	}
	file, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) || multipleLinks(file) {
		return nil, errPath
	}
	b, err := io.ReadAll(io.LimitReader(file, maxConfig+1))
	if len(b) > maxConfig {
		return nil, errPath
	}
	return b, err
}

type change struct {
	path          string
	before, after []byte
	backup        bool
}

func same(a, b []byte) bool { return (a == nil) == (b == nil) && bytes.Equal(a, b) }

func (c change) apply(root *os.Root) error {
	if err := checkPath(root, c.path); err != nil {
		return err
	}
	var tmp string
	if c.after != nil {
		if len(c.after) > maxConfig {
			return errConfig
		}
		dir := filepath.Dir(c.path)
		if err := root.MkdirAll(dir, 0700); err != nil {
			return err
		}
		tmp = c.path + ".seenzus-gateway-recovery-" + rand.Text()
		f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return err
		}
		defer func() {
			if tmp != "" {
				_ = root.Remove(tmp)
			}
		}()
		if err = protect(f); err == nil {
			_, err = f.Write(c.after)
		}
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil || closeErr != nil {
			return errors.Join(err, closeErr)
		}
	}
	if c.before == nil {
		if err := createExclusive(root, tmp, c.path); err != nil {
			return err
		}
		tmp = ""
		return nil
	}
	// On Unix the staged file becomes the previous inode in a single
	// exchange. Never remove that name on return, including on conflict.
	staged := tmp
	tmp = ""
	return c.publish(root, staged)
}

// Keep two distinct recovery points. The .bak snapshot is immutable from
// the client's perspective. The displaced file stays named so an editor
// saving through a previously opened handle never writes to a lost inode.
func (c change) publish(root *os.Root, tmp string) error {
	if tmp != "" {
		defer func() {
			if tmp != "" {
				_ = root.Remove(tmp)
			}
		}()
	}
	current, err := read(root, c.path)
	if err != nil {
		return err
	}
	if !same(current, c.before) {
		return errConflict
	}
	dir, err := root.OpenRoot(filepath.Dir(c.path))
	if err != nil {
		return err
	}
	defer dir.Close()
	name := filepath.Base(c.path)
	f, err := dir.Open(name)
	if err != nil {
		return err
	}
	info, statErr := f.Stat()
	original, lookupErr := dir.Lstat(name)
	if statErr != nil || lookupErr != nil || linked(original) || !info.Mode().IsRegular() || !os.SameFile(info, original) || multipleLinks(f) {
		f.Close()
		return errPath
	}
	// Protect the old inode before it is retained as a recovery file.
	// ReplaceFileW also inherits the original security descriptor.
	err = protect(f)
	f.Close()
	if err != nil {
		return err
	}
	var saved string
	if c.after == nil {
		saved = name + ".seenzus-gateway-recovery-" + rand.Text()
		if err = dir.Rename(name, saved); err != nil {
			return err
		}
	} else {
		if filepath.Dir(tmp) != filepath.Dir(c.path) {
			return errPath
		}
		saved, err = atomicReplace(dir, filepath.Base(tmp), name)
		if err != nil {
			return err
		}
		tmp = ""
	}
	return c.verifyPublished(dir, name, saved)
}

// A concurrent rename/save may have won after the final read. Its
// actual bytes are in saved, even if another writer races restoration.
func (c change) verifyPublished(dir *os.Root, name, saved string) error {
	displaced, err := read(dir, saved)
	if err == nil && same(displaced, c.before) {
		return nil
	}
	if err == nil {
		if active, e := read(dir, name); e == nil && same(active, c.after) {
			if c.after == nil {
				err = createExclusive(dir, saved, name)
			} else {
				_, err = atomicReplace(dir, saved, name)
			}
		}
	}
	return errors.Join(errConflict, err)
}

func backup(root *os.Root, c change) (change, error) {
	path := c.path + ".bak"
	for i := 1; i <= 1024; i++ {
		if err := checkPath(root, path); err != nil {
			return change{}, err
		}
		_, err := root.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return change{path: path, after: c.before}, nil
		}
		if err != nil {
			return change{}, err
		}
		path = fmt.Sprintf("%s.bak.%d", c.path, i)
	}
	return change{}, errConflict
}

func commit(root *os.Root, changes []change) (err error) {
	var applied []change
	defer func() {
		if err == nil {
			return
		}
		for i := len(applied) - 1; i >= 0; i-- {
			c := applied[i]
			reverse := change{path: c.path, before: c.after, after: c.before}
			if restoreErr := reverse.apply(root); restoreErr != nil {
				// Keep backups if a user edited a file while the transaction ran.
				err = errors.Join(err, restoreErr)
				return
			}
		}
	}()
	for _, c := range changes {
		if c.backup && c.before != nil {
			b, e := backup(root, c)
			if e != nil {
				return e
			}
			if e = b.apply(root); e != nil {
				return e
			}
			applied = append(applied, b)
		}
		if err = c.apply(root); err != nil {
			return err
		}
		applied = append(applied, c)
		// Persist the journal's directory entry before publishing any
		// client file. Windows exclusive creation already uses write-through.
		if c.path == receiptPath && c.after != nil && runtime.GOOS != "windows" {
			dir, e := root.Open(filepath.Dir(c.path))
			if e != nil {
				return e
			}
			e = dir.Sync()
			dir.Close()
			if e != nil {
				return e
			}
		}
	}
	return nil
}
