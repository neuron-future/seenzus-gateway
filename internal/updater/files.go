package updater

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"io"
	"os"
	"path/filepath"
	"runtime"
)

// No transaction path is taken from a manifest, receipt or journal. Walk
// components from the volume root, rejecting junctions before opening them.
func directory(path string) (*os.Root, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, unsafe
	}
	parent := filepath.Dir(path)
	if parent == path {
		return os.OpenRoot(path)
	}
	up, e := directory(parent)
	if e != nil {
		return nil, e
	}
	defer up.Close()
	return child(up, filepath.Base(path), false, false)
}
func child(parent *os.Root, name string, create, private bool) (*os.Root, error) {
	info, e := parent.Lstat(name)
	if errors.Is(e, os.ErrNotExist) && create {
		if e = parent.Mkdir(name, 0700); e != nil {
			return nil, e
		}
		info, e = parent.Lstat(name)
	}
	if e != nil {
		return nil, e
	}
	if !info.IsDir() || link(info) {
		return nil, unsafe
	}
	d, e := parent.OpenRoot(name)
	if e != nil {
		return nil, e
	}
	opened, e := d.Stat(".")
	if e != nil || !os.SameFile(opened, info) || !safeDirectory(d, opened, private) {
		d.Close()
		return nil, unsafe
	}
	return d, nil
}
func (m *Manager) storage(create bool) (*os.Root, error) {
	r, e := directory(m.root)
	if e != nil {
		return nil, e
	}
	defer r.Close()
	return child(r, "updates", create, true)
}
func (m *Manager) stage(version string, create bool) (*os.Root, error) {
	if !config.ReleaseVersion(version) {
		return nil, unsafe
	}
	d, e := m.storage(create)
	if e != nil {
		return nil, e
	}
	defer d.Close()
	s, e := child(d, "staging", create, true)
	if e != nil {
		return nil, e
	}
	defer s.Close()
	return child(s, version, create, true)
}
func regular(d *os.Root, name string) (os.FileInfo, error) {
	st, e := d.Lstat(name)
	if e != nil {
		return nil, e
	}
	if link(st) || !st.Mode().IsRegular() {
		return nil, unsafe
	}
	return st, nil
}
func openFile(d *os.Root, name string) (*os.File, error) {
	info, e := regular(d, name)
	if e != nil {
		return nil, e
	}
	f, e := d.Open(name)
	if e != nil {
		return nil, e
	}
	actual, e := f.Stat()
	if e != nil || !os.SameFile(actual, info) || !safeFile(f, actual) {
		f.Close()
		return nil, unsafe
	}
	return f, nil
}
func safeTarget(d *os.Root, name string) error {
	f, e := openFile(d, name)
	if errors.Is(e, os.ErrNotExist) {
		return nil
	}
	if e != nil {
		return e
	}
	return f.Close()
}
func readFile(d *os.Root, name string, limit int64) ([]byte, error) {
	f, e := openFile(d, name)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	data, e := io.ReadAll(io.LimitReader(f, limit+1))
	if e != nil || int64(len(data)) > limit {
		return nil, unsafe
	}
	return data, nil
}
func tempFile(d *os.Root, mode os.FileMode) (*os.File, string, error) {
	id, e := config.Random()
	if e != nil {
		return nil, "", e
	}
	name := ".ota-" + id
	f, e := d.OpenFile(name, os.O_WRONLY|os.O_EXCL|os.O_CREATE, mode)
	return f, name, e
}
func finish(f *os.File, e error) error {
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e == nil {
		e = closeErr
	}
	return e
}
func replace(d *os.Root, src, dst string) error {
	if safeTarget(d, dst) != nil {
		return unsafe
	}
	if e := d.Rename(src, dst); e != nil {
		return e
	}
	return syncDir(d)
}
func atomicBytes(d *os.Root, name string, data []byte) error {
	f, tmp, e := tempFile(d, 0600)
	if e != nil {
		return e
	}
	defer d.Remove(tmp)
	_, e = f.Write(data)
	if e = finish(f, e); e != nil {
		return e
	}
	return replace(d, tmp, name)
}
func fingerprint(d *os.Root, name string) (string, error) {
	f, e := openFile(d, name)
	if e != nil {
		return "", e
	}
	defer f.Close()
	h := sha256.New()
	n, e := io.Copy(h, io.LimitReader(f, maxArtifact+1))
	if e != nil || n > maxArtifact {
		return "", unsafe
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func validHeader(r io.ReaderAt, osName, arch string) bool {
	var head [64]byte
	if _, e := r.ReadAt(head[:], 0); e != nil {
		return false
	}
	le := binary.LittleEndian
	switch osName {
	case "windows":
		var pe [6]byte
		if string(head[:2]) != "MZ" {
			return false
		}
		_, e := r.ReadAt(pe[:], int64(le.Uint32(head[60:])))
		return e == nil && string(pe[:4]) == "PE\x00\x00" && (arch == "amd64" && le.Uint16(pe[4:]) == 0x8664 || arch == "arm64" && le.Uint16(pe[4:]) == 0xaa64)
	case "linux":
		machine := le.Uint16(head[18:])
		return string(head[:4]) == "\x7fELF" && head[4] == 2 && head[5] == 1 && (arch == "amd64" && machine == 62 || arch == "arm64" && machine == 183)
	case "darwin":
		cpu := le.Uint32(head[4:])
		return le.Uint32(head[:]) == 0xfeedfacf && (arch == "amd64" && cpu == 0x1000007 || arch == "arm64" && cpu == 0x100000c)
	}
	return false
}
func verifyFile(d *os.Root, name string, a artifact) error {
	f, e := openFile(d, name)
	if e != nil {
		return e
	}
	defer f.Close()
	if !validHeader(f, runtime.GOOS, runtime.GOARCH) {
		return unsafe
	}
	h := sha256.New()
	n, e := io.Copy(h, io.LimitReader(f, a.Size+1))
	if e != nil || n != a.Size || hex.EncodeToString(h.Sum(nil)) != a.SHA {
		return unsafe
	}
	return nil
}

type downloadWriter struct {
	io.Writer
	manager *Manager
}

func (w downloadWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.manager.dlDone.Add(int64(n))
	return n, err
}

func (m *Manager) download(ctx context.Context, doc manifest) error {
	if !m.configured() {
		return missingKey()
	}
	d, e := m.stage(doc.Version, true)
	if e != nil {
		return e
	}
	defer d.Close()
	a := doc.Targets[target]
	if verifyFile(d, "payload", a) == nil {
		return nil
	}
	f, tmp, e := tempFile(d, 0600)
	if e != nil {
		return e
	}
	defer d.Remove(tmp)
	n, e := m.get(ctx, a.URL, a.Size, downloadWriter{f, m})
	if e = finish(f, e); e != nil || n != a.Size || verifyFile(d, tmp, a) != nil {
		return unsafe
	}
	if e = replace(d, tmp, "payload"); e != nil {
		return e
	}
	return verifyFile(d, "payload", a)
}
func (m *Manager) clearStage(version string) {
	d, e := m.stage(version, false)
	if e != nil {
		return
	}
	if safeTarget(d, "payload") == nil {
		_ = d.Remove("payload")
	}
	d.Close()
	root, e := m.storage(false)
	if e != nil {
		return
	}
	defer root.Close()
	s, e := child(root, "staging", false, true)
	if e != nil {
		return
	}
	defer s.Close()
	_ = s.Remove(version) // never remove a non-empty tree
}
