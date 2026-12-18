package installer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

// Link only the test executable as Docker, with no access to a daemon.
func init() {
	pin := os.Getenv("GATEWAY_FIXTURE_PIN")
	if pin == "" || strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") != "docker" {
		return
	}
	args := os.Args[1:]
	old := "sha256:" + strings.Repeat("b", 64)
	switch {
	case args[0] == "image" && args[1] == "ls":
		fmt.Println(old)
	case args[0] == "image" && args[1] == "inspect":
		info := map[string]any{"Os": "linux", "Architecture": runtime.GOARCH, "Id": "official", "RepoDigests": []string{pin}}
		switch args[len(args)-1] {
		case config.BuiltinEngine:
			info["Id"] = old
			info["RepoDigests"] = []string{}
			info["Config"] = map[string]any{"Entrypoint": []string{"/bin/sh", "/usr/local/bin/seenzus-gateway-engine-entry"}, "Labels": map[string]string{"org.opencontainers.image.documentation": "https://github.com/neuron-future/seenzus-gateway-ota/releases"}}
		case pin:
			if os.Getenv("GATEWAY_FIXTURE_BAD") != "" {
				info["Architecture"] = "wrong"
			}
		default:
			os.Exit(2)
		}
		json.NewEncoder(os.Stdout).Encode(info)
	case args[0] == "ps" && slices.Contains(args, "label=com.docker.compose.service=seenzus-gateway-engine") && slices.Contains(args, "label=com.docker.compose.project="+os.Getenv("GATEWAY_TEST_PROJECT")):
		fmt.Println(strings.Repeat("f", 64))
	case args[0] == "container" && args[len(args)-1] == strings.Repeat("f", 64):
		if os.Getenv("GATEWAY_TEST_FOREIGN") != "" {
			fmt.Println("unknown")
		} else {
			fmt.Println(old)
		}
	case args[0] == "compose":
		if os.Getenv("SEENZUS_GATEWAY_ENGINE_PLATFORM") != "linux/"+runtime.GOARCH || os.Getenv("SEENZUS_GATEWAY_MANAGED_ENGINE") != pin ||
			!strings.Contains(strings.Join(args, " "), "compose.pinned.yml") || strings.Contains(strings.Join(args, " "), "compose.full.yml") {
			os.Exit(3)
		}
		if slices.Contains(args, "config") {
			fmt.Printf("{\"services\":{\"seenzus-gateway-engine\":{\"image\":%q,\"platform\":%q,\"pull_policy\":\"never\"}}}", pin, "linux/"+runtime.GOARCH)
		} else if !slices.Contains(args, "up") {
			os.Exit(4)
		}
	default:
		os.Exit(5)
	}
	os.Exit(0)
}

var privilegedDockerLookup bool

func TestSignedPersonalRetainedRoot(t *testing.T) {
	if privilegedDockerLookup {
		t.Skip("personal fixture requires non-elevated Docker lookup; never run a system Docker binary")
	}
	p := sandbox(t)
	p.NoHosts = true
	bin := filepath.Join(p.Sandbox, "docker")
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
	t.Setenv("PATH", p.Sandbox)
	resolved, err := engine.DockerPath()
	if err != nil || !strings.EqualFold(resolved, bin) {
		t.Fatal("unexpected Docker fixture resolution", err)
	}
	t.Setenv("GORACE", "atexit_sleep_ms=0")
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
			legacy = append(legacy, line)
		}
	}
	writeFixture(t, full, strings.Join(legacy, "\n"))
	for _, name := range []string{"compose.pinned.yml", "compose.pinned-init.yml"} {
		if err = os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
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
	run(remove, true)
	engine.ReleaseEngine = ""
	run(p.Options, true)
	same()
	if readFixture(t, p.state) != original {
		t.Fatal("original registration not restored")
	}
}
