package seenzus

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

const machineRootTest = "/var/lib/seenzus-gateway"

func TestOriginPolicyPermissions(t *testing.T) {
	const data = "https://lab.example.test lab\n"
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []string{"missing", "valid", "wrong-owner", "writable-dir", "wrong-dir-owner", "symlink-dir", "symlink", "hardlink", "directory", "fifo", "mode", "oversize"} {
		t.Run(tc, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "etc")
			check(os.Mkdir(dir, 0755))
			path := filepath.Join(dir, originsFile)
			if tc != "missing" && tc != "directory" && tc != "fifo" {
				check(os.WriteFile(path, []byte(data), 0600))
			}
			switch tc {
			case "wrong-owner", "wrong-dir-owner":
				if os.Geteuid() != 0 {
					t.Skip("requires chown")
				}
				if tc == "wrong-dir-owner" {
					path = dir
				}
				check(os.Chown(path, 65534, -1))
			case "writable-dir":
				check(os.Chmod(dir, 0775))
			case "symlink-dir":
				check(os.Rename(dir, dir+".old"))
				check(os.Symlink(dir+".old", dir))
			case "symlink":
				check(os.Rename(path, path+".old"))
				check(os.Symlink(path+".old", path))
			case "hardlink":
				check(os.Link(path, path+".copy"))
			case "directory":
				check(os.Mkdir(path, 0700))
			case "fifo":
				check(unix.Mkfifo(path, 0600))
			case "mode":
				check(os.Chmod(path, 0640))
			case "oversize":
				check(os.WriteFile(path, []byte(data+strings.Repeat("\n", 16384)), 0600))
			}
			got := readOrigins(root)
			if tc == "valid" && os.Geteuid() == 0 {
				if got["https://lab.example.test:443"] != "lab" {
					t.Fatal("valid policy missing")
				}
			} else if len(got) != 0 {
				t.Fatal("unsafe policy active")
			}
		})
	}
}

// The isolated runner mounts a tmpfs at /dir/etc and bind-mounts the policy
// file under /file/etc. Require EXDEV even if mode checks would also fail.
func TestOriginMountBoundary(t *testing.T) {
	if os.Getenv("TEST_MACHINE_ORIGIN_MOUNTS") != "1" {
		t.Skip("requires isolated directory and file mount fixtures")
	}
	for _, tc := range []struct {
		root, dir, name string
		flags           uint64
	}{
		{"/dir", "/dir", "etc", unix.O_RDONLY | unix.O_DIRECTORY},
		{"/file", "/file/etc", originsFile, unix.O_RDONLY},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(tc.root, "etc", originsFile))
			if err != nil || parseOrigins(string(data))["https://lab.example.test:443"] != "lab" {
				t.Fatal("missing synthetic policy", err)
			}
			if len(readOrigins(tc.root)) != 0 {
				t.Fatal("mounted policy applied")
			}
			parent, err := unix.Open(tc.dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(parent)
			fd, err := openOriginChild(parent, tc.name, tc.flags)
			if err == nil {
				unix.Close(fd)
			}
			if err != unix.EXDEV {
				t.Fatalf("want EXDEV at mount boundary, got %v", err)
			}
		})
	}
}

// The isolated Linux runner supplies a synthetic /etc file. Never create or
// change the real machine policy from a test.
func TestOriginMachineStartup(t *testing.T) {
	if os.Getenv("TEST_MACHINE_ORIGIN_FIXTURE") != "1" {
		t.Skip("requires isolated Linux fixture")
	}
	for range 2 {
		c := New(machineRootTest, nil)
		if c.origins["https://lab.example.test:443"] != "lab" {
			t.Fatal("system policy not loaded")
		}
		args := object{"mode": "relay", "environment": "custom", "api_base": "https://lab.example.test/api/seenzus", "custom_environment": "lab"}
		if _, err := c.direct(t.Context(), Binding{}, args); err == nil {
			t.Fatal("caller supplied system label")
		}
		c.SetGateway(&fakeGateway{})
		t.Setenv("SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS", "lab")
		b := Binding{Source: "web_pair", Environment: "lab", WorldID: "world", SourceID: "source", BridgeID: "bridge", Broker: "wss://broker.example.test", Username: "test", Password: "fixture"}
		checkPairingCapabilities(t, c, b, true)
		if obj(c.presence(b, "offline")["capabilities"])["integration_pairing"] != nil {
			t.Fatal("advertised in offline will")
		}
	}
	if len(New(t.TempDir(), nil).origins) != 0 {
		t.Fatal("machine policy affected personal installation")
	}
}

func TestOriginOfflineWithoutPolicy(t *testing.T) {
	checkUnmappedMachinePresence(t, machineRootTest)
}
