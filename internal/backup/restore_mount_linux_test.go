package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"golang.org/x/sys/unix"
)

// Each case runs in a separate disposable container. Mount an empty tmpfs at
// the system data root and a second empty tmpfs at the specified child.
func TestRestoreMountBoundary(t *testing.T) {
	const root = "/var/lib/seenzus-gateway"
	scenario := os.Getenv("SEENZUS_TEST_RESTORE_MOUNT")
	child := map[string]string{
		"before":    "engine/aux",
		"rollback":  "engine/aux",
		"finish":    transaction + "/old/engine/aux",
		"finished":  transaction + "-finished/old/engine/aux",
		"abandoned": transaction + "/new/engine/aux",
	}[scenario]
	if child == "" {
		t.Skip("requires dedicated nested mount fixture")
	}
	must := checkRestoreError(t)
	var outer, inner unix.Statfs_t
	must(unix.Statfs(root, &outer))
	must(unix.Statfs(filepath.Join(root, child), &inner))
	if os.Geteuid() != 0 || outer.Type != unix.TMPFS_MAGIC || inner.Type != unix.TMPFS_MAGIC || outer.Fsid == inner.Fsid || config.ExternalEngine(root) {
		t.Fatal("requires two distinct isolated tmpfs mounts")
	}
	// Refuse any contents except the empty mount hierarchy.
	expected := ""
	for p := filepath.Join(root, child); ; p = filepath.Dir(p) {
		entries, err := os.ReadDir(p)
		must(err)
		if expected == "" && len(entries) != 0 || expected != "" && (len(entries) != 1 || !entries[0].IsDir() || entries[0].Name() != expected) {
			t.Fatal("unexpected data in fixture")
		}
		if p == root {
			break
		}
		expected = filepath.Base(p)
	}
	txn := filepath.Join(root, transaction)
	const live = "engine/configuration.yaml"
	sample(t, root, ".seenzus-gateway-system-reviewed", "reviewed-system-import-v1\n")
	sample(t, root, live, "snapshot")
	var id string
	restoring, checked := false, false
	m := New(root, filepath.Join(root, "deploy"), func(context.Context) error { return nil }, func(context.Context) error {
		if restoring {
			// Runs before the deferred cleanup can hide a premature journal.
			for _, file := range []string{"plan.tmp", "plan", "committed"} {
				if _, err := os.Lstat(filepath.Join(txn, file)); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("journal created before mount rejection")
				}
			}
			checked = true
		}
		return nil
	})
	if scenario == "before" {
		info, err := m.create(t.Context())
		must(err)
		id = info.ID
	}
	sample(t, root, live, "current")
	sample(t, root, child+"/marker", "unchanged")
	before, err := os.Stat(filepath.Join(root, live))
	must(err)
	switch scenario {
	case "before":
		if config.ValidateSystemData(root) == nil {
			t.Fatal("startup accepted nested mount")
		}
		restoring = true
		_, err = m.restore(t.Context(), id, false)
		if !checked {
			t.Fatal("missing pre-cleanup observation")
		}
		if _, e := os.Lstat(txn); !errors.Is(e, os.ErrNotExist) {
			t.Fatal("transaction left behind")
		}
	case "rollback":
		sample(t, txn, "old/engine/configuration.yaml", "previous")
		present := make(map[string]bool)
		for _, name := range managed {
			present[name] = name == "engine"
		}
		must(writeJournal(txn, present))
		err = Recover(root)
		wantFile(t, txn, "old/engine/configuration.yaml", "previous")
	case "finish":
		must(writeRecord(txn, "committed", []byte("1")))
		err = finishTransaction(root)
		wantFile(t, txn, "committed", "1")
	case "finished", "abandoned":
		err = Recover(root)
	}
	if err == nil || !strings.Contains(err.Error(), "unexpected mount") {
		t.Fatalf("unexpected result: %v", err)
	}
	after, err := os.Stat(filepath.Join(root, live))
	must(err)
	if !os.SameFile(before, after) {
		t.Fatal("live inode changed")
	}
	wantFile(t, root, live, "current")
	wantFile(t, root, child+"/marker", "unchanged")
	t.Log(scenario, "mount rejected, live inode and child marker preserved")
}
