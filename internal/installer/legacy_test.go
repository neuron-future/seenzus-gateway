package installer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func fixtureEndpoint() string {
	if runtime.GOOS == "windows" {
		return "npipe:////./pipe/dockerDesktopLinuxEngine"
	}
	return "unix:///tmp/fixture.sock"
}

// Link only the test executable as Docker, with no access to a daemon.
func init() {
	pin := os.Getenv("GATEWAY_FIXTURE_PIN")
	if pin == "" || strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") != "docker" {
		return
	}
	args := os.Args[1:]
	old := "sha256:" + strings.Repeat("b", 64)
	marker := os.Getenv("GATEWAY_PULL_MARKER")
	_, statErr := os.Stat(marker)
	firstBoot := os.Getenv("GATEWAY_FIXTURE_BOOT")
	other := os.Getenv("DOCKER_HOST") != fixtureEndpoint()
	if marker != "" && args[0] == "context" && args[1] == "inspect" {
		if os.Getenv("GATEWAY_PULL_RESULT") == "remote" {
			fmt.Println("ssh://other")
		} else if firstBoot == "switched" {
			fmt.Println(fixtureEndpoint() + "-other")
		} else {
			fmt.Println(fixtureEndpoint())
		}
		os.Exit(0)
	}
	if os.Getenv("GATEWAY_PULL_RESULT") == "switch" {
		// Change the selected context just after the final pre-pull info.
		checks, _ := os.ReadFile(marker + ".health")
		if os.Getenv("DOCKER_CONTEXT") != "" || os.Getenv("DOCKER_HOST") != fixtureEndpoint() || os.Getenv("DOCKER_TLS_VERIFY") != "" {
			if len(checks) >= 3 {
				if args[0] == "pull" {
					_ = os.WriteFile(marker+".other", []byte("pull"), 0600)
				}
				os.Exit(8)
			}
			_ = os.WriteFile(marker+".unbound", []byte(args[0]), 0600)
		}
		if args[0] == "info" && os.WriteFile(marker+".health", append(checks, 'x'), 0600) != nil {
			os.Exit(9)
		}
	}
	switch {
	case args[0] == "pull" && marker != "":
		if statErr == nil || os.WriteFile(marker, []byte(strings.Join(args, " ")), 0600) != nil {
			os.Exit(9)
		}
		if os.Getenv("GATEWAY_PULL_RESULT") == "failure" {
			fmt.Fprintln(os.Stderr, "PRIVATE")
			os.Exit(1)
		}
	case args[0] == "info" && marker != "":
		if firstBoot == "replaced" || firstBoot == "switched" && other {
			fmt.Println("aaaaaaaa-2222-3333-4444-555555555555 linux/" + runtime.GOARCH)
			os.Exit(0)
		}
		fmt.Println("11111111-2222-3333-4444-555555555555 linux/" + runtime.GOARCH)
	case args[0] == "image" && args[1] == "ls":
		if args[len(args)-1] == "seenzus-gateway-engine:2026.12.1" {
			fmt.Println(old)
		}
	case args[0] == "image" && args[1] == "inspect" && args[len(args)-1] == old && pin == old:
		fmt.Println(old, "linux/"+runtime.GOARCH)
	case args[0] == "image" && args[1] == "inspect":
		info := map[string]any{"Os": "linux", "Architecture": runtime.GOARCH, "Id": "official", "RepoDigests": []string{pin}}
		switch args[len(args)-1] {
		case "seenzus-gateway-engine:2026.12.1":
			info["Id"] = old
			info["RepoDigests"] = []string{}
			info["Config"] = map[string]any{"Entrypoint": []string{"/bin/sh", "/usr/local/bin/seenzus-gateway-engine-entry"}, "Labels": map[string]string{"org.opencontainers.image.documentation": "https://github.com/neuron-future/seenzus-gateway-ota/releases"}}
		case os.Getenv("GATEWAY_CURRENT_PIN"):
			info["Id"] = "sha256:" + strings.Repeat("d", 64)
			info["RepoDigests"] = []string{os.Getenv("GATEWAY_CURRENT_PIN")}
			if os.Getenv("GATEWAY_BAD_CURRENT") != "" {
				info["RepoDigests"] = []string{pin}
			}
		case pin:
			if marker != "" && statErr == nil {
				switch os.Getenv("GATEWAY_PULL_RESULT") {
				case "ok", "switch":
					os.Setenv("GATEWAY_TARGET_ERROR", "")
				case "mismatch":
					info["RepoDigests"] = []string{pin + "b"}
					os.Setenv("GATEWAY_TARGET_ERROR", "")
				}
			}
			switch os.Getenv("GATEWAY_TARGET_ERROR") {
			case "missing":
				fmt.Fprintln(os.Stderr, "Error response from daemon: No such image: "+pin)
				os.Exit(1)
			case "denied":
				fmt.Fprintln(os.Stderr, "permission denied")
				os.Exit(1)
			}
			if os.Getenv("GATEWAY_FIXTURE_BAD") != "" {
				info["Architecture"] = "wrong"
			}
		default:
			os.Exit(2)
		}
		json.NewEncoder(os.Stdout).Encode(info)
	case args[0] == "ps" && slices.Contains(args, "label=com.docker.compose.service=seenzus-gateway-engine") && slices.Contains(args, "label=com.docker.compose.project="+os.Getenv("GATEWAY_TEST_PROJECT")):
		if os.Getenv("GATEWAY_STOPPED") == "" {
			if marker := os.Getenv("GATEWAY_RETAIN_CHECK"); marker != "" && os.WriteFile(marker, []byte("running"), 0600) != nil {
				os.Exit(11)
			}
			fmt.Println(strings.Repeat("f", 64))
		}
	case args[0] == "container" && args[len(args)-1] == strings.Repeat("f", 64):
		if os.Getenv("GATEWAY_TEST_FOREIGN") != "" {
			fmt.Println("unknown")
		} else if os.Getenv("GATEWAY_RUNNING_CURRENT") != "" {
			fmt.Println("sha256:" + strings.Repeat("d", 64))
		} else {
			fmt.Println(old)
		}
	case args[0] == "compose":
		if os.Getenv("SEENZUS_GATEWAY_ENGINE_PLATFORM") != "linux/"+runtime.GOARCH || os.Getenv("SEENZUS_GATEWAY_MANAGED_ENGINE") != pin ||
			!strings.Contains(strings.Join(args, " "), "compose.pinned.yml") || strings.Contains(strings.Join(args, " "), "compose.full.yml") {
			os.Exit(3)
		}
		if os.Getenv("GATEWAY_EOL") != "" {
			for _, arg := range args {
				if filepath.Base(arg) == "compose.base.yml" {
					raw, e := os.ReadFile(arg)
					if e != nil || strings.Contains(string(raw), "\r\n") != (os.Getenv("GATEWAY_EOL") == "crlf") {
						os.Exit(8)
					}
				}
			}
		}
		if slices.Contains(args, "config") && os.Getenv("GATEWAY_MACHINE_BASELINE") != "" {
			if !strings.Contains(strings.Join(args, " "), "compose.pinned-init.yml") {
				os.Exit(6)
			}
			found := false
			for _, arg := range args {
				if filepath.Base(arg) == "compose.machine.yml" {
					raw, _ := os.ReadFile(arg)
					found = strings.Contains(string(raw), "2026.12.1")
				}
			}
			if !found {
				os.Exit(7)
			}
			svc := map[string]string{"image": pin, "platform": "linux/" + runtime.GOARCH, "pull_policy": "never"}
			json.NewEncoder(os.Stdout).Encode(map[string]any{"services": map[string]any{"seenzus-gateway-engine": svc, "seenzus-gateway-init": svc}})
		} else if slices.Contains(args, "config") {
			fmt.Printf("{\"services\":{\"seenzus-gateway-engine\":{\"image\":%q,\"platform\":%q,\"pull_policy\":\"never\"}}}", pin, "linux/"+runtime.GOARCH)
		} else if firstBoot != "" {
			// Both daemons have the release image. Record actual writes, including
			// the temporary container used to obtain the initial configuration.
			for _, action := range []string{"run", "up"} {
				if slices.Contains(args, action) {
					if other || firstBoot == "replaced" {
						action = "foreign"
					}
					if os.WriteFile(marker+"."+action, []byte("started"), 0600) != nil {
						os.Exit(9)
					}
				}
			}
		} else if pin == old && !strings.Contains(strings.Join(args, " "), "--force-recreate --pull never seenzus-gateway-engine") {
			os.Exit(9)
		} else if !slices.Contains(args, "up") {
			os.Exit(4)
		}
	default:
		os.Exit(5)
	}
	os.Exit(0)
}

