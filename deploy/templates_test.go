package deploy

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"testing/fstest"
)

func officialFull034(t *testing.T) []byte {
	t.Helper()
	b, err := templates.ReadFile("compose.full.yml")
	if err != nil {
		t.Fatal(err)
	}
	// Reproduce the released LF bytes even after the control image version changes.
	b = bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	b = regexp.MustCompile(`seenzus-gateway:[0-9.]+`).ReplaceAllLiteral(b, []byte("seenzus-gateway:0.3.4"))
	if fmt.Sprintf("%x", sha256.Sum256(b)) != "e76ce90982b5e2d2091d775710b3636a9a0f8dec2f3229fdf7cdb4fc83b73100" {
		t.Fatal("fixture differs from the official 0.3.4 template")
	}
	return b
}

func TestUpgradeFullTemplate034(t *testing.T) {
	original := officialFull034(t)
	// Simulate a later release even when this binary still embeds 0.3.4.
	next := bytes.Replace(original, []byte("seenzus-gateway:0.3.4"), []byte("seenzus-gateway:next"), 1)
	source := fstest.MapFS{fullName: {Data: next}}
	for _, machine := range []bool{false, true} {
		t.Run(fmt.Sprintf("machine=%v", machine), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, fullName)
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
			if LegacyFull(dir) {
				t.Fatal("0.3.4 must not use legacy rollback handling")
			}
			if err := checkReleaseTemplates(dir, machine, source); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
				t.Fatal("preview changed the installed template", err)
			}
			// A failed package start must leave the old validator's exact input.
			if err := materialize(dir, source, false); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
				t.Fatal("package startup replaced the rollback template", err)
			}
			if err := materialize(dir, source, true); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, next) {
				t.Fatal("official template not refreshed", err)
			}
			if err := checkReleaseTemplates(dir, machine, source); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := materialize(dir, source, true); err != nil {
				t.Fatal(err)
			}
			if after, err := os.Stat(path); err != nil || !os.SameFile(before, after) {
				t.Fatal("current template rewritten", err)
			}
		})
	}
}

func TestRefuseModifiedFullTemplate(t *testing.T) {
	for _, kind := range []string{"one-byte", "symlink", "dangling"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "compose.full.yml")
			original := officialFull034(t)
			target := filepath.Join(dir, "other.yml")
			if kind == "one-byte" {
				original[0] ^= 1
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				if kind == "symlink" {
					if err := os.WriteFile(target, original, 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(target, path); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			}
			const want = "modified machine deployment template"
			if err := PrepareStartup(dir); err == nil || err.Error() != want {
				t.Errorf("package startup: %v", err)
			}
			for _, machine := range []bool{false, true} {
				if err := CheckReleaseTemplates(dir, machine); err == nil || err.Error() != want {
					t.Errorf("machine=%v preview: %v", machine, err)
				}
			}
			if err := Materialize(dir); err == nil || err.Error() != want {
				t.Errorf("materialize: %v", err)
			}
			if kind != "one-byte" {
				if got, err := os.Readlink(path); err != nil || got != target {
					t.Fatal("replaced symlink", err)
				}
			}
			if kind != "dangling" {
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
					t.Fatal("changed untrusted file", err)
				}
			}
		})
	}
}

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
	previous := bytes.Replace(bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")), []byte("seenzus-gateway:0.4.0"), []byte("seenzus-gateway:0.3.2"), 1)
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
