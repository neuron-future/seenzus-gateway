package engine

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func (s *simulatedOCI) vm(status string) string {
	data, e := os.ReadFile(s.limaPath())
	if e != nil {
		s.t.Fatal(e)
	}
	out, e := json.Marshal(map[string]any{"name": s.guestName(), "dir": filepath.Dir(s.limaPath()), "vmType": "vz", "status": status, "config": json.RawMessage(data)})
	if e != nil {
		s.t.Fatal(e)
	}
	return string(out)
}

func TestR1LimaCreation(t *testing.T) {
	s := simulateOCI(t, "darwin")
	s.limaHome = filepath.Join(t.TempDir(), "dedicated")
	want, e := s.limaSpec(false)
	if e != nil {
		t.Fatal(e)
	}
	created := false
	s.run = func(_ context.Context, bin string, a ...string) (string, error) {
		if bin != "/usr/bin/env" || a[0] != "LIMA_HOME="+s.limaHome || a[1] != s.bin("limactl") {
			t.Fatal("unscoped Lima")
		}
		switch a[2] {
		case "create":
			if created || a[3] != "--tty=false" || a[4] != "--name="+s.guestName() || filepath.Dir(a[5]) != s.limaHome {
				t.Fatal("unexpected creation")
			}
			data, err := os.ReadFile(a[5])
			if err != nil || !bytes.Equal(data, want) || os.Mkdir(filepath.Dir(s.limaPath()), 0700) != nil {
				t.Fatal("unexpected initial configuration")
			}
			created = true
			return "", nil
		case "list":
			if !slices.Equal(a[3:], []string{"--format", "json"}) {
				t.Fatal("effective configuration required")
			}
			return s.vm("Stopped"), nil
		}
		t.Fatal("unexpected Lima action")
		return "", errors.ErrUnsupported
	}
	for range 2 {
		if e := s.installLima(t.Context()); e != nil || !created {
			t.Fatal("creation or replay failed", e)
		}
	}
}

func TestR1LimaIsolation(t *testing.T) {
	s := simulateOCI(t, "darwin")
	t.Setenv("LIMA_HOME", t.TempDir())
	if e := s.installLima(t.Context()); e != nil {
		t.Fatal(e)
	}
	for _, bad := range []string{"owner", "_config/default.yaml", "_config/override.yaml", s.guestName() + "/lima.yaml"} {
		x := simulateOCI(t, "darwin")
		p := filepath.Join(x.limaHome, bad)
		if os.MkdirAll(filepath.Dir(p), 0700) != nil || os.WriteFile(p, []byte("{}"), 0600) != nil {
			t.Fatal("fixture")
		}
		if x.installLima(t.Context()) == nil || len(x.commands) != 0 {
			t.Fatal("accepted unrelated instance or global config", bad)
		}
	}
	for _, change := range [][2]string{{"szbridge0", "shared"}, {"virtiofs", "9p"}, {"127.0.0.1", "0.0.0.0"}, {engineShare, "/home"}, {s.guestName(), "other"}} {
		if e := s.writeLimaSpec(true); e != nil {
			t.Fatal(e)
		}
		s.run = func(context.Context, string, ...string) (string, error) {
			return strings.ReplaceAll(s.vm("Running"), change[0], change[1]), nil
		}
		if _, e := s.limaRunning(t.Context()); e == nil {
			t.Fatal("accepted different effective configuration", change)
		}
	}
}

func TestR1BridgePeerAndFallback(t *testing.T) {
	line := "0 " + bridgeBinary + " --vmnet-mode=bridged --vmnet-interface=en0 " + bridgeSocket
	active := func(iface string) bool { return iface == "en0" }
	if !bridgePeer(line, active) {
		t.Fatal("authorized bridge")
	}
	for _, bad := range []string{strings.Replace(line, "=bridged", "=shared", 1), strings.Replace(line, "en0", "en1", 1), "1" + line, line + " --vmnet-mode=shared", strings.Replace(line, bridgeBinary, "/tmp/helper", 1)} {
		if bridgePeer(bad, active) {
			t.Fatal("unverified socket")
		}
	}
	for _, authorized := range []bool{false, true} {
		s := simulateOCI(t, "darwin")
		s.authorized = authorized
		if e := s.writeLimaSpec(true); e != nil {
			t.Fatal(e)
		}
		status := "Stopped"
		starts := 0
		s.run = func(ctx context.Context, bin string, a ...string) (string, error) {
			if bin != "/usr/bin/env" || a[0] != "LIMA_HOME="+s.limaHome || a[1] != s.bin("limactl") {
				t.Fatal("unscoped invocation")
			}
			switch a[2] {
			case "list":
				return s.vm(status), nil
			case "start":
				starts++
				bridged, e := s.diskBridge()
				if e != nil {
					t.Fatal(e)
				}
				if bridged {
					return "", errors.New("socket disappeared")
				}
				status = "Running"
				return "", nil
			}
			return s.command(ctx, bin, a...)
		}
		if e := s.Start(t.Context()); e != nil {
			t.Fatal(e)
		}
		if info := Diagnostics(t.Context(), s.ociRuntime); !s.running || info.LANDiscovery || !info.ManualIP || !info.VendorCloud || authorized != (starts == 2) {
			t.Fatal(info, starts)
		}
	}
}

