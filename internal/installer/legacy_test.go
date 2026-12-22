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
		case os.Getenv("GATEWAY_CURRENT_PIN"):
			info["Id"] = "sha256:" + strings.Repeat("d", 64)
			info["RepoDigests"] = []string{os.Getenv("GATEWAY_CURRENT_PIN")}
			if os.Getenv("GATEWAY_BAD_CURRENT") != "" {
				info["RepoDigests"] = []string{pin}
			}
		case pin:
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
	for _, eol := range []string{"lf", "crlf"} {
		t.Run(eol, func(t *testing.T) { retainedRoot(t, eol) })
	}
}
func retainedRoot(t *testing.T, eol string) {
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
			legacy = append(legacy, strings.Replace(line, "seenzus-gateway:0.3.3", "seenzus-gateway:0.3.2", 1))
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
