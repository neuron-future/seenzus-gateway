package backup

import (
	"archive/tar"
	"errors"
	"os"
	"path"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Check source metadata before fileAttrs.apply can replace numeric IDs. Only
// the dependency cache follows the destination engine, never other bind data.
type restoreCache struct {
	engine, deps, version fileAttrs
	depsIndex             int
}

func (c *restoreCache) prepare(a *fileAttrs, h *tar.Header, dirs []fileAttrs) error {
	version := path.Dir(config.LegacyUVLock)
	switch a.name {
	case "engine":
		c.engine = *a
		return nil
	case path.Dir(version):
		c.deps = *a
		c.depsIndex = len(dirs)
		return nil
	case version:
		// Directory attributes are applied in reverse after extraction. Leave
		// the shared deps parent untouched for archives without this cache.
		if h.Typeflag != tar.TypeDir || c.deps.name == "" || c.depsIndex >= len(dirs) ||
			c.deps.mode&0022 != 0 || a.mode&0022 != 0 {
			return errors.New("unsafe snapshot dependency directory")
		}
		if os.Geteuid() == 0 {
			dirs[c.depsIndex].uid, dirs[c.depsIndex].gid = 0, 0
		}
		c.version = *a
	default:
		if !strings.HasPrefix(a.name, version+"/") {
			return nil
		}
	}
	if a.name == config.LegacyUVLock {
		if h.Typeflag != tar.TypeReg || h.Size != 0 || (h.Mode != 0600 && h.Mode != 0666) ||
			a.uid < 0 || a.gid < 0 || (a.uid == 0 && a.gid != 0) {
			return errors.New("invalid snapshot uv lock")
		}
		parents := []fileAttrs{c.deps, c.version}
		if h.Mode == 0666 {
			parents = append(parents, c.engine)
		}
		for _, parent := range parents {
			if parent.name == "" || parent.uid != a.uid || parent.gid != a.gid || parent.mode&0022 != 0 {
				return errors.New("unsafe snapshot uv lock ancestry")
			}
		}
		if h.Mode == 0666 && os.Geteuid() == 0 && a.uid != 0 {
			return errors.New("system restore requires a root-owned legacy uv lock")
		}
	}
	if os.Geteuid() == 0 {
		a.uid, a.gid = 0, 0
	}
	return nil
}

func prepareRestoredLock(root string) error {
	return config.PrepareRestoredUVLock(root)
}