var privilegedDockerLookup bool

func TestConfirmedInstallPull(t *testing.T) {
	if privilegedDockerLookup {
		t.Skip("system Docker lookup cannot be replaced by a fixture")
	}
	original := engine.ReleaseEngine
	defer func() { engine.ReleaseEngine = original }()
	pin := config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	for _, name := range []string{"desktop", "cli", "failure", "mismatch", "still-missing", "tag", "denied", "preview", "no-consent", "conflict", "sandbox", "cached",
		"switch", "remote", "pending", "bad-receipt", "wrong-package", "deactivated", "cli-mismatch", "occupied", "modified", "reinstall",
		"registered", "boot", "switched", "replaced", "cached-switch"} {
		t.Run(name, func(t *testing.T) {
			p := sandbox(t)
			root := p.Sandbox
			inspect := p.installHostState // Keep registration queries inside the fixture.
			fixtureDocker(t, p.Sandbox)
			marker := filepath.Join(p.Sandbox, "pull")
			t.Setenv("GATEWAY_PULL_MARKER", marker)
			t.Setenv("GATEWAY_TARGET_ERROR", "missing")
			t.Setenv("GATEWAY_PULL_RESULT", name)
			t.Setenv("GATEWAY_FIXTURE_PIN", pin)
			t.Setenv("SEENZUS_GATEWAY_INSTALL_ENGINE", pin)
			engine.ReleaseEngine = pin
			if name != "sandbox" {
				p.Sandbox = "" // only call the image gate, never host installation
			}
			switch name {
			case "registered":
				writeFixture(t, filepath.Join(root, "registration"), "stopped")
				t.Setenv("GATEWAY_PULL_RESULT", "ok")
			case "boot", "switched", "replaced", "cached-switch":
				t.Setenv("GATEWAY_PULL_RESULT", "ok")
				if name == "cached-switch" {
					t.Setenv("GATEWAY_TARGET_ERROR", "")
				}
			case "switch":
				t.Setenv("DOCKER_CONTEXT", "mutable")
				t.Setenv("DOCKER_HOST", "ssh://ignored")
				t.Setenv("DOCKER_TLS_VERIFY", "1")
			case "pending", "bad-receipt", "wrong-package", "deactivated", "cli-mismatch", "modified", "reinstall":
				if err := config.Init(p.data, config.Settings{Listen: "127.0.0.1:9831", EnginePort: 2, BrokerPort: 3, EngineImage: pin}); err != nil {
					t.Fatal(err)
				}
				r := receipt{Binary: p.binary, Data: p.data, Mode: p.Mode, Scope: p.Scope, SHA256: digest([]byte("old")), Deactivated: name == "deactivated"}
				if name != "cli-mismatch" {
					p.Gateway = &EmbeddedGateway{Bytes: []byte("old"), SHA256: r.SHA256}
				}
				switch name {
				case "pending":
					if err := atomicFile(filepath.Join(p.data, "updates", "pending.json"), []byte("{}"), 0600); err != nil {
						t.Fatal(err)
					}
				case "bad-receipt":
					r.Scope = "system"
				case "wrong-package":
					r.SHA256 = digest([]byte("different"))
				case "reinstall", "modified":
					if err := atomicFile(p.binary, []byte("old"), 0600); err != nil {
						t.Fatal(err)
					}
					if name == "modified" {
						writeFixture(t, p.binary, "changed")
					}
					t.Setenv("GATEWAY_PULL_RESULT", "ok")
				}
				data, _ := json.Marshal(r)
				if err := atomicFile(p.state, data, 0600); err != nil {
					t.Fatal(err)
				}
			case "occupied":
				if err := atomicFile(p.binary, []byte("occupied"), 0600); err != nil {
					t.Fatal(err)
				}
			case "desktop", "cli":
				if name == "desktop" {
					p.Gateway = &EmbeddedGateway{Bytes: []byte("new"), SHA256: digest([]byte("new"))}
				}
				t.Setenv("SEENZUS_GATEWAY_INSTALL_ENGINE", "")
				t.Setenv("GATEWAY_PULL_RESULT", "ok")
			case "tag":
				engine.ReleaseEngine = config.EngineRepository + ":1.2.3"
				t.Setenv("SEENZUS_GATEWAY_INSTALL_ENGINE", engine.ReleaseEngine)
			case "conflict":
				t.Setenv("SEENZUS_GATEWAY_INSTALL_ENGINE", pin[:len(pin)-1]+"b")
			case "denied", "cached":
				t.Setenv("GATEWAY_TARGET_ERROR", name)
			case "preview":
				p.DryRun = true
			case "no-consent":
				p.Yes = false
			}
			err := p.verifyDocker(t.Context(), engine.Retention{}, inspect)
			if name == "registered" {
				absent(t, marker)
				if err == nil || !strings.Contains(err.Error(), "registration already exists") {
					t.Fatalf("expected registration conflict, got %v", err)
				}
				return
			}
			if name == "boot" || name == "switched" || name == "replaced" || name == "cached-switch" {
				if err != nil {
					t.Fatal(err)
				}
				p.Sandbox, p.NoHosts = root, true
				if err := p.install(t.Context(), receipt{}, false, map[string]any{}); err != nil {
					t.Fatal(err)
				}
				dir := filepath.Join(p.data, "deploy")
				if err := deploy.Materialize(dir); err != nil {
					t.Fatal(err)
				}
				if name == "cached-switch" {
					absent(t, marker)
					name = "switched"
				} else {
					readFixture(t, marker)
				}
				t.Setenv("GATEWAY_FIXTURE_BOOT", name)
				t.Setenv("DOCKER_HOST", fixtureEndpoint()+"-other")
				err := engine.New(p.data, dir, 2, 3).Up(t.Context())
				absent(t, marker+".foreign")
				if name == "boot" {
					if err != nil {
						t.Fatal(err)
					}
					readFixture(t, marker+".run")
					readFixture(t, marker+".up")
				} else if err == nil {
					t.Fatal("accepted a changed Docker target")
				}
				return
			}
			if name == "switch" {
				absent(t, marker+".other")
				absent(t, marker+".unbound")
				if readFixture(t, marker+".health") != "xxxx" {
					t.Fatal("missing daemon checks")
				}
			}
			ok := name == "desktop" || name == "cli" || name == "cached" || name == "switch" || name == "reinstall"
			if (err == nil) != ok {
				t.Fatalf("expected success=%t, got %v", ok, err)
			}
			if ok && name != "cached" || name == "failure" || name == "mismatch" || name == "still-missing" {
				command := "pull --platform linux/" + runtime.GOARCH + " " + pin
				if readFixture(t, marker) != command || err != nil && (!strings.Contains(err.Error(), "docker "+command) || strings.Contains(err.Error(), "PRIVATE")) {
					t.Fatal("unexpected command or diagnostic", err)
				}
			} else {
				absent(t, marker)
			}
		})
	}
}

