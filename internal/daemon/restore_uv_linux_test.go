package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"syscall"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/backup"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestRestoreUVLock(t *testing.T) {
	for _, scenario := range []string{"running", "stopped", "foreign", "foreign-legacy", "wrong-owner", "unsafe-parent", "nonempty", "wrong-mode"} {
		t.Run(scenario, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			base := t.TempDir()
			running := scenario != "stopped"
			must(config.Init(base, config.Settings{Listen: "127.0.0.1:1", EnginePort: 2, BrokerPort: 3, Desired: running, Update: config.DefaultUpdate()}))
			lock := filepath.Join(base, config.LegacyUVLock)
			version := filepath.Dir(lock)
			deps := filepath.Dir(version)
			cache := filepath.Join(version, "package.py")
			must(os.MkdirAll(version, 0700))
			must(os.WriteFile(cache, []byte("fixture"), 0600))
			must(os.WriteFile(lock, nil, 0600))
			must(os.Chmod(lock, 0666))
			switch scenario {
			case "foreign", "foreign-legacy", "wrong-owner":
				if os.Geteuid() != 0 {
					t.Skip("requires ownership fixtures")
				}
				must(os.Chown(lock, 1000, 1000))
				if scenario != "wrong-owner" {
					for _, path := range []string{filepath.Dir(deps), deps, version, cache} {
						must(os.Chown(path, 1000, 1000))
					}
				}
				if scenario == "foreign" {
					must(os.Chmod(lock, 0600))
				}
			case "unsafe-parent":
				must(os.Chmod(version, 0770))
			case "nonempty":
				must(os.WriteFile(lock, []byte("bad"), 0600))
			case "wrong-mode":
				must(os.Chmod(lock, 0644))
			}
			check := func(root string) {
				t.Helper()
				for _, name := range []string{lock, version, deps, cache} {
					rel, err := filepath.Rel(base, name)
					must(err)
					st, err := os.Lstat(filepath.Join(root, rel))
					must(err)
					s := st.Sys().(*syscall.Stat_t)
					if int(s.Uid) != os.Geteuid() || int(s.Gid) != os.Getegid() ||
						(name == lock && (st.Mode() != 0600 || st.Size() != 0 || s.Nlink != 1)) {
						t.Fatalf("unexpected restored metadata for %s: %v", name, st)
					}
				}
			}
			up := func() {
				check(base)
				// Opt in only on a dedicated local Docker builder. Exercise the
				// real entrypoint against the swapped bind mount, without the network.
				if image := os.Getenv("SEENZUS_TEST_RESTORE_ENGINE"); image != "" {
					if !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(image) {
						t.Fatal("expected local image ID")
					}
					cmd := exec.CommandContext(t.Context(), "docker", "run", "--rm", "--pull=never",
						"--network=none", "--read-only", "--tmpfs", "/tmp",
						"--user", fmt.Sprintf("%d:%d", os.Geteuid(), os.Getegid()),
						"--mount", "type=bind,src="+filepath.Join(base, "engine")+",dst=/config",
						image, "true")
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("restored engine entrypoint: %v: %s", err, out)
					}
					check(base)
				}
			}
			var restoring, prepared, started bool
			m := backup.New(base, filepath.Join(base, "deploy"), func(context.Context) error { return nil },
				func(context.Context) error {
					if !restoring {
						return nil
					}
					plan, err := loadRuntime(base)
					must(err)
					names, err := plan.selected(base)
					must(err)
					if len(names) != 0 {
						if len(names) != 1 || names[0] != "seenzus-gateway-engine" {
							t.Fatal(names)
						}
						up()
						started = true
					}
					return nil
				})
			answer, err := m.Do(t.Context(), "create", nil)
			must(err)
			must(os.WriteFile(lock, []byte("live"), 0600))
			restoring = true
			m.PrepareRestore = func(stage string) error {
				prepared = true
				check(stage)
				names, err := restoreTarget(stage)
				must(err)
				return writeRuntime(base, runtimePlan{RollbackServices: []string{}, TargetServices: names})
			}
			_, err = m.Do(t.Context(), "restore", map[string]any{"id": answer.(backup.Info).ID, "yes": true})
			if scenario != "running" && scenario != "stopped" && scenario != "foreign" {
				data, readErr := os.ReadFile(lock)
				must(readErr)
				if err == nil || prepared || string(data) != "live" {
					t.Fatal("unsafe snapshot advanced to restore")
				}
				return
			}
			must(err)
			if !prepared || started != running {
				t.Fatal("wrong restore lifecycle")
			}
			// A later up sees the committed data without daemon revalidation.
			if !running {
				up()
			}
		})
	}
}
