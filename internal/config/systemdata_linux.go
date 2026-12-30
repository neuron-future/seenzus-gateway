package config

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/neuron-future/seenzus-gateway/internal/mountguard"
	"golang.org/x/sys/unix"
)

// Install, uninstall and restore retain full tree validation.
func ValidateSystemData(root string) error {
	return validateSystemData(root, validateSystemTree)
}

// Only control startup and host owner recovery can run without the optional
// signing store. Its permissions, links and mounts are checked before use.
func ValidateControlData(root string) error {
	return validateSystemData(root, func(abs string) error {
		return restoreView{controlOnly: true}.validate(abs, filepath.WalkDir)
	})
}

func lanMountSafe(root string) bool {
	if filepath.Clean(root) != "/var/lib/seenzus-gateway" || ExternalEngine(root) {
		return true
	}
	return mountguard.Check(root, lanIdentityDir) == nil
}

// ValidateSystemInstall is only for the first system install under the
// receipt lock. Daemon starts, uninstalls and restores never take this path.
func ValidateSystemInstall(root string) error {
	return validateSystemData(root, func(abs string) error {
		return restoreView{firstInstall: true}.validate(abs, filepath.WalkDir)
	})
}

// ValidateSystemRestore checks the post-swap layout without moving any files.
// The staging tree is part of the same walk, so mount checks use the live root.
func ValidateSystemRestore(root, incoming string, managed []string) error {
	err := validateSystemData(root, func(abs string) error {
		stage, err := filepath.Abs(incoming)
		if err != nil || stage != filepath.Join(abs, ".seenzus-gateway-restore", "new") {
			return errors.New("invalid system restore staging path")
		}
		view := restoreView{stage: stage, managed: managed}
		return view.validate(abs, filepath.WalkDir)
	})
	if err != nil {
		return err
	}
	// The old components are not part of the projected layout, but rename
	// can carry their child mounts into the transaction's cleanup tree.
	return mountguard.Check(root, managed...)
}

func validateSystemData(root string, validate func(string) error) error {
	const target = "/var/lib/seenzus-gateway"
	abs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	if abs != target {
		if real, e := filepath.EvalSymlinks(abs); e == nil && real == target {
			return errors.New("system data cannot be accessed through a link")
		}
		return nil
	}
	if ExternalEngine(root) {
		return nil
	}
	for _, dir := range []string{"/", "/var", "/var/lib"} {
		info, e := os.Lstat(dir)
		if e != nil || !info.IsDir() || !systemOwner(info) {
			return errors.New("system data parent must be root-owned and protected")
		}
	}
	// The installer receipt and lock are siblings of the binary, outside
	// the data tree. They must never inherit the runtime exception.
	for _, path := range []string{"/usr/local/bin/seenzus-gateway.install.json", "/usr/local/bin/seenzus-gateway.install.json.lock"} {
		st, e := os.Lstat(path)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil || !st.Mode().IsRegular() || !systemOwner(st) {
			return errors.New("unsafe system installation receipt or lock")
		}
	}
	return validate(abs)
}

func systemOwner(info fs.FileInfo) bool {
	s, ok := info.Sys().(*syscall.Stat_t)
	return ok && s.Uid == 0 && info.Mode().Perm()&0022 == 0 &&
		(info.IsDir() || info.Mode().IsRegular() && s.Nlink == 1)
}

func validateSystemTree(root string) error {
	return validateSystemTreeWith(root, filepath.WalkDir)
}

var errRuntimeMoved = errors.New("container runtime entry disappeared during validation")

// LegacyUVLock is the only historical lock eligible for migration.
const LegacyUVLock = "engine/deps/ha-2026.12.2-py314/.lock"

// PrepareRestoredUVLock runs only on authenticated, isolated restore data.
// Personal restores use the daemon identity selected by compose.owner-engine.
func PrepareRestoredUVLock(root string) error {
	st, err := os.Lstat(filepath.Join(root, LegacyUVLock))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	uid, gid := uint32(os.Geteuid()), uint32(os.Getegid())
	if uid == 0 {
		gid = 0
	}
	_, err = checkUVLock(root, st, uid, gid)
	return err
}

