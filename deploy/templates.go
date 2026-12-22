// Package deploy provides the versioned Compose templates included in the binary.
package deploy

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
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

// LegacyFull identifies only the unused, stock personal-install template
// shipped by 02e3b168 and 17a1bf03. It is never passed to Compose.
func LegacyFull(dir string) bool {
	sum := fullDigest(dir)
	return sum == "cb98d4841f9fe813aa49ed6289eac0085bc2e7f76e2d49e8a1c585124b6acc25" ||
		sum == "1e276c0b440a805c42d1529f3027345e4b5a6c14cc6c3cd57b118ad349049080"
}

func fullDigest(dir string) string {
	path := filepath.Join(dir, "compose.full.yml")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// These names and bytes are identical in 02e3b168 and 17a1bf03. Hash
// name, NUL, SHA-256(content) in path order. Only two complete trees are
// recognized. Per-file newline normalization could accept mixed/user edits.
func stockPersonal(dir string) bool {
	info, err := os.Lstat(filepath.Join(dir, "mosquitto"))
	if err != nil || !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return false
	}
	h := sha256.New()
	for _, name := range []string{
		"compose.base.yml", "compose.full.yml", "compose.machine.yml", "compose.matter.yml",
		"compose.mosquitto.yml", "compose.owner-engine.yml", "compose.owner-mosquitto.yml",
		"compose.update.yml", "compose.zigbee2mqtt.yml", "engine_guard.py", "mosquitto/mosquitto.conf",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		stat, err := os.Lstat(path)
		if err != nil || !stat.Mode().IsRegular() || stat.Size() > 64<<10 {
			return false
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		sum := sha256.Sum256(b)
		h.Write([]byte(name + "\x00"))
		h.Write(sum[:])
	}
	switch fmt.Sprintf("%x", h.Sum(nil)) {
	case "191c39d47457220bbabc7549ec1871fc76d134d98f92bd682c5807262cc62f0c",
		"d8ff5f487d693c21f40c9723deccc8b76ef0de10bc526b93d3cb053796f15dbd":
		return true
	}
	return false
}

// CheckReleaseTemplates accepts missing current files that Materialize supplies.
func CheckReleaseTemplates(dir string, machine bool) error {
	if info, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil || !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return errors.New("unsafe deployment directory")
	}
	// Compose implicitly reads this file even with explicit -f arguments.
	if _, err := os.Lstat(filepath.Join(dir, ".env")); !errors.Is(err, os.ErrNotExist) {
		return errors.New("unexpected Compose environment file")
	}
	if !machine && LegacyFull(dir) {
		if !stockPersonal(dir) {
			return errors.New("incomplete, mixed or modified legacy personal templates")
		}
		// Only the new pin overlays may be absent on first preview.
		present := 0
		for _, name := range []string{"compose.pinned.yml", "compose.pinned-init.yml"} {
			if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
				present++
				if err := verifyFiles(dir, name); err != nil {
					return err
				}
			}
		}
		if present == 1 {
			return errors.New("incomplete installed pin overlays")
		}
		return nil
	}
	names, err := fs.Glob(templates, "*.yml")
	if err != nil {
		return err
	}
	for _, name := range append(names, "engine_guard.py") {
		if _, err := os.Lstat(filepath.Join(dir, name)); errors.Is(err, os.ErrNotExist) {
			continue
		}
		// The unused full-stack sample embeds the control plane version.
		// Materialize preserves the official 0.3.2 file on a manual upgrade.
		if name == "compose.full.yml" && fullDigest(dir) == "cdce18f138a22b33a9b4dca61f0fd3b900eb8602d4ab986695388a892b1cdbc4" {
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
