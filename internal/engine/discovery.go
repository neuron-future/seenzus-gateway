package engine

import (
	"bytes"
	"embed"
	"errors"
	"io/fs"
	"os"
)

//go:embed seenzus_loader/__init__.py seenzus_loader/manifest.json
var discovery embed.FS

// Open one literal path component at a time. Root.OpenRoot permits in-tree
// symlinks, so also compare the directory handle with the Lstat result.
func managedDirectory(parent *os.Root, name string) (*os.Root, error) {
	if err := parent.Mkdir(name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	st, err := parent.Lstat(name)
	if err != nil || !st.IsDir() || st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil, errors.New("unsafe engine configuration directory")
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	held, err := dir.Stat(".")
	if err != nil || !os.SameFile(st, held) {
		dir.Close()
		return nil, errors.New("engine configuration directory changed")
	}
	return dir, nil
}

// Install only alongside a new managed configuration. Never enable an
// operator-provided module under the reserved name, or overwrite user code.
func prepareDiscovery(root *os.Root) error {
	components, err := managedDirectory(root, "custom_components")
	if err != nil {
		return err
	}
	defer components.Close()
	dir, err := managedDirectory(components, "seenzus_loader")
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
