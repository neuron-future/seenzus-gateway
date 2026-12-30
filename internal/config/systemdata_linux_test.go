package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLANControlIsolation(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-only ownership fixtures")
	}
	for _, scenario := range []string{"link", "owner", "permissions"} {
		t.Run(scenario, func(t *testing.T) {
			root := t.TempDir()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(os.Chmod(root, 0700))
			must(os.WriteFile(filepath.Join(root, ".seenzus-gateway-system-reviewed"), []byte("reviewed-system-import-v1\n"), 0600))
			dir := filepath.Join(root, lanIdentityDir)
			switch scenario {
			case "link":
				must(os.Symlink(t.TempDir(), dir))
			case "owner":
				must(os.Mkdir(dir, 0700))
				must(os.Chown(dir, 1000, 0))
			case "permissions":
				must(os.Mkdir(dir, 0700))
				must(os.Chmod(dir, 0777))
			}
			control := restoreView{controlOnly: true}
			must(control.validate(root, filepath.WalkDir))
			if validateSystemTree(root) == nil {
				t.Fatal("full validation accepted unsafe storage")
			}
			if _, err := ReadLANIdentity(root, &struct{}{}); err == nil {
				t.Fatal("automatic TLS admitted unsafe storage")
			}
			must(os.Symlink(t.TempDir(), filepath.Join(root, "private")))
			if control.validate(root, filepath.WalkDir) == nil {
				t.Fatal("skipped sibling validation")
			}
		})
	}
}

func TestLegacyUVLock(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-only ownership fixtures")
	}
	for _, scenario := range []string{"legacy", "busy", "uid", "gid", "parent", "writable-parent", "data",
		"hardlink", "symlink", "parent-link", "directory", "fifo", "other-mode", "other-version", "elsewhere"} {
		t.Run(scenario, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			root := t.TempDir()
			must(os.Chmod(root, 0700))
			must(os.WriteFile(filepath.Join(root, ".seenzus-gateway-system-reviewed"), []byte("reviewed-system-import-v1\n"), 0600))
			path := filepath.Join(root, LegacyUVLock)
			if scenario == "other-version" {
				path = filepath.Join(root, "engine/deps/ha-2026.12.3-py314/.lock")
			}
			if scenario == "elsewhere" {
				path = filepath.Join(root, "engine/.lock")
			}
			dir := filepath.Dir(path)
			must(os.MkdirAll(dir, 0700))
			outside := filepath.Join(t.TempDir(), "target")
			switch scenario {
			case "directory":
				must(os.Mkdir(path, 0700))
			case "fifo":
				must(unix.Mkfifo(path, 0600))
			case "symlink":
				must(os.Symlink(outside, path))
				path = outside
				must(os.WriteFile(path, nil, 0600))
			default:
				must(os.WriteFile(path, nil, 0600))
			}
			must(os.Chmod(path, 0666))
			switch scenario {
			case "parent-link":
				must(os.Rename(dir, outside))
				must(os.Symlink(outside, dir))
			case "busy":
				f, err := os.Open(path)
				must(err)
				defer f.Close()
				must(unix.Flock(int(f.Fd()), unix.LOCK_EX))
			case "uid":
				must(os.Chown(path, 1000, 0))
			case "gid":
				must(os.Chown(path, 0, 1000))
			case "parent":
				must(os.Chown(dir, 1000, 0))
			case "writable-parent":
				must(os.Chmod(dir, 0770))
			case "data":
				must(os.WriteFile(path, []byte("unexpected"), 0600))
			case "hardlink":
				must(os.Link(path, outside))
			case "other-mode":
				must(os.Chmod(path, 0602))
			}
			before, err := os.Lstat(path)
			must(err)
			err = validateSystemTree(root)
			want := before.Mode()
			if scenario == "legacy" {
				must(err)
				must(validateSystemTree(root))
				want = 0600
			} else if err == nil {
				t.Fatal("admitted unsafe lock")
			}
			after, err := os.Lstat(path)
			must(err)
			if !os.SameFile(before, after) || after.Mode() != want {
				t.Fatal("unexpected lock mutation", after)
			}
		})
	}
}

type renamedEntry struct {
	fs.DirEntry
	info fs.FileInfo
}

func (d renamedEntry) Info() (fs.FileInfo, error) { return d.info, nil }

