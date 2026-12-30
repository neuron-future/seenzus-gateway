package engine

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

//go:embed seenzus_loader/__init__.py seenzus_loader/manifest.json
var discovery embed.FS

var errUnmanagedDirectory = errors.New("unsafe engine configuration directory")

// Open one literal path component at a time. Root.OpenRoot permits in-tree
// symlinks, so also compare the directory handle with the Lstat result.
func managedDirectory(parent *os.Root, name string) (*os.Root, error) {
	if err := parent.Mkdir(name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	return openManagedDirectory(parent, name)
}

func openManagedDirectory(parent *os.Root, name string) (*os.Root, error) {
	st, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() || st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil, errUnmanagedDirectory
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

// RefreshDiscovery runs under ServiceMu before a managed integration restart.
// An already running engine can still have the previous helper in memory.
func (c *Client) RefreshDiscovery() error {
	base, err := openGatewayRoot(c.Root)
	if err != nil {
		return err
	}
	defer base.Close()
	dir, err := openManagedDirectory(base, "engine")
	if err != nil {
		return err
	}
	defer dir.Close()
	return refreshDiscovery(dir)
}

// Only consider small regular files. A nil body denotes an operator file.
func readDiscoveryFile(dir *os.Root, name string) (os.FileInfo, []byte, error) {
	return readManagedFile(dir, name, 4096)
}

func readManagedFile(dir *os.Root, name string, limit int64) (os.FileInfo, []byte, error) {
	st, err := dir.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || st.Size() > limit {
		return nil, nil, err
	}
	f, err := dir.Open(name)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	if held, err := f.Stat(); err != nil || !os.SameFile(st, held) {
		return nil, nil, errors.New("managed file changed")
	}
	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(body)) > limit {
		return nil, nil, err
	}
	return st, body, err
}

// Never add an integration to an existing operator configuration. The original
// helper had no receipt, so require its exact two-file distribution, including
// the unchanged manifest. Only the official pre-verify_flow module is eligible.
func refreshDiscovery(root *os.Root) error {
	components, err := openManagedDirectory(root, "custom_components")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer components.Close()
	dir, err := openManagedDirectory(components, "seenzus_loader")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil || len(entries) != 2 || entries[0].Name() != "__init__.py" || entries[1].Name() != "manifest.json" {
		return err
	}
	const module = "__init__.py"
	previous, body, err := readDiscoveryFile(dir, module)
	if err != nil || body == nil {
		return err
	}
	sum := sha256.Sum256(body)
	switch hex.EncodeToString(sum[:]) {
	case "24ad0f975ee48e89c846fc6721ba01eea33b05c6e961fd9bf3c534fab96251c6", // v0.3.4, LF
		"19ddd8afc41d05dfcfc3baec2c4ac0860ebaf88c6bbc29d48a4eb2286b43cb7a": // CRLF
	default:
		return nil
	}
	_, actual, err := readDiscoveryFile(dir, "manifest.json")
	if err != nil || actual == nil {
		return err
	}
	expected, err := discovery.ReadFile("seenzus_loader/manifest.json")
	if err != nil {
		return err
	}
	lf := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) }
	if !bytes.Equal(lf(actual), lf(expected)) {
		return nil
	}
	replacement, err := discovery.ReadFile("seenzus_loader/" + module)
	if err != nil {
		return err
	}
	id, err := config.Random()
	if err != nil {
		return err
	}
	name := ".seenzus-loader-" + id
	tmp, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer dir.Remove(name)
	if _, err = tmp.Write(replacement); err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if current, data, err := readDiscoveryFile(dir, module); err != nil || !os.SameFile(previous, current) || !bytes.Equal(body, data) {
		return errors.New("integration discovery module changed")
	}
	return dir.Rename(name, module)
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
