package engine_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/service"
)

// Only the test binary linked as docker uses this fixture. Seed a running
// snapshot, then withhold the first post-up observation until released.
func TestMain(m *testing.M) {
	dir := os.Getenv("SEENZUS_GATEWAY_TEST_UP_DIR")
	if dir == "" || strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") != "docker" {
		os.Exit(m.Run())
	}
	args := os.Args[1:]
	if project := os.Getenv("SEENZUS_GATEWAY_TEST_RUNTIME_PROJECT"); project != "" {
		if slices.Equal(args, []string{"version", "--format", "{{.Server.Version}}"}) || slices.Equal(args, []string{"compose", "version"}) {
			return
		}
		marker := filepath.Join(dir, "engine-running")
		if args[0] == "ps" && slices.Contains(args, "label=com.docker.compose.project="+project) {
			fmt.Println("mosquitto|false|running")
			if _, err := os.Stat(marker); err == nil {
				fmt.Println("seenzus-gateway-engine|false|running")
			}
			return
		}
		if len(args) < 4 || !slices.Equal(args[:3], []string{"compose", "--project-name", project}) || os.Getenv("SEENZUS_GATEWAY_PORT") != "18124" || os.Getenv("SEENZUS_GATEWAY_MQTT_PORT") != "1884" {
			os.Exit(2)
		}
		if slices.Equal(args[len(args)-2:], []string{"stop", "seenzus-gateway-engine"}) {
			if os.Remove(marker) != nil {
				os.Exit(4)
			}
			return
		}
		if slices.Equal(args[len(args)-4:], []string{"up", "--detach", "--no-deps", "seenzus-gateway-engine"}) {
			if os.WriteFile(marker, nil, 0600) != nil {
				os.Exit(5)
			}
			return
		}
		for _, tail := range [][]string{{"restart", "--no-deps", "seenzus-gateway-engine"}, {"down", "--remove-orphans"}, {"ps", "--status", "running", "-q", "seenzus-gateway-engine"}} {
			if len(args) >= len(tail) && slices.Equal(args[len(args)-len(tail):], tail) {
				if tail[0] == "ps" {
					fmt.Println("fixture")
				}
				return
			}
		}
		os.Exit(3)
	}
	up := filepath.Join(dir, "up")
	switch args[0] {
	case "compose":
		if os.Getenv("UV_INDEX_URL") != "https://packages.example.invalid/simple" {
			os.Exit(1)
		}
		if !slices.Equal(args[len(args)-2:], []string{"up", "--detach"}) ||
			!slices.Contains(args, filepath.Join(dir, "compose.zigbee2mqtt.yml")) || os.WriteFile(up, nil, 0600) != nil {
			os.Exit(1)
		}
	case "ps":
		if _, err := os.Stat(up); os.IsNotExist(err) {
			fmt.Println("zigbee2mqtt")
			return
		}
		if os.WriteFile(filepath.Join(dir, "waiting"), nil, 0600) != nil {
			os.Exit(1)
		}
		for {
			if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if os.Getenv("SEENZUS_GATEWAY_TEST_UP_STATE") == "running" {
			fmt.Println("zigbee2mqtt")
		}
	default:
		os.Exit(1)
	}
}

func newUpClient(t *testing.T, dir string) *engine.Client {
	t.Helper()
	stub := filepath.Join(dir, "docker")
	if runtime.GOOS == "windows" {
		stub += ".exe"
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Link(exe, stub); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("SEENZUS_GATEWAY_TEST_UP_DIR", dir)
	t.Setenv("SEENZUS_GATEWAY_UV_INDEX_URL", "https://packages.example.invalid/simple")
	t.Setenv("UV_INDEX_URL", "https://pypi.org/simple")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	if bin, err := engine.DockerPath(); err != nil || !strings.EqualFold(bin, stub) {
		t.Skip("protected Docker selection ignores test PATH")
	}
	c := engine.New(dir, dir, 2, 3)
	if err := c.SaveServices(engine.ServiceStates{"zigbee2mqtt": {Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestUpSkipsLinkedDiscoveryDirectory(t *testing.T) {
	for _, name := range []string{"custom_components", "seenzus_loader"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := filepath.Join(dir, "engine")
			parent := cfg
			if name == "seenzus_loader" {
				parent = filepath.Join(cfg, "custom_components")
			}
			// Keep the link inside its parent so os.Root alone would permit it.
			target := filepath.Join(parent, "local")
			helper := target
			if name == "custom_components" {
				helper = filepath.Join(target, "seenzus_loader")
			}
			if err := os.MkdirAll(helper, 0700); err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS == "windows" {
				cmd := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", name, "local")
				cmd.Dir = parent
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("junction: %v %s", err, out)
				}
			} else if err := os.Symlink("local", filepath.Join(parent, name)); err != nil {
				t.Fatal(err)
			}
			linked, err := os.Stat(filepath.Join(parent, name))
			if err != nil {
				t.Fatal(err)
			}
			if actual, err := os.Stat(target); err != nil || !os.SameFile(linked, actual) {
				t.Fatal("wrong link target", err)
			}
			legacy, err := os.ReadFile("testdata/seenzus_loader_v034.txt")
			if err != nil {
				t.Fatal(err)
			}
			manifest, err := os.ReadFile("seenzus_loader/manifest.json")
			if err != nil {
				t.Fatal(err)
			}
			files := map[string][]byte{
				filepath.Join(cfg, "configuration.yaml"): []byte("api:\nseenzus_loader:\n"),
				filepath.Join(helper, "__init__.py"):     legacy,
				filepath.Join(helper, "manifest.json"):   manifest,
			}
			for path, body := range files {
				if err := os.WriteFile(path, body, 0600); err != nil {
					t.Fatal(err)
				}
			}
			c := newUpClient(t, dir)
			if err := c.Up(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, "up")); err != nil {
				t.Fatal("Compose up was not invoked", err)
			}
			if err := c.RefreshDiscovery(); err == nil {
				t.Fatal("activation accepted linked directory")
			}
			if entries, err := os.ReadDir(helper); err != nil || len(entries) != 2 {
				t.Fatal("unexpected files in linked helper", err)
			}
			for path, body := range files {
				if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) {
					t.Fatalf("changed %s: %v", path, err)
				}
			}
		})
	}
}