// System admission always passes 0:0. Restore uses the target engine owner.
// Pin each directory and never cross a mount or link during migration.
func checkUVLock(root string, seen fs.FileInfo, uid, gid uint32) (fs.FileInfo, error) {
	valid := func(info fs.FileInfo) bool {
		s, ok := info.Sys().(*syscall.Stat_t)
		return ok && s.Uid == uid && s.Gid == gid && s.Nlink == 1 && info.Size() == 0 &&
			(info.Mode() == 0600 || info.Mode() == 0666)
	}
	if !valid(seen) {
		return nil, errors.New("expected a single-link empty uv lock owned by the engine")
	}
	if seen.Mode() == 0600 {
		return seen, nil
	}
	parent, err := unix.Open(root, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(parent)
	how := unix.OpenHow{Flags: unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV}
	for _, name := range strings.Split(filepath.Dir(LegacyUVLock), "/") {
		parent, err = unix.Openat2(parent, name, &how)
		if err != nil {
			return nil, err
		}
		defer unix.Close(parent)
		var s unix.Stat_t
		if err = unix.Fstat(parent, &s); err != nil || s.Uid != uid || s.Gid != gid || s.Mode&0022 != 0 {
			return nil, errors.New("unprotected uv lock parent")
		}
	}
	how.Flags = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC
	fd, err := unix.Openat2(parent, ".lock", &how)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), LegacyUVLock)
	defer file.Close()
	if err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return nil, err
	}
	before, err := file.Stat()
	if err != nil || !os.SameFile(before, seen) || !valid(before) || before.Mode() != 0666 {
		return nil, errors.New("uv lock changed during validation")
	}
	if err = file.Chmod(0600); err != nil {
		return nil, err
	}
	after, err := os.Lstat(filepath.Join(root, LegacyUVLock))
	if err != nil || !os.SameFile(after, seen) || !valid(after) || after.Mode() != 0600 {
		return nil, errors.New("cannot verify migrated uv lock")
	}
	return after, nil
}

func validateSystemTreeWith(root string, walk func(string, fs.WalkDirFunc) error) error {
	return restoreView{}.validate(root, walk)
}

type restoreView struct {
	controlOnly  bool
	firstInstall bool
	stage        string
	managed      []string
}

// Retry a fresh enumeration, never turn a missed check into an admission.
func (v restoreView) validate(root string, walk func(string, fs.WalkDirFunc) error) error {
	for attempt := 0; attempt < 3; attempt++ {
		err := v.inspectSystemTree(root, walk)
		if err != errRuntimeMoved {
			return err
		}
	}
	return errRuntimeMoved
}

