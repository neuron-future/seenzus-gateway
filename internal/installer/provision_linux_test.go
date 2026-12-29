package installer

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Only the test executable in the empty chroot acts as systemd and Docker.
func init() {
	if os.Args[0] == "/usr/bin/docker" && os.Getenv("GATEWAY_TEST_CHROOT") == "1" {
		// The fresh installation has no running project services.
		if os.Args[1] == "ps" {
			os.Exit(0)
		}
		os.Exit(1)
	}
	if os.Args[0] == "/usr/bin/systemctl" && os.Getenv("GATEWAY_TEST_CHROOT") == "1" {
		if os.Args[1] == "show" && os.Args[2] == "--property=ActiveState,UnitFileState" {
			fmt.Println("ActiveState=inactive\nUnitFileState=disabled")
		} else if os.Args[1] == "show" {
			fmt.Println("LoadState=loaded\nFragmentPath=/etc/systemd/system/seenzus-gateway.service\nDropInPaths=")
		}
		os.Exit(0)
	}
}

// Run the real Linux system plan, lock, admission, initialization and stamp.
// Use CGO_ENABLED=0 so the empty chroot needs no loader or shared libraries.
func TestSystemProvisionedInstall(t *testing.T) {
	check := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must := func(err error) { t.Helper(); check(t, err) }
	if os.Geteuid() != 0 {
		t.Skip("requires an isolated Linux root for chroot")
	}
	exe, err := os.Executable()
	must(err)
	if os.Getenv("GATEWAY_TEST_CHROOT") != "1" {
		root := t.TempDir()
		for _, dir := range []string{"usr/bin", "var/lib", "etc/systemd/system", "dev", "proc/self", "tmp"} {
			must(os.MkdirAll(filepath.Join(root, dir), 0755))
		}
		binary, err := os.ReadFile(exe)
		must(err)
		must(os.WriteFile(root+"/probe", binary, 0755))
		must(os.Symlink("/probe", root+"/proc/self/exe"))
		must(os.Link(root+"/probe", root+"/usr/bin/systemctl"))
		must(os.Link(root+"/probe", root+"/usr/bin/docker"))
		must(os.WriteFile(root+"/dev/null", nil, 0600))
		cmd := exec.CommandContext(t.Context(), "/probe", "-test.run=^TestSystemProvisionedInstall$", "-test.v")
		cmd.SysProcAttr = &syscall.SysProcAttr{Chroot: root}
		cmd.Dir = "/"
		cmd.Env = []string{"GATEWAY_TEST_CHROOT=1", "PATH=/usr/bin", "SEENZUS_GATEWAY_LISTEN=127.0.0.1:19445"}
		out, err := cmd.CombinedOutput()
		if errors.Is(err, os.ErrNotExist) {
			t.Skip("rebuild the chroot probe with CGO_ENABLED=0")
		}
		t.Logf("%s", out)
		must(err)
		return
	}
	if exe != "/probe" || os.Args[0] != "/probe" {
		t.Fatal("missing isolated test root")
	}
	opts := Options{Scope: "system", Yes: true}
	p, err := prepare(opts)
	must(err)
	root := p.data
	owner, lan := root+"/local-owner.json", root+"/web-lan.json"
	const policy = `{"listen":"192.168.1.101:9792","certificate":"/etc/chain.pem","key":"/etc/key.pem"}`
	for _, scenario := range []string{
		"extra", "old-config", "old-private", "review-marker", "old-stamp",
		"changed-digest", "activated", "unknown-field", "link", "hardlink",
		"wide", "wrong-uid", "wide-root", "bad-policy", "duplicate", "relative-key",
		"lan-link", "lan-only", "existing-receipt", "uninstall", "fresh",
	} {
		t.Run(scenario, func(t *testing.T) {
			must := func(err error) { t.Helper(); check(t, err) }
			code, err := config.PrepareOwner(root)
			must(err)
			must(os.WriteFile(lan, []byte(policy), 0600))
			data, err := os.ReadFile(owner)
			must(err)
			options := opts
			switch scenario {
			case "extra":
				must(os.WriteFile(root+"/other", nil, 0600))
			case "old-config":
				must(os.WriteFile(root+"/config.json", []byte("{}"), 0600))
			case "old-stamp":
				must(os.WriteFile(root+"/config.json", []byte(`{"install_id":"old-device"}`), 0600))
				must(os.WriteFile(p.stamp(), []byte(digest([]byte(root+"\n"+p.binary))), 0600))
			case "old-private":
				must(os.Mkdir(root+"/private", 0700))
			case "review-marker":
				must(os.WriteFile(root+"/.seenzus-gateway-system-reviewed", []byte("reviewed-system-import-v1\n"), 0600))
			case "changed-digest":
				marker := []byte(`"Challenge": "`)
				i := bytes.Index(data, marker) + len(marker)
				data[i] = 'A' + data[i]%2
				must(os.WriteFile(owner, data, 0600))
			case "activated":
				must(os.WriteFile(owner, bytes.Replace(data, []byte(`"Install": ""`), []byte(`"Install": "used"`), 1), 0600))
			case "unknown-field":
				must(os.WriteFile(owner, append([]byte(`{"extra":0,`), data[1:]...), 0600))
			case "link", "lan-link":
				path := owner
				if scenario == "lan-link" {
					path = lan
				}
				must(os.Rename(path, "/"+scenario))
				must(os.Symlink("/"+scenario, path))
			case "hardlink":
				must(os.Link(owner, "/alias"))
			case "wide":
				must(os.Chmod(lan, 0644))
			case "wrong-uid":
				must(os.Chown(owner, 1, 1))
			case "wide-root":
				must(os.Chmod(root, 0755))
			case "bad-policy":
				must(os.WriteFile(lan, []byte("{}"), 0600))
			case "duplicate":
				must(os.WriteFile(lan, []byte(`{"listen":"0.0.0.0:80",`+policy[1:]), 0600))
			case "relative-key":
				must(os.WriteFile(lan, bytes.Replace([]byte(policy), []byte("/etc/key"), []byte("../key"), 1), 0600))
			case "lan-only":
				must(os.Rename(owner, "/saved-owner"))
			case "existing-receipt":
				must(os.WriteFile(p.state, nil, 0600))
				defer os.Remove(p.state)
			case "uninstall":
				options.Uninstall = true
			case "fresh":
				if config.ValidateSystemData(root) == nil {
					t.Fatal("daemon admitted a raw seed")
				}
			}
			_, err = Run(t.Context(), options)
			if scenario != "fresh" {
				if err == nil || scenario != "old-stamp" && p.ownsData() {
					t.Fatal("admitted invalid provisioning")
				}
				for _, name := range []string{p.binary, p.unit, root + "/.settings.lock"} {
					if _, e := os.Lstat(name); !errors.Is(e, os.ErrNotExist) {
						t.Fatal("unexpected installation output", name)
					}
				}
				must(os.Rename(root, "/rejected-"+scenario))
				return
			}
			must(err)
			must(config.ValidateSystemData(root))
			_, installed, err := p.load()
			must(err)
			claimed, pending, err := config.OwnerState(root)
			must(err)
			if !installed || !p.ownsData() || claimed || !pending {
				t.Fatal("incomplete first installation")
			}
			claim := func(c string) error {
				return config.AuthenticateOwner(root, "owner", "isolated fixture password", c, true)
			}
			if claim("") == nil || claim(code) != nil || claim(code) == nil {
				t.Fatal("expected one approved claim")
			}
		})
	}
}
