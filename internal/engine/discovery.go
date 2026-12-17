package engine

import (
	"bytes"
	"embed"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed seenzus_loader/__init__.py seenzus_loader/manifest.json
var discovery embed.FS

// Install only alongside a new managed configuration. Never enable an
// operator-provided module under the reserved name, or overwrite user code.
func prepareDiscovery(configDir string) error {
	root, err := os.OpenRoot(configDir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range []string{"custom_components", "custom_components/seenzus_loader"} {
		if err := root.Mkdir(name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if st, err := root.Lstat(name); err != nil || !st.IsDir() {
			return errors.New("invalid integration discovery directory")
		}
	}
	dir, err := root.OpenRoot(filepath.Join("custom_components", "seenzus_loader"))
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != "__init__.py" && entry.Name() != "manifest.json" {
			return errors.New("unexpected integration discovery content")
		}
	}
	for _, name := range []string{"__init__.py", "manifest.json"} {
		body, err := discovery.ReadFile("seenzus_loader/" + name)
		if err != nil {
			return err
		}
		f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, os.ErrExist) {
			st, err := dir.Lstat(name)
			if err != nil || !st.Mode().IsRegular() || st.Size() != int64(len(body)) {
				return errors.New("conflicting integration discovery file")
			}
			if existing, err := dir.ReadFile(name); err != nil || !bytes.Equal(existing, body) {
				return errors.New("modified integration discovery file")
			}
			continue
		}
		if err != nil {
			return err
		}
		_, err = f.Write(body)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}
