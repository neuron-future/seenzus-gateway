package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const liveBridge = `[{"ifname":"szbridge0","operstate":"UP","addr_info":[{"local":"192.0.2.5","scope":"global"}]}]`

type simulatedOCI struct {
	*ociRuntime
	t                                                    *testing.T
	commands                                             [][]string
	id, cid, template, rootless, arch, repo, owner, link string
	authorized, created, running, missing, broken        bool
	retry, stoppedByUser, ignoreUpdate, ignoreStop       bool
}

func TestDesktopEngineArchive(t *testing.T) {
	const data = "synthetic archive"
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	bad := strings.Repeat("b", 64)
	s := simulateOCI(t, "darwin")
	path := filepath.Join(RuntimeDir(s.client.Root, s.bundle), "share/seenzus-gateway/engine.oci.tar")
	if os.MkdirAll(filepath.Dir(path), 0700) != nil || os.WriteFile(path, []byte(data), 0600) != nil {
		t.Fatal("archive fixture")
	}
	calls := 0
	run := func(ctx context.Context, in io.Reader, bin string, args ...string) (string, error) {
		calls++
		body, err := io.ReadAll(in)
		if err != nil || string(body) != data || bin != "/usr/bin/env" || !slices.Equal(args, []string{
			"LIMA_HOME=" + s.limaHome, s.bin("limactl"), "shell", "--workdir=/", "--", s.guestName(),
			"/usr/bin/podman", "--remote=false", "load"}) {
			t.Fatal("unexpected VZ transport")
		}
		return "", nil
	}
	if s.importArchive(t.Context(), bad, run) == nil || s.importArchive(t.Context(), sum, run) != nil || calls != 1 {
		t.Fatal("unexpected VZ import")
	}
	s = simulateOCI(t, "windows")
	old := ReleaseEngineArchive
	defer func() { ReleaseEngineArchive = old }()
	ReleaseEngineArchive = sum
	s.missing = true
	loads := 0
	const guestPath = "/usr/local/share/seenzus-gateway/engine.oci.tar"
	s.run = func(ctx context.Context, bin string, args ...string) (string, error) {
		switch strings.Join(args[7:], " ") {
		case "/usr/bin/sha256sum " + guestPath:
			return sum + "  " + guestPath, nil
		case "/usr/bin/podman --remote=false load --input " + guestPath:
			loads++
			s.missing = false
			return "", nil
		case "/usr/bin/podman --remote=false image inspect " + s.pin:
			return s.command(ctx, bin, args...)
		default:
			t.Fatal(args)
			return "", nil
		}
	}
	if s.importArchive(t.Context(), bad, nil) == nil {
		t.Fatal("unverified WSL input")
	}
	if id, err := s.image(t.Context()); err != nil || id != s.id || loads != 1 {
		t.Fatal("missing WSL import", err)
	}
	s.missing, s.repo = true, "other"
	if _, err := s.image(t.Context()); err == nil || loads != 2 {
		t.Fatal("accepted wrong digest after load")
	}
}