func (v restoreView) inspectSystemTree(root string, walk func(string, fs.WalkDirFunc) error) error {
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() || !systemOwner(info) || info.Mode().Perm()&0077 != 0 {
		return errors.New("system gateway data must be a root-owned private directory (0700); migrate to a fresh directory offline")
	}
	var mount uint64
	stageSeen := false
	err = walk(root, func(path string, d fs.DirEntry, walkErr error) error {
		// Only these two bind mounts contain files created by container
		// users. Never relax the host's credentials, receipts or templates.
		rel, e := filepath.Rel(root, path)
		if e != nil {
			return e
		}
		if v.controlOnly && rel == lanIdentityDir {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		dataRoot := root
		if v.stage != "" {
			// Old components get a separate mount-only walk before journaling.
			if slices.Contains(v.managed, rel) && walkErr == nil {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if staged, ok := strings.CutPrefix(path, v.stage+"/"); ok {
				rel, dataRoot = staged, v.stage
			}
		}
		top, _, child := strings.Cut(rel, "/")
		runtimeData := top == "mosquitto" || top == "engine"
		lookupError := func(err error) error {
			if runtimeData && child && errors.Is(err, fs.ErrNotExist) {
				return errRuntimeMoved
			}
			return err
		}
		if walkErr != nil {
			return lookupError(walkErr)
		}
		st, e := d.Info()
		if e != nil {
			return lookupError(e)
		}
		if path == v.stage {
			stageSeen = st.IsDir()
		}
		if rel == LegacyUVLock {
			st, e = checkUVLock(dataRoot, st, 0, 0)
			if e != nil {
				return fmt.Errorf("unsafe %s: stop engine and review offline: %w", rel, e)
			}
		}
		if runtimeData {
			stat, ok := st.Sys().(*syscall.Stat_t)
			if !ok || st.Mode().Perm()&0002 != 0 ||
				(!st.IsDir() && (rel == top || !st.Mode().IsRegular() || stat.Nlink != 1)) {
				return fmt.Errorf("unsafe container runtime data: %s", path)
			}
		} else if !systemOwner(st) {
			return fmt.Errorf("unsafe system data ownership or permissions: %s", path)
		}
		attr, e := mountguard.Stat(unix.AT_FDCWD, path)
		if e != nil {
			return lookupError(e)
		}
		if path == root {
			mount = attr.Mnt_id
		}
		if mount != attr.Mnt_id {
			return errors.New("unexpected mount in system data")
		}
		return nil
	})
	if err != nil {
		return err
	}
	if v.stage != "" && !stageSeen {
		return errors.New("missing system restore staging directory")
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) == 0 {
		return err
	}
	if v.firstInstall && slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == ownerFile }) {
		if _, e := os.Lstat(filepath.Join(root, "config.json")); errors.Is(e, os.ErrNotExist) {
			return validateOfflineInstall(root, info, entries)
		}
		// A retained or reviewed installation must have an already bound
		// owner record. A raw seed cannot ride along with an old stamp.
		if _, e := readOwner(root); e != nil {
			return e
		}
	}
	stamp, _ := os.ReadFile(filepath.Join(root, ".seenzus-gateway-installed-data"))
	if string(stamp) == fmt.Sprintf("%x", sha256.Sum256([]byte(root+"\n/usr/local/bin/seenzus-gateway"))) {
		return nil
	}
	// Reviewed imports are never marked as installer-owned for --purge-data.
	approved, _ := os.ReadFile(filepath.Join(root, ".seenzus-gateway-system-reviewed"))
	if string(approved) == "reviewed-system-import-v1\n" {
		return nil
	}
	return errors.New("unmanaged system data: migrate offline into a new root-only directory and review its configuration, credentials and deploy templates before explicit approval")
}

// The walk above has already rejected mount crossings and unsafe ownership.
// No lock, stamp, review marker or runtime directory belongs in a seed.
func validateOfflineInstall(root string, info fs.FileInfo, entries []fs.DirEntry) error {
	invalid := errors.New("invalid offline provisioning: use a new private directory with the original owner approval and optional LAN settings")
	if info.Mode() != os.ModeDir|0700 || len(entries) > 2 {
		return invalid
	}
	owner := false
	for _, entry := range entries {
		fi, err := entry.Info()
		if err != nil || !systemOwner(fi) || fi.Mode() != 0600 || fi.Size() > 8192 {
			return invalid
		}
		if entry.Name() != ownerFile && entry.Name() != "web-lan.json" {
			return invalid
		}
		data, err := ReadManagedFile(filepath.Join(root, entry.Name()))
		if err != nil {
			return invalid
		}
		if entry.Name() == ownerFile {
			owner = len(data) <= 4096 && validOfflineSeed(data)
			continue
		}
		lan, err := ParseLANPolicy(data)
		if err != nil || lan.Certificate != "" && lan.Certificate == lan.Key {
			return invalid
		}
		if lan.Certificate == "" {
			continue
		}
		for _, path := range []string{lan.Certificate, lan.Key} {
			if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\r\n") ||
				path == "/" || path == root || strings.HasPrefix(path, root+"/") {
				return invalid
			}
		}
	}
	if !owner {
		return invalid
	}
	return nil
}
