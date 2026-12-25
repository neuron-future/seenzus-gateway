package deploy

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestPreviousReleaseFullTemplate(t *testing.T) {
	dir := t.TempDir()
	if err := Materialize(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "compose.full.yml")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	previous := bytes.Replace(bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")), []byte("seenzus-gateway:0.3.4"), []byte("seenzus-gateway:0.3.2"), 1)
	previous = bytes.ReplaceAll(previous, []byte("2026.12.2"), []byte("2026.12.1"))
	if err := os.WriteFile(path, previous, 0600); err != nil {
		t.Fatal(err)
	}
	if LegacyFull(dir) {
		t.Fatal("signed release must not use legacy rollback handling")
	}
	for _, machine := range []bool{false, true} {
		if err := CheckReleaseTemplates(dir, machine); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, append(previous, '#'), 0600); err != nil {
		t.Fatal(err)
	}
	if CheckReleaseTemplates(dir, false) == nil {
		t.Fatal("modified previous release accepted")
	}
}

func TestBaselineMachinePair(t *testing.T) {
	for _, eol := range []string{"\n", "\r\n"} {
		dir := t.TempDir()
		for _, name := range []string{"compose.machine.yml", "engine_guard.py"} {
			data, err := templates.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			data = bytes.ReplaceAll(data, []byte("2026.12.2"), []byte("2026.12.1"))
			data = bytes.ReplaceAll(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")), []byte("\n"), []byte(eol))
			if err = os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if CheckReleaseTemplates(dir, true) != nil || VerifyMachine(dir) != nil || Materialize(dir) != nil || CheckReleaseTemplates(dir, true) != nil || VerifyMachine(dir) != nil {
			t.Fatal("stock machine pair rejected")
		}
		for _, name := range []string{"compose.machine.yml", "engine_guard.py", "compose.pinned.yml"} {
			path := filepath.Join(dir, name)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if os.WriteFile(path, append(raw, ' '), 0600) != nil || CheckReleaseTemplates(dir, true) == nil || VerifyMachine(dir) == nil {
				t.Fatal("modified template accepted", name)
			}
			if err = os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
