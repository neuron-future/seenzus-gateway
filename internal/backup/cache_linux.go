package backup

import (
	"archive/tar"
	"errors"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Check source metadata before fileAttrs.apply can replace numeric IDs. Only
// the dependency cache follows the destination engine, never other bind data.
type restoreCache struct {
	engine, deps, version  fileAttrs
	engineIndex, depsIndex int
	discardVersion         bool
}

// Preserve the inheritance signal for admission, never apply special bits.
func snapshotMode(name string, st fs.FileInfo) int64 {
	mode := int64(st.Mode().Perm())
	version := path.Dir(config.LegacyUVLock)
	if st.IsDir() && st.Mode()&os.ModeSetgid != 0 &&
		(name == "engine" || name == path.Dir(version) || name == version) {
		mode |= 02000
	}
	return mode
}

func windowsDir(a fileAttrs) bool {
	return a.uid == 0 && a.gid == 0 && a.mode == 0777
}

// Returning true consumes a validated member without materializing it.
func (c *restoreCache) prepare(a *fileAttrs, h *tar.Header, dirs []fileAttrs) (bool, error) {
	version := path.Dir(config.LegacyUVLock)
	source := *a
	source.mode = os.FileMode(h.Mode)
	switch a.name {
	case "engine":
		c.engine, c.engineIndex = source, len(dirs)
		return false, nil
	case path.Dir(version):
		c.deps, c.depsIndex = source, len(dirs)
		return false, nil
	case version:
		// Directory attributes are applied in reverse after extraction. Leave
		// the shared deps parent untouched for archives without this cache.
		if h.Typeflag != tar.TypeDir || c.deps.name == "" || c.depsIndex >= len(dirs) {
			return false, errors.New("unsafe snapshot dependency directory")
		}
		// Old snapshots have no OS marker. Never treat Windows-style ACL
		// placeholders as trusted POSIX ownership or migrate their lock.
		if windowsDir(c.engine) && windowsDir(c.deps) && windowsDir(source) {
			dirs[c.engineIndex].mode, dirs[c.depsIndex].mode = 0700, 0700
			c.discardVersion = true
			return true, nil
		}
		if c.deps.mode&0022 != 0 || a.mode&0022 != 0 {
			return false, errors.New("unsafe snapshot dependency directory")
		}
		if os.Geteuid() == 0 {
			dirs[c.depsIndex].uid, dirs[c.depsIndex].gid = 0, 0
		}
		c.version = source
	default:
		if !strings.HasPrefix(a.name, version+"/") {
			return false, nil
		}
		if c.discardVersion {
			if a.name == config.LegacyUVLock && (h.Typeflag != tar.TypeReg || h.Size != 0 ||
				h.Mode != 0666 || h.Uid != 0 || h.Gid != 0) {
				return false, errors.New("invalid Windows snapshot uv lock")
			}
			return true, nil
		}
	}
	if a.name == config.LegacyUVLock {
		if h.Typeflag != tar.TypeReg || h.Size != 0 || (h.Mode != 0600 && h.Mode != 0666) ||
			a.uid < 0 || a.gid < 0 || (a.uid == 0 && a.gid != 0) {
			return false, errors.New("invalid snapshot uv lock")
		}
		parents := []fileAttrs{c.deps, c.version}
		if h.Mode == 0666 {
			parents = append(parents, c.engine)
		} else if c.engine.mode&02000 != 0 && c.engine.gid != a.gid {
			// The mount root may be group-writable. Only the inherited group
			// matters here, just as it does at normal engine startup.
			return false, errors.New("unsafe snapshot engine inherited group")
		}
		for _, parent := range parents {
			requireGroup := h.Mode == 0666 || parent.mode&02000 != 0
			if parent.name == "" || parent.uid != a.uid || (requireGroup && parent.gid != a.gid) || parent.mode&0022 != 0 {
				return false, errors.New("unsafe snapshot uv lock ancestry")
			}
		}
		if h.Mode == 0666 && os.Geteuid() == 0 && a.uid != 0 {
			return false, errors.New("system restore requires a root-owned legacy uv lock")
		}
	}
	if os.Geteuid() == 0 {
		a.uid, a.gid = 0, 0
	}
	return false, nil
}

func prepareRestoredLock(root string) error {
	return config.PrepareRestoredUVLock(root)
}

func validateRestore(root, incoming string) error {
	return config.ValidateSystemRestore(root, incoming, managed)
}