func TestSignedPersonalRetainedRoot(t *testing.T) {
	if privilegedDockerLookup {
		t.Skip("personal fixture requires non-elevated Docker lookup; never run a system Docker binary")
	}
	for _, eol := range []string{"lf", "crlf"} {
		t.Run(eol, func(t *testing.T) { retainedRoot(t, eol, false) })
	}
}
func fixtureDocker(t *testing.T, sandboxDir string) {
	bin := filepath.Join(sandboxDir, "docker")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Link(exe, bin); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", sandboxDir)
	resolved, err := engine.DockerPath()
	if err != nil || !strings.EqualFold(resolved, bin) {
		t.Fatal("unexpected Docker fixture resolution", err)
	}
	t.Setenv("GORACE", "atexit_sleep_ms=0")
}

// A linker override changes BuildVersion but leaves the embedded Compose
// sample untouched. Only normalize the default control image in that sample.
var sampleControlImage = regexp.MustCompile(`\$\{SEENZUS_GATEWAY_IMAGE:-seenzus-gateway:[0-9]+\.[0-9]+\.[0-9]+\}`)

func legacyControlImage(raw string) string {
	const prefix = "${SEENZUS_GATEWAY_IMAGE:-seenzus-gateway:"
	current := prefix + config.BuildVersion + "}"
	if !strings.Contains(raw, current) {
		current = sampleControlImage.FindString(raw)
		if current == "" {
			return raw
		}
	}
	return strings.Replace(raw, current, prefix+"0.3.2}", 1)
}

