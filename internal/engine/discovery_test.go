package engine

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestProvisionDiscovery(t *testing.T) {
	root := t.TempDir()
	dir, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	for range 2 {
		if err := prepareDiscovery(dir); err != nil {
			t.Fatal(err)
		}
	}
	module := filepath.Join(root, "custom_components", "seenzus_loader", "__init__.py")
	if err := os.WriteFile(module, []byte("# operator-owned"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := prepareDiscovery(dir); err == nil {
		t.Fatal("accepted conflicting helper")
	}
	if b, err := os.ReadFile(module); err != nil || string(b) != "# operator-owned" {
		t.Fatal("overwrote local module")
	}
}

func TestPrepareEngineConfig(t *testing.T) {
	root := t.TempDir()
	template := func() (string, error) { return "api:", nil }
	if err := prepareEngineConfig(root, template); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(root, "engine")
	if data, err := os.ReadFile(filepath.Join(cfg, "configuration.yaml")); err != nil || string(data) != "api:\nhistory:\nseenzus_loader:\n" {
		t.Fatal("missing generated configuration", err)
	}
	if _, err := os.Stat(filepath.Join(cfg, "custom_components", "seenzus_loader", "__init__.py")); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareEngineRejectsLinkedDirectory(t *testing.T) {
	for _, name := range []string{"engine", "custom_components", "seenzus_loader"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			target := filepath.Join(root, "unrelated")
			if err := os.Mkdir(target, 0700); err != nil {
				t.Fatal(err)
			}
			parent := root
			for _, part := range []string{"engine", "custom_components", "seenzus_loader"} {
				if part == name {
					break
				}
				parent = filepath.Join(parent, part)
				if err := os.Mkdir(parent, 0700); err != nil {
					t.Fatal(err)
				}
			}
			rel, err := filepath.Rel(parent, target)
			if err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS == "windows" {
				// Junctions work without the Windows symlink privilege.
				cmd := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", name, rel)
				cmd.Dir = parent
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("junction: %v %s", err, out)
				}
			} else if err := os.Symlink(rel, filepath.Join(parent, name)); err != nil {
				t.Fatal(err)
			}
			err = prepareEngineConfig(root, func() (string, error) {
				if name == "engine" {
					t.Fatal("accessed linked engine before validation")
				}
				return "api:", nil
			})
			if err == nil {
				t.Fatal("accepted linked directory")
			}
			if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
				t.Fatal("wrote into link target", err)
			}
			if _, err := os.Lstat(filepath.Join(root, "engine", "configuration.yaml")); !os.IsNotExist(err) {
				t.Fatal("published configuration", err)
			}
		})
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