func TestSystemRuntimeRenameRetry(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-only ownership fixtures")
	}
	for _, tc := range []struct {
		dir, stage string
		scans      int
		ok         bool
	}{
		{"mosquitto", "info", 2, true}, {"engine", "statx", 2, true}, {"engine", "continuous", 3, false},
		{"mosquitto", "replacement-link", 2, false}, {"engine", "permission", 1, false},
		{"deploy", "info", 1, false}, {"private", "statx", 1, false}, {"engine-other", "info", 1, false},
	} {
		t.Run(tc.dir+"/"+tc.stage, func(t *testing.T) {
			root := t.TempDir()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(os.Chmod(root, 0700))
			must(os.WriteFile(filepath.Join(root, ".seenzus-gateway-system-reviewed"), []byte("reviewed-system-import-v1\n"), 0600))
			dir := filepath.Join(root, tc.dir)
			must(os.Mkdir(dir, 0700))
			tmp := filepath.Join(dir, ".passwords.tmp")
			dst := filepath.Join(dir, "passwords")
			must(os.WriteFile(tmp, []byte("fixture"), 0600))
			scans := 0
			err := validateSystemTreeWith(root, func(root string, visit fs.WalkDirFunc) error {
				scans++
				return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
					if path == tmp && err == nil {
						if tc.stage == "permission" {
							return visit(path, d, fs.ErrPermission)
						}
						if tc.stage == "continuous" {
							return visit(path, d, fs.ErrNotExist)
						}
						if tc.stage == "statx" {
							info, e := d.Info()
							must(e)
							d = renamedEntry{d, info}
						}
						must(os.Rename(tmp, dst))
						if tc.stage == "replacement-link" {
							must(os.Symlink(dst, filepath.Join(dir, "link")))
						}
					}
					return visit(path, d, err)
				})
			})
			if (err == nil) != tc.ok || scans != tc.scans {
				t.Fatalf("scans=%d err=%v", scans, err)
			}
			if tc.stage == "continuous" && !errors.Is(err, errRuntimeMoved) {
				t.Fatal(err)
			}
		})
	}
}

func TestSystemDataAdmission(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if validateSystemTree(root) == nil {
			t.Fatal("accepted non-root data")
		}
		return
	}
	deploy := filepath.Join(root, "deploy")
	if err := os.Mkdir(deploy, 0700); err != nil {
		t.Fatal(err)
	}
	if validateSystemTree(root) == nil {
		t.Fatal("accepted unmanaged templates")
	}
	if err := os.WriteFile(filepath.Join(root, ".seenzus-gateway-system-reviewed"), []byte("reviewed-system-import-v1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateSystemTree(root); err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(deploy, "compose.base.yml")
	if err := os.WriteFile(unit, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unit, 0666); err != nil {
		t.Fatal(err)
	}
	if validateSystemTree(root) == nil {
		t.Fatal("accepted writable template")
	}
	if err := os.Chmod(unit, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(unit, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if validateSystemTree(root) == nil {
		t.Fatal("accepted link")
	}
}

func TestSystemRuntimeBoundaries(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-only ownership fixtures")
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".seenzus-gateway-system-reviewed"), []byte("reviewed-system-import-v1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mosquitto/passwords", "engine/.storage/auth", "engine-other/auth", "deploy/engine/file", "private/daemon.json", "config.json", ".seenzus-gateway-installed-data"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(path)
			if err := os.Chown(path, 1883, 1883); err != nil {
				t.Fatal(err)
			}
			runtime := name == "mosquitto/passwords" || name == "engine/.storage/auth"
			if err := validateSystemTree(root); (err == nil) != runtime {
				t.Fatal("unexpected ownership admission", err)
			}
			if !runtime {
				return
			}
			if err := os.Chmod(path, 0602); err != nil {
				t.Fatal(err)
			}
			if validateSystemTree(root) == nil {
				t.Fatal("world-writable")
			}
			if err := os.Chmod(path, 0600); err != nil {
				t.Fatal(err)
			}
			for _, link := range []func(string, string) error{os.Link, os.Symlink} {
				if err := link(path, path+"-link"); err != nil {
					t.Fatal(err)
				}
				if validateSystemTree(root) == nil {
					t.Fatal("linked runtime data")
				}
				if err := os.Remove(path + "-link"); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
