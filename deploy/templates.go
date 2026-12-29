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
	"slices"
)

//go:embed *.yml mosquitto/*.conf engine_guard.py
var templates embed.FS

const (
	fullName = "compose.full.yml"
	full032  = "cdce18f138a22b33a9b4dca61f0fd3b900eb8602d4ab986695388a892b1cdbc4"
	full034  = "e76ce90982b5e2d2091d775710b3636a9a0f8dec2f3229fdf7cdb4fc83b73100"
)

var errModified = errors.New("modified machine deployment template")

// ManagedTemplates returns the exact files Materialize owns. A rollback
// must never derive destination paths from a saved update record.
func ManagedTemplates() (map[string][]byte, error) {
	files := make(map[string][]byte)
	err := fs.WalkDir(templates, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		files[name], err = templates.ReadFile(name)
		return err
	})
	return files, err
}

// RestorableTemplate limits replacement to the one historical file
// Materialize refreshes. Other existing templates are never overwritten.
func RestorableTemplate(name string, data []byte) bool {
	return name == fullName && fmt.Sprintf("%x", sha256.Sum256(data)) == full034
}

// An existing installation or imported backup must not be able to substitute
// a host-published first-run service or remove its ownership guard.
func VerifyMachine(dir string) error {
	err := verifyFiles(dir, "compose.machine.yml", "engine_guard.py")
	if err != nil && BaselineMachine(dir) {
		return CheckReleaseTemplates(dir, true)
	}
	return err
}

// BaselineMachine matches the original machine and guard as a pair, even
// before Materialize supplies the other templates. Accept LF or CRLF only
// as a unit. CheckReleaseTemplates still checks every other installed file.
func BaselineMachine(dir string) bool {
	h := sha256.New()
	for _, name := range []string{"compose.machine.yml", "engine_guard.py"} {
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 64<<10 {
			return false
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		sum := sha256.Sum256(b)
		h.Write(sum[:])
	}
	sum := fmt.Sprintf("%x", h.Sum(nil))
	return sum == "230bc8a5af6538fa5410ca0890669b9622b33a6c818ef2e0d1dc80cb075198c7" || sum == "897ff232f161521f6d5621fcf7b30ac811dab77ffc786f09d8615ab09d260d22"
}

// LegacyFull identifies only the unused, stock personal-install template
// shipped by 02e3b168 and 17a1bf03. It is never passed to Compose.
func LegacyFull(dir string) bool {
	sum := fullDigest(dir)
	return sum == "cb98d4841f9fe813aa49ed6289eac0085bc2e7f76e2d49e8a1c585124b6acc25" ||
		sum == "1e276c0b440a805c42d1529f3027345e4b5a6c14cc6c3cd57b118ad349049080"
}

func fullDigest(dir string) string {
	path := filepath.Join(dir, fullName)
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
func stockPersonal(dir string) bool { return stockTree(dir, false) }

// StockBaseline recognizes only the complete 88ebdba3 tree. Keep these files
// in place so a retained-data downgrade can still use the original binary.
func StockBaseline(dir string) bool { return stockTree(dir, true) }

func stockTree(dir string, baseline bool) bool {
	info, err := os.Lstat(filepath.Join(dir, "mosquitto"))
	if err != nil || !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return false
	}
	h := sha256.New()
	names := []string{
		"compose.base.yml", "compose.full.yml", "compose.machine.yml", "compose.matter.yml",
		"compose.mosquitto.yml", "compose.owner-engine.yml", "compose.owner-mosquitto.yml",
		"compose.update.yml", "compose.zigbee2mqtt.yml", "engine_guard.py", "mosquitto/mosquitto.conf",
	}
	if baseline {
		names = append(names, "compose.pinned-init.yml", "compose.pinned.yml")
		slices.Sort(names)
	}
	for _, name := range names {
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
	sum := fmt.Sprintf("%x", h.Sum(nil))
	if baseline {
		return sum == "4c14f07259b8327bc33bef6a82cffd9c291e8dad7d9e130abd3d67fdc11e45ee" || sum == "9a7d37e3e2f1bc7fe55a552ec09dfe8f5f2078461716bb37eaa6a0536db4e8c9"
	}
	switch sum {
	case "191c39d47457220bbabc7549ec1871fc76d134d98f92bd682c5807262cc62f0c",
		"d8ff5f487d693c21f40c9723deccc8b76ef0de10bc526b93d3cb053796f15dbd":
		return true
	}
	return false
}

// CheckReleaseTemplates accepts missing current files that Materialize supplies.
func CheckReleaseTemplates(dir string, machine bool) error {
	return checkReleaseTemplates(dir, machine, templates)
}

func checkDeploymentDir(dir string) error {
	if info, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil || !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return errors.New("unsafe deployment directory")
	}
	return nil
}

func checkReleaseTemplates(dir string, machine bool, source fs.ReadFileFS) error {
	if err := checkDeploymentDir(dir); err != nil {
		return err
	}
	// Compose implicitly reads this file even with explicit -f arguments.
	if _, err := os.Lstat(filepath.Join(dir, ".env")); !errors.Is(err, os.ErrNotExist) {
		return errors.New("unexpected Compose environment file")
	}
	if StockBaseline(dir) {
		return nil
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
	names, err := fs.Glob(source, "*.yml")
	if err != nil {
		return err
	}
	pair := machine && BaselineMachine(dir)
	for _, name := range append(names, "engine_guard.py") {
		if pair && (name == "compose.machine.yml" || name == "engine_guard.py") {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, name)); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if name == fullName {
			if _, err := needsFullRefresh(dir, source); err != nil {
				return err
			}
			continue
		}
		if err := verifyFiles(dir, name); err != nil {
			return err
		}
	}
	return nil
}

func VerifyPins(dir string, machine bool) error {
	if machine {
		return verifyFiles(dir, "compose.pinned.yml", "compose.pinned-init.yml")
	}
	return verifyFiles(dir, "compose.pinned.yml")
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
			return errModified
		}
	}
	return nil
}