func retainedRoot(t *testing.T, eol string, replay bool) {
	p := sandbox(t)
	p.NoHosts = true
	fixtureDocker(t, p.Sandbox)
	var err error
	run := func(o Options, ok bool) {
		t.Helper()
		_, err := Run(t.Context(), o)
		if (err == nil) != ok {
			t.Fatalf("wanted success %t, got %v", ok, err)
		}
	}
	run(p.Options, true)
	dir := filepath.Join(p.data, "deploy")
	if err = deploy.Materialize(dir); err != nil {
		t.Fatal(err)
	}
	full := filepath.Join(dir, "compose.full.yml")
	var legacy []string
	for _, line := range strings.Split(readFixture(t, full), "\n") {
		if !strings.Contains(line, "SEENZUS_GATEWAY_COMMUNITY_SOURCES:") {
			legacy = append(legacy, legacyControlImage(line))
		}
	}
	writeFixture(t, full, strings.Join(legacy, "\n"))
	for _, name := range []string{"compose.pinned.yml", "compose.pinned-init.yml"} {
		if err = os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GATEWAY_EOL", eol)
	t.Setenv("SEENZUS_GATEWAY_CURRENT_PACKAGE", "")
	stock := map[string]string{}
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw := strings.ReplaceAll(readFixture(t, path), "\r\n", "\n")
		// Reproduce the historical template bytes even as the candidate changes.
		raw = strings.ReplaceAll(raw, config.BuiltinEngine, "seenzus-gateway-engine:2026.12.1")
		if eol == "crlf" {
			raw = strings.ReplaceAll(raw, "\n", "\r\n")
		}
		writeFixture(t, path, raw)
		stock[path] = raw
		return nil
	})
	if err != nil || len(stock) != 11 {
		t.Fatal("stock inventory", err, len(stock))
	}
	if !deploy.LegacyFull(dir) {
		t.Fatal("fixture must match both historical commits")
	}
	binding := filepath.Join(p.data, "private", "seenzus-binding.json")
	writeFixture(t, binding, "synthetic-only")
	cfg := filepath.Join(p.data, "config.json")
	settings := readFixture(t, cfg)
	original := readFixture(t, p.state)
	oldFull := readFixture(t, full)
	same := func() {
		t.Helper()
		for path, raw := range stock {
			if readFixture(t, path) != raw {
				t.Fatal("stock template changed", path)
			}
		}
		if readFixture(t, binding) != "synthetic-only" || readFixture(t, cfg) != settings || readFixture(t, full) != oldFull {
			t.Fatal("retained data changed")
		}
	}
	pin := config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	previous := engine.ReleaseEngine
	defer func() { engine.ReleaseEngine = previous }()
	engine.ReleaseEngine = pin
	t.Setenv("GATEWAY_TEST_PROJECT", (&engine.Client{Root: p.data}).Project())
	t.Setenv("GATEWAY_FIXTURE_PIN", pin)
	t.Setenv("SEENZUS_GATEWAY_INSTALL_ENGINE", pin)
	preview := p.Options
	preview.DryRun = true
	t.Setenv("SEENZUS_GATEWAY_RETAIN_LOCAL_ID", "")
	run(preview, false)
	t.Setenv("SEENZUS_GATEWAY_RETAIN_LOCAL_ID", "sha256:"+strings.Repeat("c", 64))
	run(preview, false)
	id := "sha256:" + strings.Repeat("b", 64)
	t.Setenv("SEENZUS_GATEWAY_RETAIN_LOCAL_ID", id)
	if replay {
		run(preview, true)
		retainedRetry(t, p)
		return
	}
	for _, reason := range []string{"missing", "denied"} {
		t.Setenv("GATEWAY_TARGET_ERROR", reason)
		run(preview, false)
		same()
		if readFixture(t, p.state) != original {
			t.Fatal("failed preview edited receipt")
		}
	}
	t.Setenv("GATEWAY_TARGET_ERROR", "")
	t.Setenv("GATEWAY_TEST_FOREIGN", "1")
	run(preview, false)
	t.Setenv("GATEWAY_TEST_FOREIGN", "")
	t.Setenv("GATEWAY_FIXTURE_BAD", "1")
	run(preview, false)
	t.Setenv("GATEWAY_FIXTURE_BAD", "")
	if deploy.CheckReleaseTemplates(dir, true) == nil {
		t.Fatal("machine accepted legacy template")
	}
	base := filepath.Join(dir, "compose.base.yml")
	b := readFixture(t, base)
	guard := filepath.Join(dir, "engine_guard.py")
	writeFixture(t, guard, strings.Replace(stock[guard], "\n", "\r\n", 1))
	run(preview, false)
	writeFixture(t, guard, stock[guard])
	writeFixture(t, base, strings.ReplaceAll(strings.ReplaceAll(b, "\r\n", "\n"), "\n", map[string]string{"lf": "\r\n", "crlf": "\n"}[eol]))
	run(preview, false)
	writeFixture(t, base, b+"# edited")
	run(preview, false)
	writeFixture(t, base, b)
	writeFixture(t, full, oldFull+"# unknown")
	run(preview, false)
	writeFixture(t, full, oldFull)
	run(preview, true)
	same()
	if readFixture(t, p.state) != original {
		t.Fatal("preview edited receipt")
	}
	absent(t, filepath.Join(dir, "compose.pinned.yml"))
	remove := p.Options
	remove.Uninstall = true
	engine.ReleaseEngine = ""
	run(remove, true)
	engine.ReleaseEngine = pin
	t.Setenv("GATEWAY_STOPPED", "1")
	t.Setenv("GATEWAY_FIXTURE_BAD", "1")
	run(p.Options, false)
	absent(t, p.state)
	same()
	engine.ReleaseEngine = ""
	run(p.Options, true)
	if readFixture(t, p.state) != original {
		t.Fatal("rollback receipt differs")
	}
	run(remove, true)
	engine.ReleaseEngine = pin
	t.Setenv("GATEWAY_FIXTURE_BAD", "")
	run(preview, true)
	run(p.Options, true)
	record, ok, err := p.load()
	if !ok || err != nil || record.RollbackImage != id {
		t.Fatal("missing rollback identity", err)
	}
	if err = deploy.Materialize(dir); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c := engine.New(p.data, dir, 18123, 1883)
		if _, err = c.Compose(t.Context(), nil, "up", "--detach"); err != nil {
			t.Fatal(err)
		}
	}
	same()
	// Now the active container is the first signed pin, while the
	// rollback tag still points at the original unsigned build.
	oldReceipt := readFixture(t, p.state)
	prior := t.TempDir()
	name := "seenzus-gateway"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	writeFixture(t, filepath.Join(prior, "SHA256SUMS.txt"), record.SHA256+"  "+name+"\n")
	writeFixture(t, filepath.Join(prior, "engine-image.txt"), pin+"\n")
	t.Setenv("GATEWAY_STOPPED", "")
	t.Setenv("GATEWAY_CURRENT_PIN", pin)
	next := config.EngineRepository + "@sha256:" + strings.Repeat("c", 64)
	engine.ReleaseEngine = next
	t.Setenv("GATEWAY_FIXTURE_PIN", next)
	t.Setenv("SEENZUS_GATEWAY_INSTALL_ENGINE", next)
	t.Setenv("GATEWAY_RUNNING_CURRENT", "1")
	run(preview, false) // missing current ZIP
	t.Setenv("SEENZUS_GATEWAY_CURRENT_PACKAGE", prior)
	writeFixture(t, filepath.Join(prior, "SHA256SUMS.txt"), strings.Repeat("0", 64)+"  "+name+"\n")
	run(preview, false)
	writeFixture(t, filepath.Join(prior, "SHA256SUMS.txt"), record.SHA256+"  "+name+"\n")
	writeFixture(t, filepath.Join(prior, "engine-image.txt"), next+"\n")
	run(preview, false)
	writeFixture(t, filepath.Join(prior, "engine-image.txt"), pin+"\n")
	t.Setenv("GATEWAY_RUNNING_CURRENT", "")
	run(preview, false) // old local ID is no longer the active image
	t.Setenv("GATEWAY_RUNNING_CURRENT", "1")
	t.Setenv("GATEWAY_BAD_CURRENT", "1")
	run(preview, false)
	t.Setenv("GATEWAY_BAD_CURRENT", "")
	t.Setenv("SEENZUS_GATEWAY_RETAIN_LOCAL_ID", "sha256:"+strings.Repeat("e", 64))
	run(preview, false)
	t.Setenv("SEENZUS_GATEWAY_RETAIN_LOCAL_ID", id)
	writeFixture(t, p.state, strings.ReplaceAll(oldReceipt, id, "sha256:"+strings.Repeat("e", 64)))
	run(preview, false)
	if err = os.Remove(p.state); err != nil {
		t.Fatal(err)
	}
	run(preview, false)
	// R3 recorded only the rollback ID. The trusted current ZIP is
	// required for both old and extended receipts.
	record.InstalledEngine = ""
	compat, _ := json.Marshal(record)
	writeFixture(t, p.state, string(compat))
	run(preview, true)
	writeFixture(t, p.state, oldReceipt)
	run(preview, true)
	if readFixture(t, p.state) != oldReceipt {
		t.Fatal("second preview changed receipt")
	}
	same()
	run(remove, true)
	t.Setenv("GATEWAY_STOPPED", "1")
	run(preview, true)
	run(p.Options, true)
	after, ok, err := p.load()
	if err != nil || !ok || after.RollbackImage != id || after.InstalledEngine != next {
		t.Fatal("second install lost image binding")
	}
	same()
	run(remove, true)
	// After removing the second signed version the receipt is gone.
	// Restore the first signed version using its retained ID, without a
	// current package. Neither a missing nor a different ID is safe.
	absent(t, p.state)
	engine.ReleaseEngine = pin
	t.Setenv("GATEWAY_FIXTURE_PIN", pin)
	t.Setenv("SEENZUS_GATEWAY_INSTALL_ENGINE", pin)
	t.Setenv("SEENZUS_GATEWAY_CURRENT_PACKAGE", "")
	for _, wrong := range []string{"", "sha256:" + strings.Repeat("e", 64)} {
		t.Setenv("SEENZUS_GATEWAY_RETAIN_LOCAL_ID", wrong)
		run(preview, false)
		run(p.Options, false)
		absent(t, p.state)
		same()
	}
	t.Setenv("SEENZUS_GATEWAY_RETAIN_LOCAL_ID", id)
	run(preview, true)
	absent(t, p.state)
	run(p.Options, true)
	if readFixture(t, p.state) != oldReceipt {
		t.Fatal("signed rollback did not restore the prior receipt")
	}
	same()
	run(remove, true)
	t.Setenv("SEENZUS_GATEWAY_RETAIN_LOCAL_ID", "")
	t.Setenv("SEENZUS_GATEWAY_INSTALL_ENGINE", "")
	engine.ReleaseEngine = ""
	run(p.Options, true)
	same()
	if readFixture(t, p.state) != original {
		t.Fatal("original registration not restored")
	}
}

