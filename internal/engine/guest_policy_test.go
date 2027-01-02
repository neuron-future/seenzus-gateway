package engine

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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

func TestWSLInteropPolicy(t *testing.T) {
	const run = "d:0:/run\x00"
	const dir = run + "d:0:/run/WSL\x00"
	const initSocket = "s:0:7_interop:\x00"
	const alias = "l:0:1_interop:/run/WSL/7_interop\x00"
	const initStatus = "Name:\tinit-systemd(se\nPPid:\t1\nUid:\t0\t0\t0\t0"
	for _, tc := range []struct {
		name, probe, status string
		allow               bool
	}{
		{"shared WSLInterop enabled", dir, "", true},
		{"shared WSLInterop-late enabled", run, "", true},
		{"systemd init control", dir + alias + initSocket, initStatus, true},
		{"reverse listing", dir + initSocket + alias, initStatus, true},
		{"interop enabled in config", dir, "", false},
		{"automounted drive", dir, "", false},
		{"WSL_INTEROP set", "exposed", "", false},
		{"session socket without environment", dir + "s:0:43_interop:\x00", "", false},
		{"additional relay", dir + initSocket + alias + "s:0:43_interop:\x00", initStatus, false},
		{"foreign alias", dir + initSocket + "l:0:1_interop:/tmp/socket\x00", initStatus, false},
		{"relay disguised as init", dir + initSocket + alias, "Name:\tRelay(12)\nPPid:\t1\nUid:\t0\t0\t0\t0", false},
		{"unowned socket", dir + "s:1000:7_interop:\x00" + alias, initStatus, false},
		{"empty receipt", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := simulateOCI(t, "windows")
			s.run = func(ctx context.Context, bin string, args ...string) (string, error) {
				switch args[7] {
				case "/usr/bin/test":
					// The old negative existence test exits 1 for the VM registration.
					if tc.name == "shared WSLInterop enabled" {
						return "", errWSLPolicy
					}
					return "", nil
				case "/bin/sh":
					if args[3] != "gateway" || !strings.Contains(args[9], "WSL_INTEROP") || !strings.Contains(args[9], "/run/WSL") {
						t.Fatal("missing guest interop checks")
					}
					return tc.probe, nil
				case "/usr/bin/cat":
					switch args[8] {
					case "/proc/7/status":
						return tc.status, nil
					case "/etc/wsl.conf":
						if tc.name == "interop enabled in config" {
							return strings.Replace(wslPolicy, "[interop]\nenabled=false", "[interop]\nenabled=true", 1), nil
						}
					case "/proc/self/mountinfo":
						if tc.name == "automounted drive" {
							return s.mountInfo() + "\n50 40 0:5 / /mnt/c rw - drvfs C: rw,metadata", nil
						}
					}
				case "/usr/bin/mount", "/usr/bin/podman":
					if !tc.allow {
						t.Fatal("continued past unsafe guest")
					}
				}
				return s.command(ctx, bin, args...)
			}
			err := s.Preflight(t.Context())
			if tc.allow && err != nil || !tc.allow && !errors.Is(err, errWSLPolicy) {
				t.Fatal("unexpected preflight result", err)
			}
		})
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
	for _, bad := range []string{"/bin/sh", "/etc/wsl.conf", "/proc/self/mountinfo"} {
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
