package installer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gofrs/flock"
)

func TestPurgeDaemonLockAndOwner(t *testing.T) {
	p := sandbox(t)
	if err := os.Mkdir(p.data, 0700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, p.stamp(), digest([]byte(p.data+"\n"+p.binary)))
	sentinel := filepath.Join(p.data, "sentinel")
	writeFixture(t, sentinel, "owner")
	lock := flock.New(filepath.Join(p.data, ".daemon.lock"))
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	if err := p.purge(); err == nil {
		t.Fatal("purged running gateway")
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	if readFixture(t, sentinel) != "owner" {
		t.Fatal("lost gateway state")
	}
	writeFixture(t, p.stamp(), "changed")
	if err := p.purge(); err == nil {
		t.Fatal("purged changed directory")
	}
	if readFixture(t, sentinel) != "owner" {
		t.Fatal("lost user data")
	}
	writeFixture(t, p.stamp(), digest([]byte(p.data+"\n"+p.binary)))
	if err := p.purge(); err != nil {
		t.Fatal(err)
	}
	absent(t, p.data)
}

func TestPurgeRejectsReplacementsAfterInventory(t *testing.T) {
	for _, kind := range []string{"file", "directory", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			tree := filepath.Join(base, "isolated")
			nested := filepath.Join(tree, "nested")
			sibling := filepath.Join(base, "sibling")
			for _, dir := range []string{nested, sibling} {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, filepath.Join(dir, "same"), "sentinel")
			}
			root, err := os.OpenRoot(tree)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			mount, err := mountID(root, ".")
			if err != nil {
				t.Fatal(err)
			}
			items, err := inventory(root, mount)
			if err != nil || len(items) != 1 {
				t.Fatal(err)
			}
			victim := filepath.Join(nested, "same")
			if kind == "file" {
				if err := os.Rename(victim, victim+".original"); err != nil {
					t.Fatal(err)
				}
				writeFixture(t, victim, "sentinel")
			} else {
				if err := os.Rename(nested, nested+".original"); err != nil {
					t.Fatal(err)
				}
				if kind == "directory" {
					if err := os.Rename(sibling, nested); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Symlink(filepath.Join("..", "sibling"), nested); err != nil {
						t.Skip("no symlink privilege")
					}
					victim = filepath.Join(sibling, "same")
				}
			}
			if err := items[0].remove(root, mount); err == nil || readFixture(t, victim) != "sentinel" {
				t.Fatal("removed a substituted entry")
			}
		})
	}
}