func TestRetainedBaselineMachine(t *testing.T) {
	if privilegedDockerLookup {
		t.Skip("fixture requires non-elevated Docker lookup")
	}
	p := sandbox(t)
	fixtureDocker(t, p.Sandbox)
	dir := filepath.Join(p.data, "deploy")
	if err := deploy.Materialize(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"compose.machine.yml", "compose.full.yml", "compose.base.yml"} {
		path := filepath.Join(dir, name)
		raw := strings.ReplaceAll(readFixture(t, path), config.BuiltinEngine, "seenzus-gateway-engine:2026.12.1")
		writeFixture(t, path, legacyControlImage(raw))
	}
	pin := config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	prior := config.EngineRepository + "@sha256:" + strings.Repeat("c", 64)
	t.Setenv("GATEWAY_TEST_PROJECT", (&engine.Client{Root: p.data}).Project())
	t.Setenv("GATEWAY_RUNNING_CURRENT", "1")
	t.Setenv("GATEWAY_MACHINE_BASELINE", "1")
	original := engine.ReleaseEngine
	defer func() { engine.ReleaseEngine = original }()
	for _, next := range []string{pin, prior} {
		if !deploy.StockBaseline(dir) || deploy.VerifyMachine(dir) != nil || deploy.CheckReleaseTemplates(dir, true) != nil {
			t.Fatal("baseline rejected")
		}
		engine.ReleaseEngine = next
		t.Setenv("GATEWAY_FIXTURE_PIN", next)
		t.Setenv("GATEWAY_CURRENT_PIN", prior)
		if err := engine.VerifyInstallEngine(t.Context(), p.data, next, true, engine.Retention{Installed: true, CurrentPin: prior}); err != nil {
			t.Fatal(err)
		}
		if deploy.Materialize(dir) != nil || !deploy.StockBaseline(dir) {
			t.Fatal("retained data modified")
		}
		prior = next
	}
	for _, name := range []string{"compose.machine.yml", "engine_guard.py", "compose.pinned-init.yml", "compose.full.yml"} {
		path := filepath.Join(dir, name)
		raw := readFixture(t, path)
		writeFixture(t, path, raw+" ")
		if deploy.CheckReleaseTemplates(dir, true) == nil || deploy.VerifyMachine(dir) == nil || engine.VerifyInstallEngine(t.Context(), p.data, prior, true, engine.Retention{}) == nil {
			t.Fatal("accepted modified " + name)
		}
		writeFixture(t, path, raw)
	}
}

