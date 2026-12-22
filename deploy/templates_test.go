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
	previous := bytes.Replace(bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")), []byte("seenzus-gateway:0.3.3"), []byte("seenzus-gateway:0.3.2"), 1)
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
