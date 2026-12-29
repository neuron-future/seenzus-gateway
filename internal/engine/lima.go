package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const bridgeBinary = "/opt/socket_vmnet/bin/socket_vmnet"

var nicName = regexp.MustCompile("^en[0-9]+$")

// Only the root peer of the configured socket can attest its live mode.
// A socket file, process name, DHCP lease or interface alone is insufficient.
func bridgePeer(line string, up func(string) bool) bool {
	p := strings.Fields(line)
	if len(p) != 5 || p[0] != "0" || p[1] != bridgeBinary || p[2] != "--vmnet-mode=bridged" || p[4] != bridgeSocket {
		return false
	}
	nic, ok := strings.CutPrefix(p[3], "--vmnet-interface=")
	return ok && nicName.MatchString(nic) && up(nic)
}

var errLimaIdentity = errors.New("unverified Lima instance or configuration")

func (r *ociRuntime) limaPath() string { return filepath.Join(r.limaHome, r.guestName(), "lima.yaml") }

// Never claim an existing, markerless directory. A crash before publication
// leaves only an unreferenced private staging directory, never a half-home.
func publishLimaHome(home, owner string) error {
	parent := filepath.Dir(home)
	stage, e := os.MkdirTemp(parent, ".szgw-init-")
	if e != nil {
		return e
	}
	record := filepath.Join(stage, "owner")
	defer os.Remove(stage)
	defer os.Remove(record)
	f, e := os.OpenFile(record, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if e != nil {
		return e
	}
	if _, e = f.WriteString(owner); e == nil {
		e = f.Sync()
	}
	if closeErr := f.Close(); e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	if e = syncLimaDir(stage); e != nil {
		return e
	}
	if e = publishHomeExclusive(stage, home); e != nil {
		return e
	}
	return syncLimaDir(parent)
}

func (r *ociRuntime) checkLimaHome(create bool) error {
	if !filepath.IsAbs(r.limaHome) || !safeRuntimePath(filepath.Dir(r.limaHome), true) {
		return errLimaIdentity
	}
	owner := filepath.Join(r.limaHome, "owner")
	expected := r.client.Project() + "\n" + r.bundle + "\n" + r.client.Root
	if create {
		if _, err := os.Lstat(r.limaHome); errors.Is(err, os.ErrNotExist) {
			if err = publishLimaHome(r.limaHome, expected); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
		} else if err != nil {
			return err
		}
	}
	st, e := os.Lstat(r.limaHome)
	if e != nil || !st.IsDir() || runtimeLink(st) || !ownedLimaDir(st) {
		return errLimaIdentity
	}
	data, e := config.ReadManagedFile(owner)
	if e != nil || string(data) != expected {
		return errLimaIdentity
	}
	base := filepath.Join(r.limaHome, "_config")
	if st, e = os.Lstat(base); e == nil {
		if !st.IsDir() || runtimeLink(st) {
			return errLimaIdentity
		}
		for _, name := range []string{"default.yaml", "override.yaml", "default.yml", "override.yml"} {
			if _, e = os.Lstat(filepath.Join(base, name)); !errors.Is(e, os.ErrNotExist) {
				return errLimaIdentity
			}
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return errLimaIdentity
	}
	return nil
}

func (r *ociRuntime) lima(ctx context.Context, args ...string) (string, error) {
	if e := r.checkLimaHome(false); e != nil {
		return "", e
	}
	return r.run(ctx, "/usr/bin/env", append([]string{"LIMA_HOME=" + r.limaHome, r.bin("limactl")}, args...)...)
}

func (r *ociRuntime) diskBridge() (bool, error) {
	st, err := os.Lstat(filepath.Dir(r.limaPath()))
	if err != nil || !st.IsDir() || runtimeLink(st) || !ownedLimaDir(st) {
		return false, errLimaIdentity
	}
	raw, err := config.ReadManagedFile(r.limaPath())
	if err != nil {
		return false, errLimaIdentity
	}
	for _, mode := range []bool{false, true} {
		expected, e := r.limaSpec(mode)
		if e == nil && bytes.Equal(raw, expected) {
			return mode, nil
		}
	}
	return false, errLimaIdentity
}

// Only replace a newly created instance's generated YAML, or a verified
// stopped instance's own configuration. Lima accepts JSON as YAML.
func (r *ociRuntime) writeLimaSpec(bridge bool) error {
	data, e := r.limaSpec(bridge)
	if e != nil {
		return e
	}
	path := r.limaPath()
	st, e := os.Lstat(filepath.Dir(path))
	if e != nil || !st.IsDir() || runtimeLink(st) || !ownedLimaDir(st) {
		return errLimaIdentity
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".spec-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(data); e == nil {
		e = f.Sync()
	}
	if closeErr := f.Close(); e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}

func (r *ociRuntime) installLima(ctx context.Context) error {
	if e := r.checkLimaHome(true); e != nil {
		return e
	}
	data, e := r.limaSpec(false)
	if e != nil {
		return e
	}
	cfg, e := config.Load(r.client.Root)
	if e != nil || r.personalRoot && cfg.InstallID == "" {
		return errLimaIdentity
	}
	// The installation lock serializes creation. Publish intent only after
	// proving the target absent, before Lima can create its empty directory.
	type creation struct {
		InstallID, Home, Name, Bundle string
		Spec                          [32]byte
	}
	want := creation{cfg.InstallID, r.limaHome, r.guestName(), r.bundle, sha256.Sum256(data)}
	journal := filepath.Join(r.limaHome, ".install")
	const name = "creating.json"
	if _, err := os.Lstat(journal); err == nil {
		if !safeRuntimePath(journal, true) {
			return errLimaIdentity
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var pending creation
	e = config.ReadPrivate(journal, name, &pending)
	retry := e == nil
	if retry && pending != want || !retry && !errors.Is(e, os.ErrNotExist) {
		return errLimaIdentity
	}
	finish := func() error {
		if _, err := r.limaRunning(ctx); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(journal, "private", name)); err != nil {
			return err
		}
		return config.SyncPrivate(journal)
	}
	dir := filepath.Dir(r.limaPath())
	if st, err := os.Lstat(dir); err == nil {
		if !retry {
			_, e = r.limaRunning(ctx)
			return e
		}
		if !st.IsDir() || runtimeLink(st) || !ownedLimaDir(st) {
			return errLimaIdentity
		}
		path := r.limaPath()
		if info, err := os.Lstat(path); err == nil {
			if !info.Mode().IsRegular() || runtimeLink(info) || !ownedLimaFile(info) || info.Size() > int64(len(data)) {
				return errLimaIdentity
			}
			raw, err := config.ReadManagedFile(path)
			if err != nil || !bytes.HasPrefix(data, raw) {
				return errLimaIdentity
			}
			if len(raw) == len(data) {
				return finish()
			}
			// A matching creation journal and a sole, truncated copy of our
			// input identify a failed write. Never clear other Lima state.
			files, err := os.ReadDir(dir)
			if err != nil || len(files) != 1 || files[0].Name() != "lima.yaml" {
				return errLimaIdentity
			}
			current, err := os.Lstat(path)
			if err != nil || !os.SameFile(info, current) || current.Size() != int64(len(raw)) || os.Remove(path) != nil {
				return errLimaIdentity
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return errLimaIdentity
		}
		// Let Lima recreate it so it also initializes its version and driver.
		if err = os.Remove(dir); err != nil {
			return errLimaIdentity
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if !retry {
		if e = os.MkdirAll(journal, 0700); e != nil || !safeRuntimePath(journal, true) {
			return errLimaIdentity
		}
		if e = config.WritePrivate(journal, name, want); e != nil {
			return e
		}
	}
	f, e := os.CreateTemp(r.limaHome, "launch-*.yaml")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(data)
	if err := f.Close(); e != nil || err != nil {
		return errLimaIdentity
	}
	if _, e = r.lima(ctx, "create", "--tty=false", "--name="+r.guestName(), f.Name()); e != nil {
		return e
	}
	if e = r.writeLimaSpec(false); e != nil {
		return e
	}
	return finish()
}

type limaInstance struct {
	Name, Dir, Status, VMType string
	Config                    struct {
		VMType, MountType string
		Images            []struct{ Location string }
		Mounts            []struct {
			Location, MountPoint string
			Writable             bool
		}
		Networks []struct {
			Socket, Interface, Lima string
			VZNAT                   bool
		}
		PortForwards []struct {
			GuestIP, HostIP, GuestSocket, HostSocket, Proto string
			GuestPort, HostPort                             int
			GuestPortRange, HostPortRange                   [2]int
			Ignore, Reverse                                 bool
		}
	}
}

func (r *ociRuntime) matchesLima(v limaInstance, bridge bool) bool {
	c := v.Config
	if v.Name != r.guestName() || v.Dir != filepath.Dir(r.limaPath()) || v.VMType != "vz" || c.VMType != "vz" || c.MountType != "virtiofs" || len(c.Images) != 1 || c.Images[0].Location != filepath.Join(RuntimeDir(r.client.Root, r.bundle), "base.img") || len(c.Mounts) != 1 || len(c.PortForwards) != 2 || len(c.Networks) > 1 || bridge != (len(c.Networks) == 1) {
		return false
	}
	m := c.Mounts[0]
	if m.Location != r.Launch().EngineDir || m.MountPoint != "/mnt/seenzus-engine" || !m.Writable {
		return false
	}
	if bridge {
		n := c.Networks[0]
		if n.Socket != bridgeSocket || n.Interface != "szbridge0" || n.Lima != "" || n.VZNAT {
			return false
		}
	}
	port := r.client.EnginePort
	a, b := c.PortForwards[0], c.PortForwards[1]
	one := func(p int, span [2]int) bool {
		return (p == port || p == 0 && span == [2]int{port, port}) && (span == [2]int{} || span == [2]int{port, port})
	}
	return a.HostIP == "127.0.0.1" && a.GuestIP == "127.0.0.1" && one(a.HostPort, a.HostPortRange) && one(a.GuestPort, a.GuestPortRange) && a.Proto == "tcp" && !a.Ignore && !a.Reverse && a.HostSocket == "" && a.GuestSocket == "" && b.Ignore && b.GuestPortRange == [2]int{1, 65535}
}

func (r *ociRuntime) limaRunning(ctx context.Context) (bool, error) {
	bridge, e := r.diskBridge()
	if e != nil {
		return false, e
	}
	out, e := r.lima(ctx, "list", "--format", "json")
	if e != nil {
		return false, e
	}
	var vm limaInstance
	if json.Unmarshal([]byte(out), &vm) != nil || !r.matchesLima(vm, bridge) || vm.Status != "Running" && vm.Status != "Stopped" {
		return false, errLimaIdentity
	}
	return vm.Status == "Running", nil
}

func (r *ociRuntime) startLima(ctx context.Context) error {
	running, e := r.limaRunning(ctx)
	if e != nil {
		return e
	}
	if !running {
		bridge := r.bridgeAllowed()
		start := func(mode bool) error {
			if err := r.writeLimaSpec(mode); err != nil {
				return err
			}
			if active, err := r.limaRunning(ctx); err != nil || active {
				return errLimaIdentity
			}
			_, err := r.lima(ctx, "start", "--tty=false", r.guestName())
			return err
		}
		if e = start(bridge); e != nil {
			if !bridge || ctx.Err() != nil {
				return e
			}
			if active, err := r.limaRunning(ctx); err != nil || active {
				return e
			}
			if e = start(false); e != nil {
				return e
			}
		}
		if active, err := r.limaRunning(ctx); err != nil || !active {
			return errLimaIdentity
		}
	}
	r.refreshBridge(ctx)
	return nil
}
