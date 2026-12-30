package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

type localRunner func(context.Context, string, ...string) (string, error)

func runLocal(ctx context.Context, bin string, args ...string) (string, error) {
	return runLocalInput(ctx, nil, bin, args...)
}

func runLocalInput(ctx context.Context, stdin io.Reader, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	// A guest helper may inherit the parent's output pipe after wsl.exe exits.
	if runtime.GOOS == "windows" {
		cmd.WaitDelay = time.Second
	}
	cmd.Stdin = stdin
	config.HideWindow(cmd)
	// Never inherit a remote Podman connection, Docker context or WSLENV.
	for _, key := range []string{"HOME", "USER", "LOGNAME", "LANG", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "SystemRoot", "LOCALAPPDATA", "USERPROFILE", "TEMP", "TMP"} {
		if v := os.Getenv(key); v != "" {
			cmd.Env = append(cmd.Env, key+"="+v)
		}
	}
	if runtime.GOOS != "windows" {
		cmd.Env = append(cmd.Env, "PATH="+filepath.Dir(bin)+":/usr/bin:/bin:/usr/sbin:/sbin")
	}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		// test(1) distinguishes a false predicate from execution errors.
		var exit *exec.ExitError
		if runtime.GOOS == "windows" && len(args) == 11 && args[7] == "/usr/bin/test" && args[8] == "!" && args[9] == "-e" &&
			args[10] == "/proc/sys/fs/binfmt_misc/WSLInterop" && errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", errWSLPolicy
		}
		return "", config.NewError(4, "runtime_command", "Local runtime command failed. Check the installed runtime and guest permissions.")
	}
	return strings.TrimSpace(string(out)), nil
}

func RuntimeDir(root, digest string) string { return filepath.Join(root, "runtime", digest) }
func (r *ociRuntime) bin(name string) string {
	return filepath.Join(RuntimeDir(r.client.Root, r.bundle), "bin", name)
}
func (r *ociRuntime) guestName() string {
	if r.platform == "darwin" {
		return "gw-" + r.bundle[:12]
	}
	return r.client.Project() + "-" + r.bundle[:12]
}

func (r *ociRuntime) guest(ctx context.Context, args ...string) (string, error) {
	switch r.platform {
	case "windows":
		bin, err := r.wsl()
		if err != nil {
			return "", err
		}
		return r.run(ctx, bin, append([]string{"--distribution", r.guestName(), "--user", "gateway", "--cd", "/", "--exec"}, args...)...)
	case "darwin":
		return r.lima(ctx, append([]string{"shell", "--workdir=/", "--", r.guestName()}, args...)...)
	}
	return "", errors.ErrUnsupported
}

func (r *ociRuntime) podman(ctx context.Context, args ...string) (string, error) {
	args = append([]string{"--remote=false"}, args...)
	if r.platform == "linux" {
		return r.run(ctx, r.bin("podman"), args...)
	}
	return r.guest(ctx, append([]string{"/usr/bin/podman"}, args...)...)
}

func (r *ociRuntime) mountPath() (string, error) {
	dir := r.Launch().EngineDir
	switch r.platform {
	case "darwin", "windows":
		dir = engineShare
	}
	if r.platform == "linux" && filepath.IsAbs(dir) && !strings.ContainsAny(strings.TrimPrefix(dir, filepath.VolumeName(dir)), ":\x00\r\n") {
		return dir, nil
	}
	if !strings.HasPrefix(dir, "/") || strings.ContainsAny(dir, ":\x00\r\n") || dir == "/" {
		return "", errors.New("invalid OCI configuration mount")
	}
	return dir, nil
}

// This socket must be provisioned by an administrator in a root-controlled
// directory specifically for bridged socket_vmnet. Never invoke sudo or
// infer authorization from the presence of a generic vmnet helper.
const bridgeSocket = "/var/run/seenzus/bridged.sock"

