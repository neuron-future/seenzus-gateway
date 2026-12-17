package engine

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProvisionDiscovery(t *testing.T) {
	root := t.TempDir()
	for range 2 {
		if err := prepareDiscovery(root); err != nil {
			t.Fatal(err)
		}
	}
	module := filepath.Join(root, "custom_components", "seenzus_loader", "__init__.py")
	if err := os.WriteFile(module, []byte("# operator-owned"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := prepareDiscovery(root); err == nil {
		t.Fatal("accepted conflicting helper")
	}
	if b, err := os.ReadFile(module); err != nil || string(b) != "# operator-owned" {
		t.Fatal("overwrote local module")
	}
}

func TestKeepExistingEngineConfiguration(t *testing.T) {
	root := t.TempDir()
	cfg := filepath.Join(root, "engine")
	if err := os.Mkdir(cfg, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg, "configuration.yaml")
	if err := os.WriteFile(path, []byte("# existing"), 0600); err != nil {
		t.Fatal(err)
	}
	c := New(root, root, 2, 3)
	if err := c.prepareTemplate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "# existing" {
		t.Fatal("changed operator configuration")
	}
	if _, err := os.Stat(filepath.Join(cfg, "custom_components")); !os.IsNotExist(err) {
		t.Fatal("unexpected helper installation")
	}
}