func (s *simulatedOCI) mountInfo() string {
	src := strings.NewReplacer("\\", "\\134", " ", "\\040").Replace(s.Launch().EngineDir)
	return "41 20 0:9 / " + engineShare + " rw,nosuid,nodev - 9p drvfs rw,trans=virtio,aname=drvfs;path=" + src + ";metadata"
}

const wslRunDir = "d:0:/run\x00d:0:/run/WSL\x00"
const wslPID1 = "Name:\tinit(seenzus)\nPid:\t1\nPPid:\t0\nUid:\t0\t0\t0\t0\n"
const wslSystemd = "Name:\tinit-systemd(se\nPid:\t7\nPPid:\t1\nUid:\t0\t0\t0\t0\n"
const wslControl = "s:0:1_interop:\x00"

func TestWSLInteropPolicy(t *testing.T) {
	const socket = "s:0:7_interop:\x00"
	const alias = "l:0:1_interop:/run/WSL/7_interop\x00"
	for _, tc := range []struct {
		name, status, entries string
		allow                 bool
	}{
		{"shared WSLInterop enabled PID 1", wslPID1, wslControl, true},
		{"shared WSLInterop-late enabled systemd", wslSystemd, alias + socket, true},
		{"reverse listing", wslSystemd, socket + alias, true},
		{"interop enabled in config", wslPID1, wslControl, false},
		{"automounted drive", wslPID1, wslControl, false},
		{"WSL_INTEROP set", wslPID1, wslControl, false},
		{"missing control", wslPID1, "", false},
		{"extra relay PID 1", wslPID1, wslControl + socket, false},
		{"additional relay", wslSystemd, socket + alias + "s:0:43_interop:\x00", false},
		{"foreign alias", wslSystemd, socket + "l:0:1_interop:/tmp/socket\x00", false},
		{"relay disguised as init", strings.Replace(wslSystemd, "init-systemd(se", "Relay(12)", 1), socket + alias, false},
		{"unowned socket", wslSystemd, "s:1000:7_interop:\x00" + alias, false},
		{"PID 1 regular file", wslPID1, "f:0:1_interop:\x00", false},
		{"wrong PID", strings.Replace(wslSystemd, "Pid:\t7", "Pid:\t8", 1), socket + alias, false},
		{"wrong parent", strings.Replace(wslPID1, "PPid:\t0", "PPid:\t1", 1), wslControl, false},
		{"wrong UID", strings.Replace(wslPID1, "Uid:\t0", "Uid:\t1000", 1), wslControl, false},
		{"missing status", "", wslControl, false},
		{"empty receipt", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := simulateOCI(t, "windows")
			probes := 0
			s.run = func(ctx context.Context, bin string, args ...string) (string, error) {
				switch args[7] {
				case "/bin/sh":
					probes++
					if args[3] != "gateway" || probes > 1 {
						t.Fatal("expected one gateway probe")
					}
					conf := wslPolicy
					switch tc.name {
					case "interop enabled in config":
						conf = strings.Replace(conf, "[interop]\nenabled=false", "[interop]\nenabled=true", 1)
					case "WSL_INTEROP set":
						return "exposed", nil
					case "empty receipt":
						return "", nil
					}
					return conf + "\n\x00" + tc.status + "\x00" + wslRunDir + tc.entries, nil
				case "/usr/bin/cat":
					if args[8] != "/proc/self/mountinfo" {
						t.Fatal("configuration and init identity must be read in the probe session")
					}
					if tc.name == "automounted drive" {
						return s.mountInfo() + "\n50 40 0:5 / /mnt/c rw - drvfs C: rw,metadata", nil
					}
				case "/usr/bin/mount", "/usr/bin/podman":
					if !tc.allow {
						t.Fatal("continued past unsafe guest")
					}
				}
				return s.command(ctx, bin, args...)
			}
			err := s.Preflight(t.Context())
			if probes != 1 || tc.allow && err != nil || !tc.allow && !errors.Is(err, errWSLPolicy) {
				t.Fatal("unexpected preflight result", err)
			}
		})
	}
}