func (r *ociRuntime) guestRunning(ctx context.Context) (bool, error) {
	switch r.platform {
	case "darwin":
		return r.limaRunning(ctx)
	case "windows":
		ctx, cancel := context.WithTimeout(ctx, wslMountTimeout)
		defer cancel()
		bin, err := r.wsl()
		if err != nil {
			return false, err
		}
		raw, err := r.run(ctx, bin, "--list", "--running", "--quiet")
		if err != nil {
			return false, wslMountResult(ctx, err)
		}
		// WSL versions may redirect UTF-16LE. The generated name is ASCII.
		raw = strings.ReplaceAll(strings.TrimPrefix(raw, "\xff\xfe"), "\x00", "")
		for name := range strings.SplitSeq(raw, "\n") {
			if strings.EqualFold(strings.TrimSpace(name), r.guestName()) {
				return true, r.checkMount(ctx, false)
			}
		}
		return false, nil
	default:
		return true, nil
	}
}

func (r *ociRuntime) refreshBridge(ctx context.Context) {
	ok, err := r.limaRunning(ctx)
	bridge, e := r.diskBridge()
	if err != nil || !ok || e != nil || !bridge || !r.bridgeAllowed() {
		r.bridge.Store(false)
		return
	}
	out, err := r.guest(ctx, "/usr/sbin/ip", "-j", "-4", "addr", "show", "dev", "szbridge0", "up")
	r.bridge.Store(err == nil && bridgeOnline(out))
}

func bridgeOnline(raw string) bool {
	var links []struct {
		Name      string                          `json:"ifname"`
		State     string                          `json:"operstate"`
		Addresses []struct{ Local, Scope string } `json:"addr_info"`
	}
	if json.Unmarshal([]byte(raw), &links) != nil || len(links) != 1 || links[0].Name != "szbridge0" || links[0].State != "UP" {
		return false
	}
	for _, addr := range links[0].Addresses {
		if ip := net.ParseIP(addr.Local); ip.To4() != nil && ip.IsGlobalUnicast() && addr.Scope == "global" {
			return true
		}
	}
	return false
}

func (r *ociRuntime) ensureGuest(ctx context.Context) error {
	switch r.platform {
	case "darwin":
		return r.startLima(ctx)
	case "windows":
		return r.checkMount(ctx, true)
	}
	return nil
}

// Lima accepts JSON as a YAML subset. Explicit mounts replace template
// defaults. Suppress catch-all port forwarding after the one loopback rule.
func (r *ociRuntime) limaSpec(bridge bool) ([]byte, error) {
	port := r.client.EnginePort
	arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
	if arch == "" {
		return nil, errors.ErrUnsupported
	}
	spec := map[string]any{
		"vmType": "vz", "arch": arch, "mountType": "virtiofs",
		"images":       []any{map[string]any{"location": filepath.Join(RuntimeDir(r.client.Root, r.bundle), "base.img"), "arch": arch}},
		"mounts":       []any{map[string]any{"location": r.Launch().EngineDir, "mountPoint": engineShare, "writable": true}},
		"containerd":   map[string]bool{"system": false, "user": false},
		"portForwards": []any{map[string]any{"guestIP": "127.0.0.1", "hostIP": "127.0.0.1", "guestPort": port, "hostPort": port, "proto": "tcp"}, map[string]any{"guestPortRange": []int{1, 65535}, "ignore": true}},
	}
	if bridge {
		spec["networks"] = []any{map[string]string{"socket": bridgeSocket, "interface": "szbridge0"}}
	}
	return json.Marshal(spec)
}

// InstallGuest creates a per-package guest only from the verified, published
// runtime tree. Existing instances must pass the same identity checks on replay.
func InstallGuest(ctx context.Context, c *Client) error {
	r := newOCI(c)
	if err := r.validate(); err != nil && !(r.platform == "windows" && errors.Is(err, os.ErrNotExist)) {
		return err
	}
	root := RuntimeDir(c.Root, r.bundle)
	switch r.platform {
	case "windows", "darwin":
		base, err := openGatewayRoot(c.Root)
		if err != nil {
			return err
		}
		defer base.Close()
		dir, err := managedDirectory(base, "engine")
		if err != nil {
			return err
		}
		dir.Close()
		if r.platform == "windows" {
			return installWSL(ctx, r.guestName(), root)
		}
		return r.installLima(ctx)
	}
	return nil
}