func TestUpInvalidatesCompanions(t *testing.T) {
	for _, state := range []string{"exited", "running"} {
		t.Run(state, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("SEENZUS_GATEWAY_TEST_UP_STATE", state)
			c := newUpClient(t, dir)
			if err := os.Mkdir(filepath.Join(dir, "engine"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "engine", "configuration.yaml"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			view := c.WatchCompanions(ctx)
			defer view.Close()
			list := func() map[string]any {
				t.Helper()
				data, err := service.Run(ctx, c, "list", nil)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range data.([]map[string]any) {
					if row["name"] == "zigbee2mqtt" {
						return row
					}
				}
				t.Fatal("missing companion")
				return nil
			}
			view.WaitFirst(ctx)
			if row := list(); row["running"] != true || row["running_unknown"] != nil {
				t.Fatalf("warm snapshot: %v", row)
			}
			if err := engine.Docker(c).Start(ctx); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(dir, "waiting")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("no post-up ps")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if row := list(); row["running"] != false || row["running_unknown"] != true {
				t.Fatalf("unconfirmed status: %v", row)
			}
			if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			for {
				row := list()
				if _, unknown := row["running_unknown"]; !unknown {
					if row["running"] != (state == "running") {
						t.Fatalf("confirmed status: %v", row)
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatal("ps did not settle")
				}
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
}

func TestDockerRuntimeLifecycle(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "docker")
	if runtime.GOOS == "windows" {
		stub += ".exe"
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Link(exe, stub); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	if bin, err := engine.DockerPath(); err != nil || !strings.EqualFold(bin, stub) {
		t.Skip("protected Docker selection ignores test PATH")
	}
	c := engine.New(dir, dir, 18124, 1884)
	t.Setenv("SEENZUS_GATEWAY_TEST_UP_DIR", dir)
	t.Setenv("SEENZUS_GATEWAY_TEST_RUNTIME_PROJECT", c.Project())
	rt := engine.Docker(c)
	if rt.Launch().EngineDir != filepath.Join(dir, "engine") || rt.Info().ContractVersion != 1 || !rt.Info().Managed || !rt.Info().Companions {
		t.Fatal("invalid runtime contract")
	}
	if e := rt.Preflight(t.Context()); e != nil {
		t.Fatal(e)
	}
	if running, e := rt.Running(t.Context()); !running || e != nil {
		t.Fatal("incorrect status", e)
	}
	if e := rt.Restart(t.Context()); e != nil {
		t.Fatal(e)
	}
	if e := rt.Stop(t.Context()); e != nil {
		t.Fatal(e)
	}
	prior, err := engine.CaptureRuntime(t.Context(), rt)
	if err != nil || prior.Running || !slices.Equal(prior.Services, []string{"mosquitto"}) {
		t.Fatal("stopped engine and companion", err)
	}
	if err = os.WriteFile(filepath.Join(dir, "engine-running"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	active, err := engine.CaptureRuntime(t.Context(), rt)
	if err != nil || !active.Running {
		t.Fatal("running engine", err)
	}
	if err = prior.RestoreRuntime(t.Context(), rt); err != nil {
		t.Fatal("stop trial without removing companion", err)
	}
	if err = active.RestoreRuntime(t.Context(), rt); err != nil {
		t.Fatal("restore running engine", err)
	}
	other := engine.New(t.TempDir(), dir, 18124, 1884)
	if err = prior.RestoreRuntime(t.Context(), engine.Docker(other)); err == nil {
		t.Fatal("cross-gateway rollback")
	}
	if e := engine.Docker(other).Restart(t.Context()); e == nil {
		t.Fatal("cross-gateway restart")
	}
}