func TestWSLProbeEvidence(t *testing.T) {
	for _, tc := range []struct {
		name          string
		user, machine uint64
		failure       error
		want          string
	}{
		{"stale enabled init session masked by distro", 14, 7, nil, "runtime_wsl_probe"},
		{"stale enabled init session masked by host", 15, 6, nil, "runtime_wsl_probe"},
		{"drive capability masked", 11, 7, nil, "runtime_wsl_probe"},
		{"host drive capability masked", 15, 3, nil, "runtime_wsl_probe"},
		{"find or proc unavailable", 15, 7, errors.New("private diagnostic"), "runtime_wsl_probe"},
		{"cancelled", 15, 7, context.Canceled, "runtime_wsl_mount_cancelled"},
		{"timeout", 15, 7, context.DeadlineExceeded, "runtime_wsl_mount_timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := simulateOCI(t, "windows")
			s.guardWSL = func(_, _ string, probe func(uint64, uint64) error) error {
				return probe(tc.user, tc.machine)
			}
			s.run = func(ctx context.Context, bin string, args ...string) (string, error) {
				if slices.Contains(args, "/bin/sh") && tc.failure != nil {
					return "", tc.failure
				}
				// With a masked session, even a live interop-enabled init
				// looks like the normal fixture after wsl.conf is restored.
				return s.command(ctx, bin, args...)
			}
			err := s.Preflight(t.Context())
			var fault *config.Fault
			if !errors.As(err, &fault) || fault.Code != tc.want || strings.Contains(err.Error(), "private diagnostic") {
				t.Fatalf("unexpected probe result %v", err)
			}
			if (tc.failure == context.Canceled || tc.failure == context.DeadlineExceeded) && !errors.Is(err, tc.failure) {
				t.Fatal("lost context identity")
			}
		})
	}
}

func TestWSLProbeRegistrationChange(t *testing.T) {
	for _, stable := range []bool{false, true} {
		s := simulateOCI(t, "windows")
		calls := 0
		s.guardWSL = func(_, _ string, probe func(uint64, uint64) error) error {
			calls++
			if err := probe(15, 7); err != nil {
				return err
			}
			if calls == 2 && stable {
				return nil
			}
			return errWSLFlagsChanged
		}
		err := s.Preflight(t.Context())
		if calls != 2 || stable && err != nil || !stable && !errors.Is(err, errWSLProbe) {
			t.Fatal("unexpected result after a registration change", calls, err)
		}
	}
}

