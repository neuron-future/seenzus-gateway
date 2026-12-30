package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func sample(t *testing.T, base, name, data string) {
	t.Helper()
	p := filepath.Join(base, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}
func wantFile(t *testing.T, base, name, want string) {
	t.Helper()
	p := filepath.Join(base, filepath.FromSlash(name))
	b, err := os.ReadFile(p)
	if err != nil || string(b) != want {
		t.Fatalf("unexpected content for %s: %v", name, err)
	}
}

func TestSnapshotRestoreAndRestartRollback(t *testing.T) {
	root := t.TempDir()
	var lifecycle []string
	failNext := false
	m := New(root, filepath.Join(root, "deploy"),
		func(context.Context) error { lifecycle = append(lifecycle, "stop"); return nil },
		func(context.Context) error {
			lifecycle = append(lifecycle, "start")
			if failNext {
				failNext = false
				return errors.New("injected restart failure")
			}
			return nil
		})
	for name, value := range map[string]string{"config.json": "original", "engine/.storage/core.config_entries": "entry", "private/secret.json": "placeholder", "mosquitto/passwords": "hash fixture", "deploy/compose.base.yml": "services: {}", "engine/__pycache__/bad.pyc": "ignore", "engine/home-assistant.log": "ignore", "outside": "untouched"} {
		sample(t, root, name, value)
	}
	sample(t, root, "lan-tls/identity.json", "host-only fixture")
	answer, err := m.Do(t.Context(), "create", nil)
	if err != nil {
		t.Fatal(err)
	}
	info := answer.(Info)
	if got, err := m.Do(t.Context(), "list", nil); err != nil || len(got.([]Info)) != 1 {
		t.Fatal("snapshot missing", err)
	}
	sample(t, root, "config.json", "current")
	sample(t, root, "lan-tls/identity.json", "renewed fixture")
	sample(t, root, "matter/new", "appeared later")
	if _, err = m.Do(t.Context(), "restore", map[string]any{"id": info.ID}); err == nil {
		t.Fatal("restored without consent")
	}
	failNext = true
	if _, err = m.Do(t.Context(), "restore", map[string]any{"id": info.ID, "yes": true}); err == nil {
		t.Fatal("missing restart failure")
	}
	wantFile(t, root, "config.json", "current")
	wantFile(t, root, "matter/new", "appeared later")
	if !slices.Equal(lifecycle, []string{"stop", "start", "stop", "start", "stop", "start"}) {
		t.Fatal(lifecycle)
	}
	m.PrepareRestore = func(staged string) error {
		wantFile(t, root, "config.json", "current")
		wantFile(t, staged, "config.json", "original")
		return errors.New("preparation failed")
	}
	if _, err = m.Do(t.Context(), "restore", map[string]any{"id": info.ID, "yes": true}); err == nil {
		t.Fatal("a rejected staged restore was committed")
	}
	wantFile(t, root, "config.json", "current")
	m.PrepareRestore = func(staged string) error {
		if _, err := os.Lstat(filepath.Join(staged, "lan-tls")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("snapshot included the host LAN signing identity")
		}
		sample(t, staged, "config.json", "adjusted before swap")
		return nil
	}
	if _, err = m.Do(t.Context(), "restore", map[string]any{"id": info.ID, "yes": true}); err != nil {
		t.Fatal(err)
	}
	wantFile(t, root, "config.json", "adjusted before swap")
	wantFile(t, root, "lan-tls/identity.json", "renewed fixture")
	wantFile(t, root, "private/secret.json", "placeholder")
	wantFile(t, root, "engine/.storage/core.config_entries", "entry")
	wantFile(t, root, "outside", "untouched")
	for _, name := range []string{"engine/__pycache__", "engine/home-assistant.log", "matter", transaction} {
		if _, err = os.Lstat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected restored path %s", name)
		}
	}
	// A corrupted local archive must never stop the active engine.
	path := filepath.Join(root, "backups", info.File)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString("invalid"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	n := len(lifecycle)
	if _, err = m.Do(t.Context(), "restore", map[string]any{"id": info.ID, "yes": true}); err == nil || len(lifecycle) != n {
		t.Fatal("invalid archive reached lifecycle")
	}
}

func TestRejectUnexpectedArchiveMembers(t *testing.T) {
	for _, h := range []tar.Header{
		{Name: "../unexpected", Typeflag: tar.TypeReg},
		{Name: "engine/file", Typeflag: tar.TypeSymlink, Linkname: "outside"},
		{Name: "backups", Typeflag: tar.TypeDir},
		{Name: "private", Typeflag: tar.TypeReg},
		{Name: "config.json:alternate", Typeflag: tar.TypeReg},
	} {
		t.Run(h.Name, func(t *testing.T) {
			var b bytes.Buffer
			gz := gzip.NewWriter(&b)
			tw := tar.NewWriter(gz)
			if err := tw.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}
			tw.Close()
			gz.Close()
			if err := extract(t.Context(), &b, t.TempDir()); err == nil {
				t.Fatal("unexpected entry accepted")
			}
		})
	}
}

func TestRecoverInterruptedReplacement(t *testing.T) {
	root := t.TempDir()
	txn := filepath.Join(root, transaction)
	sample(t, txn, "old/config.json", "before")
	sample(t, root, "config.json", "staged")
	sample(t, root, "matter/later", "staged")
	present := map[string]bool{}
	for _, name := range managed {
		present[name] = name == "config.json"
	}
	if err := writeJournal(txn, present); err != nil {
		t.Fatal(err)
	}
	if err := Recover(root); err != nil {
		t.Fatal(err)
	}
	wantFile(t, root, "config.json", "before")
	if _, err := os.Lstat(filepath.Join(root, "matter")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial new data retained")
	}
}
