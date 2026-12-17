// Package deploy provides the versioned Compose templates included in the binary.
package deploy

import (
	"bytes"
	"embed"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

//go:embed *.yml mosquitto/*.conf engine_guard.py
var templates embed.FS

// An existing installation or imported backup must not be able to substitute
// a host-published first-run service or remove its ownership guard.
func VerifyMachine(dir string) error {
	return verifyFiles(dir, "compose.machine.yml", "engine_guard.py")
}

// Check existing managed templates before installation. Missing templates
// are supplied by Materialize, never substituted for an edited file.
func CheckReleaseTemplates(dir string) error {
	if info, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil || !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return errors.New("unsafe deployment directory")
	}
	names, err := fs.Glob(templates, "*.yml")
	if err != nil {
		return err
	}
	for _, name := range append(names, "engine_guard.py") {
		if _, err := os.Lstat(filepath.Join(dir, name)); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := verifyFiles(dir, name); err != nil {
			return err
		}
	}
	return nil
}

func VerifyUpdate(dir string) error { return verifyFiles(dir, "compose.update.yml") }
func verifyFiles(dir string, names ...string) error {
	for _, name := range names {
		want, err := templates.ReadFile(name)
		if err != nil {
			return err
		}
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(want)) {
			return errors.New("missing or modified machine deployment template")
		}
		actual, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(actual, want) {
			return errors.New("modified machine deployment template")
		}
	}
	return nil
}

// Materialize fills missing templates. Restored or operator-edited files are preserved.
func Materialize(dir string) error {
	return fs.WalkDir(templates, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(dir, filepath.FromSlash(path))
		if d.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		if _, err := os.Stat(target); err == nil {
			return nil
		} else if !os.IsNotExist(err) {
			return err
		}
		data, err := templates.ReadFile(path)
		if err != nil {
			return err
		}
		f, err := os.CreateTemp(filepath.Dir(target), ".template-")
		if err != nil {
			return err
		}
		defer os.Remove(f.Name())
		_, err = f.Write(data)
		ce := f.Close()
		if err != nil {
			return err
		}
		if ce != nil {
			return ce
		}
		return os.Rename(f.Name(), target)
	})
}