func TestWSLProbeScript(t *testing.T) {
	sh := "/bin/sh"
	switch runtime.GOOS {
	case "windows":
		sh = "C:/Program Files/Git/bin/sh.exe"
		if _, err := os.Stat(sh); os.IsNotExist(err) {
			t.Skip("Git for Windows shell not installed")
		}
	case "linux":
	default:
		t.Skip("requires GNU find")
	}
	// Redirect file lookups into the fixture. Keep absolute symlink targets
	// and have find print the guest paths so its stdout goes straight to Go.
	script := strings.NewReplacer("/etc/", "etc/", "/proc/", "proc/",
		" /run", " run", "'/run", "'run", ":%p", ":/%p").Replace(wslInteropProbe)
	if os.Geteuid() != 0 {
		// Model root ownership without requiring elevation on the test host.
		script = strings.ReplaceAll(script, "%U", "0")
	}
	dir := t.TempDir()
	write := func(name, value string) {
		t.Helper()
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	socket := func(name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, "run/WSL"), 0700); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "windows" {
			// MSYS find needs an MSYS socket, not a native Windows AF_UNIX file.
			cmd := exec.CommandContext(t.Context(), sh, "-c", `/usr/bin/perl -MSocket -e '
				socket(S, AF_UNIX, SOCK_STREAM, 0) or die $!;
				bind(S, sockaddr_un($ARGV[0])) or die $!;' "$1"`, "sh", name)
			cmd.Dir, cmd.Env = dir, []string{"LC_ALL=C"}
			config.HideWindow(cmd)
			if err := cmd.Run(); err != nil {
				t.Fatal(err)
			}
			return
		}
		l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, name), Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
	}
	run := func(env ...string) (string, error) {
		cmd := exec.CommandContext(t.Context(), sh, "-c", script)
		cmd.Dir = dir
		cmd.Env = append([]string{"LC_ALL=C"}, env...)
		config.HideWindow(cmd)
		out, err := cmd.Output()
		return string(out), err
	}
	for _, value := range []string{"", "private diagnostic"} {
		if out, err := run("WSL_INTEROP=" + value); err != nil || strings.TrimSpace(out) != "exposed" {
			t.Fatal("environment not detected or leaked", err)
		}
	}
	write("etc/wsl.conf", wslPolicy+"\n")
	if _, err := run(); err == nil {
		t.Fatal("missing proc status accepted")
	}
	write("proc/1/status", wslPID1)
	if _, err := run(); err == nil {
		t.Fatal("failed directory scan accepted")
	}
	socket("run/WSL/1_interop")
	write("run/other/2_interop", "")
	out, err := run()
	if err != nil || !validWSLProbe(out) {
		t.Fatalf("invalid PID 1 receipt: %q, %v", out, err)
	}
	socket("run/WSL/43_interop")
	if out, err := run(); err != nil || !strings.Contains(out, ":43_interop:\x00") || validWSLProbe(out) {
		t.Fatal("relay omitted", err)
	}
	dir = t.TempDir()
	write("etc/wsl.conf", wslPolicy+"\n")
	write("proc/7/status", wslSystemd)
	socket("run/WSL/7_interop")
	link := exec.CommandContext(t.Context(), sh, "-c", "/usr/bin/ln -s /run/WSL/7_interop run/WSL/1_interop")
	link.Dir, link.Env = dir, []string{"MSYS=winsymlinks:sys"}
	config.HideWindow(link)
	if err := link.Run(); err != nil {
		t.Fatal(err)
	}
	out, err = run()
	if err != nil || !validWSLProbe(out) {
		t.Fatalf("invalid systemd receipt: %q, %v", out, err)
	}
	socket("run/WSL/43_interop")
	if out, err := run(); err != nil || !strings.Contains(out, ":43_interop:\x00") || validWSLProbe(out) {
		t.Fatal("systemd relay omitted or accepted", err)
	}
}

func TestWSLFirstMount(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wantCalls int
		wantError bool
	}{
		{"transient", 2, false},
		{"lost receipt", 1, false},
		{"delayed visibility", 1, false},
		{"persistent", 2, true},
		{"missing after retry", 2, true},
		{"unsafe", 1, true},
		{"cancelled", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := simulateOCI(t, "windows")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls, probes := 0, 0
			s.run = func(ctx context.Context, bin string, args ...string) (string, error) {
				switch {
				case slices.Contains(args, "/usr/bin/mount"):
					calls++
					if tc.name == "cancelled" {
						cancel()
					}
					if tc.name == "delayed visibility" || (tc.name == "transient" || tc.name == "missing after retry") && calls == 2 {
						return "", nil
					}
					return "", errors.New("mount failed")
				case slices.Contains(args, "/usr/bin/realpath"):
					return engineShare, nil
				case slices.Contains(args, "/proc/self/mountinfo"):
					probes++
					if calls == 0 || tc.name == "persistent" || tc.name == "missing after retry" || tc.name == "transient" && calls < 2 || tc.name == "delayed visibility" && probes == 2 {
						return "1 2 0:1 / / rw - ext4 /dev/sda rw", nil
					}
					if tc.name == "unsafe" {
						return strings.Replace(s.mountInfo(), ",nodev", "", 1), nil
					}
					return s.mountInfo(), nil
				}
				return s.command(ctx, bin, args...)
			}
			if err := s.Preflight(ctx); (err != nil) != tc.wantError || calls != tc.wantCalls {
				t.Fatalf("mount calls %d, preflight error %v", calls, err)
			}
		})
	}
}