type recoveryProbe struct{ syncs int }

func (p *recoveryProbe) EngineVersion() string { return "2026.12.1" }
func (p *recoveryProbe) VerifyRestart(_ context.Context, want string, confirm func() error) error {
	p.syncs++
	if want != p.EngineVersion() {
		return fmt.Errorf("wrong recovery version")
	}
	return confirm()
}

func TestRecoverLocalImageByID(t *testing.T) {
	if privilegedDockerLookup {
		t.Skip("requires non-elevated fixture")
	}
	p := sandbox(t)
	fixtureDocker(t, p.Sandbox)
	candidate := config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	id := "sha256:" + strings.Repeat("b", 64)
	if err := config.Init(p.data, config.Settings{Listen: "127.0.0.1:9831", EnginePort: 2, BrokerPort: 3, EngineImage: candidate}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(p.data, "deploy")
	if err := deploy.Materialize(dir); err != nil {
		t.Fatal(err)
	}
	client := engine.New(p.data, dir, 2, 3)
	t.Setenv("GATEWAY_TEST_PROJECT", client.Project())
	t.Setenv("GATEWAY_FIXTURE_PIN", id)
	pending := map[string]string{"Target": candidate, "TargetID": "sha256:" + strings.Repeat("c", 64), "PreviousID": id, "PreviousVersion": "2026.12.1"}
	if err := config.WritePrivate(p.data, "engine-update.json", map[string]any{"Result": "trial", "Version": "2026.12.2", "Pending": pending}); err != nil {
		t.Fatal(err)
	}
	monitor := &recoveryProbe{}
	t.Setenv("GATEWAY_TEST_FOREIGN", "1")
	if client.RecoverTrial(t.Context(), monitor) == nil {
		t.Fatal("foreign container accepted")
	}
	t.Setenv("GATEWAY_TEST_FOREIGN", "")
	if err := client.RecoverTrial(t.Context(), monitor); err != nil {
		t.Fatal(err)
	}
	if err := client.RecoverTrial(t.Context(), monitor); err != nil || monitor.syncs != 1 {
		t.Fatal("replayed completed rollback", err)
	}
	trial, err := engine.ReadTrial(p.data)
	if err != nil || trial.Pending != nil || !trial.Blocked(candidate) {
		t.Fatal("lost rejected candidate", err)
	}
	settings, err := config.Load(p.data)
	if err != nil || settings.EngineImage != id {
		t.Fatal("unstable recovery reference", err)
	}
}