// The unused full-stack sample embeds the control image version. Preview
// accepts the same bytes as installation, without touching the data directory.
func needsFullRefresh(dir string, source fs.ReadFileFS) (bool, error) {
	want, err := source.ReadFile(fullName)
	if err != nil {
		return false, err
	}
	switch fullDigest(dir) {
	case fmt.Sprintf("%x", sha256.Sum256(want)), full032:
		// The 0.3.2 sample participates in the retained baseline tree hash.
		return false, nil
	case full034:
		return true, nil
	default:
		return false, errModified
	}
}

// Materialize fills missing templates and refreshes only the reviewed full-stack sample.
func Materialize(dir string) error {
	return materialize(dir, templates, true)
}

// PrepareStartup supplies runtime files without replacing the previous
// package's sample. Compose never uses that sample to start the engine.
func PrepareStartup(dir string) error {
	return materialize(dir, templates, false)
}

// PendingFullRefresh reports whether a healthy daemon should commit an upgrade.
func PendingFullRefresh(dir string) bool {
	refresh, err := needsFullRefresh(dir, templates)
	return err == nil && refresh
}

func materialize(dir string, source fs.ReadFileFS, refreshFull bool) error {
	if err := checkDeploymentDir(dir); err != nil {
		return err
	}
	return fs.WalkDir(source, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(dir, filepath.FromSlash(path))
		if d.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		previous, err := os.Lstat(target)
		if err == nil {
			if path != fullName || LegacyFull(dir) {
				return nil
			}
			if refresh, err := needsFullRefresh(dir, source); err != nil || !refresh || !refreshFull {
				return err
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		data, err := source.ReadFile(path)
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
		if path == fullName {
			// Recheck identity and bytes after staging, before replacing the old sample.
			current, err := os.Lstat(target)
			if previous == nil {
				if !errors.Is(err, os.ErrNotExist) {
					return errModified
				}
			} else if err != nil || !os.SameFile(previous, current) || fullDigest(dir) != full034 {
				return errModified
			}
		}
		return os.Rename(f.Name(), target)
	})
}