func TestR1WindowsGuestScope(t *testing.T) {
	const gpu = "[gpu]\nenabled=false\n"
	if !strings.Contains(wslPolicy, gpu) {
		t.Fatal("GPU access must be explicitly disabled")
	}
	for _, policy := range []string{
		wslPolicy, "", strings.Replace(wslPolicy, gpu, "", 1),
		strings.Replace(wslPolicy, gpu, "[gpu]\nenabled=true\n", 1),
		strings.Replace(wslPolicy, "enabled=false", "enabled=true", 1),
		wslPolicy + "\n[interop]\nenabled=true",
	} {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		if tw.WriteHeader(&tar.Header{Name: "./etc/wsl.conf", Mode: 0644, Size: int64(len(policy))}) != nil {
			t.Fatal("header")
		}
		tw.Write([]byte(policy))
		tw.Close()
		if (checkRootFS(&b) == nil) != (policy == wslPolicy) {
			t.Fatal("rootfs policy")
		}
	}
	s := simulateOCI(t, "windows")
	raw := s.mountInfo()
	for _, bad := range []string{raw + "\n" + raw, raw + "\n50 40 0:5 / /mnt/c rw - drvfs C: rw,metadata", strings.Replace(raw, engineShare, "/mnt/c", 1), strings.ReplaceAll(raw, "engine", "private"), strings.Replace(raw, "metadata", "", 1), strings.Replace(raw, ";path=", ";path=other", 1)} {
		if _, e := mountScope(bad, s.Launch().EngineDir, nil, nil); e == nil {
			t.Fatal("unrestricted mount")
		}
	}
	const drivers = "42 20 0:11 / /usr/lib/wsl/drivers ro,nosuid,nodev - 9p drivers ro,aname=drivers;fmask=222;dmask=222,trans=fd"
	const lib = "43 20 0:12 / /usr/lib/wsl/lib ro,nosuid,nodev - 9p lib ro,aname=lib;fmask=222;dmask=222,trans=fd"
	if ok, err := mountScope(raw+"\n"+strings.Replace(lib, "9p lib", "9p none", 1), s.Launch().EngineDir, nil, nil); err != nil || !ok {
		t.Fatal("legacy system share", err)
	}
	for _, bad := range []string{
		strings.Replace(lib, " ro,", " rw,", 1), strings.Replace(lib, "lib ro,aname", "lib rw,aname", 1),
		strings.Replace(lib, "/usr/lib/wsl/lib", "/mnt/c", 1), strings.Replace(lib, "9p lib", "9p drvfs", 1),
		strings.Replace(lib, "aname=lib", "aname=drvfs;path=C:\\", 1),
		strings.Replace(drivers, " / ", " /subdir ", 1), strings.Replace(drivers, "9p drivers", "9p lib", 1),
	} {
		if _, err := mountScope(raw+"\n"+bad, s.Launch().EngineDir, nil, nil); err == nil {
			t.Fatal("unverified system share accepted", bad)
		}
	}
	mounted := false
	s.run = func(ctx context.Context, bin string, a ...string) (string, error) {
		if slices.Contains(a, "root") {
			want := []string{"--distribution", s.guestName(), "--user", "root", "--cd", "/", "--exec", "/usr/bin/mount", "-t", "drvfs", s.Launch().EngineDir, engineShare, "-o", "metadata,uid=1000,gid=1000,umask=077,nosuid,nodev"}
			if mounted || !slices.Equal(a, want) {
				t.Fatal("unexpected privileged guest command")
			}
			mounted = true
			return "", nil
		}
		if slices.Contains(a, "/usr/bin/realpath") {
			return engineShare, nil
		}
		if slices.Contains(a, "/proc/self/mountinfo") {
			table := "1 2 0:1 / / rw - ext4 /dev/sda rw\n" + drivers + "\n" + lib
			if mounted {
				table += "\n" + raw
			}
			return table, nil
		}
		return s.command(ctx, bin, a...)
	}
	if e := s.Preflight(t.Context()); e != nil || !mounted {
		t.Fatal(e)
	}
	for _, bad := range []string{"/bin/sh", "/proc/self/mountinfo"} {
		s.run = func(ctx context.Context, bin string, a ...string) (string, error) {
			if slices.Contains(a, bad) {
				return "", errors.New("unsafe guest")
			}
			return s.command(ctx, bin, a...)
		}
		if s.Start(t.Context()) == nil || s.created {
			t.Fatal(bad)
		}
	}
}

func TestR1SELinux(t *testing.T) {
	for _, active := range []bool{true, false} {
		s := simulateOCI(t, "linux")
		s.selinux = func() (bool, error) { return active, nil }
		if err := s.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		want := s.Launch().EngineDir + ":/config:rw"
		if active {
			want += ",Z"
		}
		if !slices.ContainsFunc(s.commands, func(c []string) bool { return slices.Contains(c, "--detach") && slices.Contains(c, want) }) {
			t.Fatal("incorrect private label")
		}
	}
	s := simulateOCI(t, "linux")
	s.selinux = func() (bool, error) { return false, os.ErrPermission }
	if s.Start(t.Context()) == nil || s.created {
		t.Fatal("unknown enforcement")
	}
}
