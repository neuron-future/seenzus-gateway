package mountguard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestRemoveDoesNotFollowLinks(t *testing.T) {
	base := t.TempDir()
	other := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "old"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(base, "old", "link")); err != nil {
		t.Fatal(err)
	}
	if err := Remove(base, "old"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(base, "old")); !os.IsNotExist(err) {
		t.Fatal("ordinary cleanup incomplete")
	}
}

// Run with tmpfs mounts at /fixture and /fixture/standby/aux. Rename the
// parent of a real mount between the two passes without mount privileges.
func TestMountAfterPreflight(t *testing.T) {
	if os.Getenv("SEENZUS_TEST_LATE_MOUNT") != "1" {
		t.Skip("requires disposable nested tmpfs")
	}
	const base = "/fixture"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var outer, inner unix.Statfs_t
	must(unix.Statfs(base, &outer))
	must(unix.Statfs(base+"/standby/aux", &inner))
	if outer.Type != unix.TMPFS_MAGIC || inner.Type != unix.TMPFS_MAGIC || outer.Fsid == inner.Fsid {
		t.Fatal("expected two tmpfs mounts")
	}
	for dir, expected := range map[string]string{base: "standby", base + "/standby": "aux", base + "/standby/aux": ""} {
		items, err := os.ReadDir(dir)
		must(err)
		if expected == "" && len(items) != 0 || expected != "" && (len(items) != 1 || items[0].Name() != expected || !items[0].IsDir()) {
			t.Fatal("unexpected fixture contents")
		}
	}
	must(os.Mkdir(base+"/old", 0700))
	must(os.WriteFile(base+"/standby/aux/marker", []byte("keep"), 0600))
	dir, err := os.Open(base)
	must(err)
	defer dir.Close()
	fd := int(dir.Fd())
	root, err := Stat(fd, "")
	must(err)
	must(visit(fd, "old", root.Mnt_id, false))
	must(os.Rename(base+"/standby", base+"/old/engine"))
	if err = visit(fd, "old", root.Mnt_id, true); err == nil || !strings.Contains(err.Error(), "unexpected mount") {
		t.Fatalf("late mount was not rejected: %v", err)
	}
	data, err := os.ReadFile(base + "/old/engine/aux/marker")
	must(err)
	if string(data) != "keep" {
		t.Fatal("mounted data changed")
	}
}
