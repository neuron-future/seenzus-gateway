// Package mountguard confines restore traversal to the data root's Linux mount.
package mountguard

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// Stat reports the mount of the entry itself, including same-device binds.
// An empty name checks the open descriptor, not its original path.
func Stat(parent int, name string) (unix.Statx_t, error) {
	var st unix.Statx_t
	flags := unix.AT_SYMLINK_NOFOLLOW | unix.AT_NO_AUTOMOUNT
	if name == "" {
		flags |= unix.AT_EMPTY_PATH
	}
	if err := unix.Statx(parent, name, flags, unix.STATX_MNT_ID|unix.STATX_TYPE, &st); err != nil {
		return st, err
	}
	if st.Mask&unix.STATX_MNT_ID == 0 {
		return st, errors.New("cannot verify system mount boundary")
	}
	return st, nil
}

// Check inspects only mount boundaries. A replacement need not inherit the
// old files' ownership or permission requirements.
func Check(base string, names ...string) error {
	return walk(base, names, false)
}

// Remove first rejects an existing mount before deleting any siblings.
// Repeat the checks during removal to handle mounts added after preflight.
func Remove(base, name string) error {
	return walk(base, []string{name}, true)
}

func walk(base string, names []string, remove bool) error {
	fd, err := unix.Open(base, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_PATH, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	root, err := Stat(fd, "")
	if err != nil {
		return err
	}
	for _, name := range names {
		if !filepath.IsLocal(name) || filepath.Base(name) != name || name == "." {
			return errors.New("invalid restore component")
		}
		if err := visit(fd, name, root.Mnt_id, false); err != nil {
			return fmt.Errorf("restore component %s: %w", name, err)
		}
		if remove {
			// Keep the original base descriptor and mount ID for both passes.
			if err := visit(fd, name, root.Mnt_id, true); err != nil {
				return fmt.Errorf("clean restore component %s: %w", name, err)
			}
		}
	}
	return nil
}

func visit(parent int, name string, mount uint64, remove bool) error {
	st, err := Stat(parent, name)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	if st.Mnt_id != mount {
		return fmt.Errorf("unexpected mount in restore data: %s", name)
	}
	if st.Mask&unix.STATX_TYPE == 0 {
		return errors.New("cannot verify restore entry type")
	}
	flags := 0
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return err
		}
		dir := os.NewFile(uintptr(fd), name)
		defer dir.Close()
		// The name may have become a mount since Stat. Never enumerate an
		// unchecked descriptor. All child operations stay relative to it.
		opened, err := Stat(fd, "")
		if err != nil {
			return err
		}
		if opened.Mnt_id != mount {
			return fmt.Errorf("unexpected mount in restore data: %s", name)
		}
		for {
			children, err := dir.Readdirnames(128)
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			for _, child := range children {
				if err := visit(fd, child, mount, remove); err != nil {
					return err
				}
			}
		}
		flags = unix.AT_REMOVEDIR
	}
	if remove {
		// unlinkat never follows a link or removes a mounted entry.
		return unix.Unlinkat(parent, name, flags)
	}
	return nil
}
