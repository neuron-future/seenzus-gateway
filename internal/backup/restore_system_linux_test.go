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

// Run only in a disposable root container with an empty 0700 tmpfs at the
// canonical system path. Exercise the actual system gate and restore journal.
func TestSystemRestoreAdmission(t *testing.T) {
	if os.Getenv("SEENZUS_TEST_SYSTEM_RESTORE_TMPFS") != "1" {
		t.Skip("requires isolated system data tmpfs")
	}
	const root = "/var/lib/seenzus-gateway"
	must := checkRestoreError(t)
	var fs unix.Statfs_t
	must(unix.Statfs(root, &fs))
	entries, err := os.ReadDir(root)
	must(err)
	if fs.Type != unix.TMPFS_MAGIC || len(entries) != 0 || os.Geteuid() != 0 || config.ExternalEngine(root) {
		t.Fatal("expected an empty isolated root-run system data tmpfs")
	}
	sample(t, root, ".seenzus-gateway-system-reviewed", "reviewed-system-import-v1\n")
	sample(t, root, "runtime/retained", "original")
	retained := filepath.Join(root, "runtime/retained")
	const name = "engine/configuration.yaml"
	file := filepath.Join(root, name)
	lock := filepath.Join(root, config.LegacyUVLock)
	cache := filepath.Dir(lock)
	deps := filepath.Dir(cache)
	engine := filepath.Dir(deps)
	noop := func(context.Context) error { return nil }
	for _, scenario := range []string{"windows-unsafe", "windows-cache", "retained", "prepared", "setgid", "legacy"} {
		if !t.Run(scenario, func(t *testing.T) {
			must := checkRestoreError(t)
			m := New(root, filepath.Join(root, "deploy"), noop, noop)
			sample(t, root, name, "snapshot")
			sample(t, root, config.LegacyUVLock, "")
			// Each fixture starts with protected parents, including after the
			// successful group-writable mount case.
			for _, dir := range []string{engine, deps, cache} {
				must(os.Chmod(dir, 0700))
			}
			windows := strings.HasPrefix(scenario, "windows")
			if windows {
				for _, dir := range []string{engine, deps, cache} {
					must(os.Chmod(dir, 0777))
				}
			}
			if windows || scenario == "legacy" {
				must(os.Chmod(lock, 0666))
			}
			if scenario == "windows-unsafe" {
				must(os.Chmod(file, 0666))
			}
			if scenario == "setgid" {
				must(os.Chmod(engine, os.ModeSetgid|0770))
			}
			info, err := m.create(t.Context())
			must(err)
			for _, dir := range []string{engine, deps, cache} {
				must(os.Chmod(dir, 0700))
			}
			must(os.Chmod(lock, 0600))
			must(os.Chmod(file, 0600))
			sample(t, root, name, "live")
			before, err := os.Stat(file)
			must(err)
			must(config.ValidateSystemData(root))
			switch scenario {
			case "retained":
				must(os.Chmod(retained, 0666))
			case "prepared":
				m.PrepareRestore = func(stage string) error {
					return os.Chmod(filepath.Join(stage, name), 0666)
				}
			}
			_, err = m.restore(t.Context(), info.ID, false)
			switch scenario {
			case "windows-unsafe", "retained", "prepared":
				bad := name
				if scenario == "retained" {
					bad = "runtime/retained"
				}
				if err == nil || !strings.Contains(err.Error(), bad) {
					t.Fatalf("expected rejection of %s: %v", bad, err)
				}
				after, e := os.Stat(file)
				must(e)
				if !os.SameFile(before, after) {
					t.Fatal("rejected restore replaced live data")
				}
				wantFile(t, root, name, "live")
				must(os.Chmod(retained, 0600))
			default:
				must(err)
				wantFile(t, root, name, "snapshot")
				if windows {
					if _, e := os.Lstat(cache); !errors.Is(e, os.ErrNotExist) {
						t.Fatal("Windows cache survived")
					}
				} else {
					st, e := os.Lstat(lock)
					must(e)
					if st.Mode() != 0600 {
						t.Fatal("unexpected lock mode")
					}
				}
			}
			wantFile(t, root, "runtime/retained", "original")
			if _, e := os.Lstat(filepath.Join(root, transaction)); !errors.Is(e, os.ErrNotExist) {
				t.Fatal("restore transaction left behind")
			}
			must(config.ValidateSystemData(root))
		}) {
			return
		}
	}
}

func checkRestoreError(t *testing.T) func(error) {
	return func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
}