func simulateOCI(t *testing.T, platform string) *simulatedOCI {
	t.Helper()
	root := t.TempDir()
	settings := config.Settings{Update: config.DefaultUpdate(), EnginePort: 18123, BrokerPort: 1883, Listen: "127.0.0.1:9792"}
	body, _ := json.Marshal(settings)
	if err := os.WriteFile(filepath.Join(root, "config.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
	template, err := os.ReadFile("../../engine/configuration.yaml.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	c := New(root, filepath.Join(root, "deploy"), 18123, 1883)
	r := newOCI(c)
	r.personalRoot = false
	r.selinux = func() (bool, error) { return false, nil }
	r.platform = platform
	r.pin = config.EngineRepository + "@sha256:" + strings.Repeat("a", 64)
	r.bundle = strings.Repeat("b", 64)
	s := &simulatedOCI{ociRuntime: r, t: t, id: strings.Repeat("c", 64), cid: strings.Repeat("d", 64), template: strings.ReplaceAll(string(template), "\r\n", "\n"), rootless: "true", arch: runtime.GOARCH, repo: r.pin, owner: c.Project(), link: liveBridge}
	r.run = s.command
	r.wsl = func() (string, error) { return "wsl.exe", nil }
	r.guardWSL = func(name, path string, probe func(uint64, uint64) error) error {
		if name != s.guestName() || path != RuntimeDir(root, r.bundle) {
			t.Fatal("wrong WSL probe registration")
		}
		return probe(15, 7)
	}
	r.verifyWSL = func(name, path string) error {
		if name != s.guestName() || path != RuntimeDir(root, r.bundle) {
			t.Fatal("wrong guest")
		}
		return nil
	}
	if platform == "darwin" {
		r.limaHome = filepath.Join(root, "lima")
		if r.checkLimaHome(true) != nil || os.Mkdir(filepath.Dir(r.limaPath()), 0700) != nil || r.writeLimaSpec(false) != nil {
			t.Fatal("fixture home")
		}
	}
	if platform == "windows" {
		if err := os.Mkdir(s.Launch().EngineDir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	r.bridgeAllowed = func() bool { return s.authorized }
	return s
}

func (s *simulatedOCI) command(ctx context.Context, bin string, a ...string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.commands = append(s.commands, append([]string{bin}, a...))
	switch s.platform {
	case "windows":
		if slices.Equal(a, []string{"--list", "--running", "--quiet"}) {
			return strings.Join(strings.Split(s.guestName(), ""), "\x00"), nil
		}
		prefix := []string{"--distribution", s.guestName(), "--user", "gateway", "--cd", "/", "--exec"}
		if bin != "wsl.exe" || !slices.Equal(a[:len(prefix)], prefix) {
			s.t.Fatal("unsafe WSL invocation")
		}
		a = a[len(prefix):]
		if slices.Equal(a, []string{"/bin/sh", "-c", wslInteropProbe}) {
			return wslPolicy + "\n\x00" + wslPID1 + "\x00" + wslRunDir + wslControl, nil
		}
		if slices.Equal(a, []string{"/usr/bin/cat", "/proc/self/mountinfo"}) {
			return s.mountInfo(), nil
		}
	case "darwin":
		if bin != "/usr/bin/env" || a[0] != "LIMA_HOME="+s.limaHome || a[1] != s.bin("limactl") {
			s.t.Fatal("unexpected Mac helper")
		}
		a = a[2:]
		if a[0] == "list" {
			return s.vm("Running"), nil
		}
		if !slices.Equal(a[:4], []string{"shell", "--workdir=/", "--", s.guestName()}) {
			s.t.Fatal("wrong Lima instance")
		}
		a = a[4:]
		if a[0] == "/usr/sbin/ip" {
			return s.link, nil
		}
	case "linux":
		if bin != s.bin("podman") {
			s.t.Fatal("unexpected Linux helper")
		}
	}
	if s.platform != "linux" {
		if a[0] != "/usr/bin/podman" {
			s.t.Fatal("unexpected guest program")
		}
		a = a[1:]
	}
	if a[0] != "--remote=false" {
		s.t.Fatal("remote Podman allowed")
	}
	a = a[1:]
	switch a[0] {
	case "info":
		return s.rootless, nil
	case "image":
		if s.missing {
			return "", errors.New("absent")
		}
		return fmt.Sprintf(`[{"Id":%q,"Os":"linux","Architecture":%q,"RepoDigests":[%q],"Config":{"Entrypoint":["/bin/sh","/usr/local/bin/seenzus-gateway-engine-entry"]}}]`, s.id, s.arch, s.repo), nil
	case "pull":
		if a[3] != s.pin {
			s.t.Fatal("unpinned pull")
		}
		s.missing = false
		return "", nil
	case "ps":
		if s.created {
			return s.cid, nil
		}
		return "", nil
	case "container":
		policy, status := `{"Name":"no","MaximumRetryCount":0}`, "exited"
		if s.retry {
			policy = `{"Name":"on-failure","MaximumRetryCount":3}`
		}
		if s.running {
			status = "running"
		}
		return fmt.Sprintf(`[{"Id":%q,"Image":%q,"Name":%q,"Config":{"Env":["SEENZUS_LOOPBACK_PORT=18123"],"Labels":{"ai.seenzus.instance":%q,"ai.seenzus.runtime":%q}},"HostConfig":{"RestartPolicy":%s},"State":{"Running":%t,"StoppedByUser":%t,"Status":%q}}]`, s.cid, s.id, s.client.Project(), s.owner, s.bundle, policy, s.running, s.stoppedByUser, status), nil
	case "update":
		if !slices.Equal(a, []string{"update", "--restart=on-failure:3", s.cid}) {
			s.t.Fatal("unexpected container update")
		}
		s.retry = !s.ignoreUpdate
		return s.cid, nil
	case "run":
		if slices.Contains(a, "cat") {
			return s.template, nil
		}
		if slices.Contains(a, "--entrypoint") && slices.Contains(a, probePython) {
			return "available", nil
		}
		if s.created {
			s.t.Fatal("duplicate run")
		}
		s.created, s.running = true, true
		s.retry = slices.Contains(a, "--restart=on-failure:3")
		if s.broken {
			return "", errors.New("lost acknowledgement")
		}
		return s.cid, nil
	case "exec":
		if !s.running || !slices.Equal(a, []string{"exec", s.cid, probePython, "-IS", "-c", listenerProbe, "18123"}) {
			s.t.Fatal("invalid listener check")
		}
		return "0100007F:46CB", nil
	case "stop", "restart", "start":
		if a[len(a)-1] != s.cid {
			s.t.Fatal("mutable container name")
		}
		if a[0] != "stop" || !s.ignoreStop {
			s.running = a[0] != "stop"
			s.stoppedByUser = !s.running
		}
		return "", nil
	}
	s.t.Fatalf("unexpected operation %s", a[0])
	return "", nil
}

func TestNativeHTTPBootstrap(t *testing.T) {
	for _, platform := range []string{"windows", "darwin", "linux"} {
		t.Run(platform, func(t *testing.T) {
			s := simulateOCI(t, platform)
			if err := s.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			store := filepath.Join(s.Launch().EngineDir, ".storage", "http")
			raw, err := os.ReadFile(store)
			if err != nil {
				t.Fatal("no stable HTTP configuration before first boot", err)
			}
			// Core 2026.12.2 migrates a v1 record through HTTP_STORAGE_SCHEMA
			// to stable, then compares it to the normalized YAML.
			var record struct {
				Key     string
				Version int
				Data    struct {
					Host []string `json:"server_host"`
					Port int      `json:"server_port"`
				}
			}
			if json.Unmarshal(raw, &record) != nil || record.Key != "http" || record.Version != 1 ||
				!slices.Equal(record.Data.Host, []string{"127.0.0.1"}) || record.Data.Port != 18123 {
				t.Fatal("unexpected HTTP bootstrap")
			}
			if err := s.Stop(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(store, []byte(migratedHTTP), 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(store); err != nil || string(got) != migratedHTTP {
				t.Fatal("overwrote existing HTTP store", err)
			}
		})
	}
}

func TestNativeHTTPConflictingStore(t *testing.T) {
	s := simulateOCI(t, "windows")
	dir := filepath.Join(s.Launch().EngineDir, ".storage")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(dir, "http")
	if err := os.WriteFile(store, []byte("operator"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err == nil || s.created {
		t.Fatal("started with an orphaned HTTP store")
	}
	if data, err := os.ReadFile(store); err != nil || string(data) != "operator" {
		t.Fatal("replaced existing HTTP data", err)
	}
}

func TestWSLRestartPolicy(t *testing.T) {
	s := simulateOCI(t, "windows")
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range s.commands {
		if slices.Contains(cmd, "--restart=on-failure:3") != slices.Contains(cmd, "--detach") {
			t.Fatal("only the long-lived WSL engine should retry non-zero exits")
		}
	}
	if err := s.Stop(t.Context()); err != nil || s.running {
		t.Fatal("explicit stop failed", err)
	}
}

func TestOCILifecycle(t *testing.T) {
	for _, platform := range []string{"linux", "darwin", "windows"} {
		t.Run(platform, func(t *testing.T) {
			s := simulateOCI(t, platform)
			ctx := t.Context()
			s.missing = true
			prior, err := CaptureRuntime(ctx, s)
			if err != nil || prior.Running {
				t.Fatal("unexpected state", err)
			}
			if err = s.Start(ctx); err != nil {
				t.Fatal(err)
			}
			var cmd string
			for _, args := range s.commands {
				if slices.Contains(args, "--detach") {
					cmd = strings.Join(args, " ")
				}
			}
			for _, part := range []string{"--network host", "--userns keep-id:uid=1000,gid=1000", "--user 1000:1000", "--cap-drop=ALL", "--read-only", "--pull=never", "SEENZUS_LOOPBACK_PORT=18123", ":/config:rw", s.id} {
				if !strings.Contains(cmd, part) {
					t.Fatal("missing", part)
				}
			}
			if !strings.HasSuffix(cmd, s.id) || strings.Contains(cmd, "private") || strings.Contains(cmd, "--publish") || strings.Contains(cmd, "--privileged") || strings.Contains(cmd, "--replace") {
				t.Fatal("unexpected exposure")
			}
			path := filepath.Join(s.Launch().EngineDir, "configuration.yaml")
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range []string{"\nzeroconf:\n", "\nssdp:\n", "\nseenzus_loader:\n", "\n  server_host: 127.0.0.1\n  server_port: 18123\n"} {
				if strings.Count(string(b), part) != 1 {
					t.Fatal("configuration", part)
				}
			}
			if err = s.Start(ctx); err != nil {
				t.Fatal(err)
			}
			if err = s.Restart(ctx); err != nil {
				t.Fatal(err)
			}
			if err = prior.RestoreRuntime(ctx, s); err != nil || s.running {
				t.Fatal("rollback", err)
			}
			custom := append(b, []byte("# owner customization\n")...)
			if err = os.WriteFile(path, custom, 0600); err != nil {
				t.Fatal(err)
			}
			if err = s.Start(ctx); err != nil {
				t.Fatal(err)
			}
			after, e := os.ReadFile(path)
			if e != nil || !slices.Equal(custom, after) {
				t.Fatal("configuration overwritten")
			}
			if err = s.Stop(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOCIFailClosed(t *testing.T) {
	for key, mutate := range map[string]func(*simulatedOCI){
		"rootful":   func(s *simulatedOCI) { s.rootless = "false" },
		"digest":    func(s *simulatedOCI) { s.repo += "0" },
		"arch":      func(s *simulatedOCI) { s.arch = "wrong" },
		"tag":       func(s *simulatedOCI) { s.pin = config.BuiltinEngine },
		"untrusted": func(s *simulatedOCI) { s.bundle = "../bin" },
		"template":  func(s *simulatedOCI) { s.template = "http:\n" },
		"foreign":   func(s *simulatedOCI) { s.created = true; s.owner = "foreign" },
		"version":   func(s *simulatedOCI) { s.verifyWSL = func(string, string) error { return errors.New("WSL1") } },
	} {
		t.Run(key, func(t *testing.T) {
			s := simulateOCI(t, "windows")
			mutate(s)
			if s.Start(t.Context()) == nil || s.running {
				t.Fatal("unsafe trial")
			}
			if key == "foreign" && s.Stop(t.Context()) == nil {
				t.Fatal("foreign container")
			}
		})
	}
	s := simulateOCI(t, "linux")
	s.broken = true
	if s.Start(t.Context()) == nil || s.running {
		t.Fatal("expected failure")
	}
	if e := (RuntimeState{}).RestoreRuntime(t.Context(), s); e != nil || s.running {
		t.Fatal("lost acknowledgement rollback failed", e)
	}
}

func TestOCIDiscovery(t *testing.T) {
	mac := simulateOCI(t, "darwin")
	for _, tc := range []struct {
		allowed bool
		link    string
		want    bool
	}{
		{false, liveBridge, false}, {true, liveBridge, true}, {true, "[]", false}, {true, strings.Replace(liveBridge, "UP", "DOWN", 1), false}, {true, strings.Replace(liveBridge, "192.0.2.5", "127.0.0.1", 1), false},
	} {
		mac.authorized, mac.link = tc.allowed, tc.link
		if err := mac.writeLimaSpec(tc.allowed); err != nil {
			t.Fatal(err)
		}
		info := Diagnostics(t.Context(), mac.ociRuntime)
		if info.LANDiscovery != tc.want || !info.ManualIP || !info.VendorCloud || !tc.want && !strings.Contains(info.DiscoveryNote, "桥接授权") {
			t.Fatal(info)
		}
		spec, err := mac.limaSpec(tc.allowed)
		if err != nil || !strings.Contains(string(spec), `"vmType":"vz"`) || strings.Contains(string(spec), bridgeSocket) != tc.allowed || !strings.Contains(string(spec), `"hostIP":"127.0.0.1"`) || strings.Contains(string(spec), "private") {
			t.Fatal("unexpected VZ specification")
		}
	}
	win := simulateOCI(t, "windows").Info()
	if win.LANDiscovery || !win.ManualIP || !win.VendorCloud || !strings.Contains(win.DiscoveryNote, "mirrored") {
		t.Fatal(win)
	}
	if !simulateOCI(t, "linux").Info().LANDiscovery {
		t.Fatal("native host network missing")
	}
}

func TestOCIStoppedGuest(t *testing.T) {
	for _, platform := range []string{"windows", "darwin"} {
		s := simulateOCI(t, platform)
		s.run = func(ctx context.Context, bin string, args ...string) (string, error) {
			if platform == "darwin" {
				args = args[2:]
			}
			switch args[0] {
			case "--list":
				return "unrelated", nil
			case "list":
				return s.vm("Stopped"), nil
			default:
				t.Fatal("woke a stopped guest")
				return "", errors.ErrUnsupported
			}
		}
		if d := Diagnostics(t.Context(), s.ociRuntime); d.State != "stopped" || d.LANDiscovery {
			t.Fatal(d)
		}
		if err := s.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOCIHealthAndSelection(t *testing.T) {
	s := simulateOCI(t, runtime.GOOS)
	for _, name := range []string{"", "docker", NativeBackend(runtime.GOOS)} {
		r, e := ResolveRuntime(s.client, name)
		if e != nil || IsDocker(r.Info().Backend) != IsDocker(name) {
			t.Fatal(name, e)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || r.URL.Path != "/api/config" {
			t.Error("expected authenticated config")
		}
		fmt.Fprint(w, `{"safe_mode":false,"recovery_mode":false,"version":"fixture"}`)
	}))
	defer srv.Close()
	s.client.base = srv.URL
	s.client.setToken(rand.Text())
	h, err := s.Health(t.Context())
	if err != nil || h.Version != "fixture" {
		t.Fatal("health", err)
	}
}
