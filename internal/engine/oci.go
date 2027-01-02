package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// ReleaseRuntime is the digest of the host-specific package embedded by the
// release builder. Neither a saved setting nor a remote request can set it.
var ReleaseRuntime string

// Set only for desktop bundles containing the verified, digest-preserving OCI tar.
var ReleaseEngineArchive string

func NativeBackend(osName string) string {
	switch osName {
	case "linux":
		return "podman"
	case "darwin":
		return "lima-vz"
	case "windows":
		return "wsl2"
	}
	return ""
}

func init() {
	if name := NativeBackend(runtime.GOOS); name != "" {
		RegisterRuntime(name, func(c *Client) Runtime {
			return newOCI(c)
		})
	}
}

func newOCI(c *Client) *ociRuntime {
	home, _ := os.UserHomeDir()
	return &ociRuntime{limaHome: filepath.Join(home, ".szgw-"+strings.TrimPrefix(c.Project(), "seenzus-gateway-")+"-"+ReleaseRuntime[:min(len(ReleaseRuntime), 10)]), client: c, platform: runtime.GOOS, pin: ReleaseEngine, bundle: ReleaseRuntime, run: runLocal, bridgeAllowed: bridgeAuthorized, wsl: WSLPath, verifyWSL: checkWSL, guardWSL: guardWSLProbe, personalRoot: true, selinux: selinuxEnforcing}
}

type ociRuntime struct {
	client                *Client
	platform, pin, bundle string
	limaHome              string
	run                   localRunner
	bridgeAllowed         func() bool
	wsl                   func() (string, error)
	verifyWSL             func(string, string) error
	guardWSL              func(string, string, func(uint64, uint64) error) error
	bridge                atomic.Bool
	personalRoot          bool
	payloadMu             sync.Mutex
	checked               bool
	selinux               func() (bool, error)
}

func (r *ociRuntime) Launch() Launch { return launch(r.client) }
func (r *ociRuntime) Info() RuntimeInfo {
	info := RuntimeInfo{Backend: NativeBackend(r.platform), ContractVersion: 1, Managed: true, ManualIP: true, VendorCloud: true}
	switch r.platform {
	case "linux":
		info.Network, info.LANDiscovery = "host", true
	case "darwin":
		if r.bridge.Load() {
			info.Network, info.LANDiscovery = "socket_vmnet-bridged", true
		} else {
			info.Network = "nat-or-unverified"
			info.DiscoveryNote = "仅支持手动 IP 与厂商云，局域网自动发现需桥接授权"
		}
	case "windows":
		// Neither a mirrored mode setting nor a successful TCP probe proves
		// multicast delivery. A future host relay needs an end-to-end probe.
		info.Network = "wsl2-multicast-unverified"
		info.DiscoveryNote = "仅支持手动 IP 与厂商云，WSL2 局域网组播自动发现尚未验证（含 mirrored 模式）"
	}
	return info
}

func (r *ociRuntime) Health(ctx context.Context) (Health, error) { return engineHealth(ctx, r.client) }

// Diagnostics refreshes capabilities without starting a guest or prompting for privileges.
func Diagnostics(ctx context.Context, rt Runtime) RuntimeInfo {
	if r, ok := rt.(*ociRuntime); ok {
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		running, err := r.Running(probe)
		if r.platform == "darwin" {
			if err == nil {
				r.refreshBridge(probe)
			} else {
				r.bridge.Store(false)
			}
		}
		info := r.Info()
		switch {
		case err != nil:
			info.State = "unknown"
			if errors.Is(err, errWSLAggregate) {
				info.Diagnostic = errWSLAggregate.Error()
			}
		case running:
			info.State = "running"
		default:
			info.State = "stopped"
		}
		return info
	}
	return rt.Info()
}

func (r *ociRuntime) validate() error {
	if r.personalRoot {
		dir, err := os.UserConfigDir()
		if err != nil || filepath.Join(dir, "seenzus-gateway") != r.client.Root || runtime.GOOS != "windows" && os.Geteuid() == 0 {
			return errors.New("native runtime requires the personal install directory and account")
		}
	}
	if !imageID.MatchString("sha256:"+r.bundle) || !config.ValidEngineImage(r.pin) || !strings.HasPrefix(r.pin, config.EngineRepository+"@sha256:") || r.client.EnginePort < 1 || r.client.EnginePort > 65535 || config.MachineGateway(r.client.Root) || config.ExternalEngine(r.client.Root) || NativeBackend(r.platform) == "" {
		return errors.New("invalid personal runtime package or engine pin")
	}
	cfg, err := config.Load(r.client.Root)
	if err != nil || cfg.EnginePort != r.client.EnginePort || (cfg.EngineImage != "" && cfg.EngineImage != r.pin) {
		return errors.New("runtime settings differ from the installed engine")
	}
	if r.personalRoot {
		r.payloadMu.Lock()
		defer r.payloadMu.Unlock()
		if !r.checked {
			if err := r.verifyPayload(); err != nil {
				return err
			}
			r.checked = true
		}
	}
	if r.platform == "windows" {
		return r.verifyWSL(r.guestName(), RuntimeDir(r.client.Root, r.bundle))
	}
	return nil
}

func (r *ociRuntime) Preflight(ctx context.Context) error {
	r.payloadMu.Lock()
	r.checked = false
	r.payloadMu.Unlock()
	if err := r.validate(); err != nil {
		return err
	}
	if err := r.ensureGuest(ctx); err != nil {
		return err
	}
	rootless, err := r.podman(ctx, "info", "--format", "{{.Host.Security.Rootless}}")
	if err != nil || rootless != "true" {
		return config.NewError(4, "runtime_unavailable", "A local rootless Podman runtime is required.")
	}
	return nil
}

func (r *ociRuntime) image(ctx context.Context) (string, error) {
	raw, err := r.podman(ctx, "image", "inspect", r.pin)
	if err != nil {
		if ReleaseEngineArchive != "" {
			err = r.importArchive(ctx, ReleaseEngineArchive, runLocalInput)
		} else {
			_, err = r.podman(ctx, "pull", "--platform", "linux/"+runtime.GOARCH, r.pin)
		}
		if err != nil {
			return "", err
		}
		raw, err = r.podman(ctx, "image", "inspect", r.pin)
	}
	var items []struct {
		ID, Os, Architecture string
		RepoDigests          []string
		Config               struct{ Entrypoint []string }
	}
	if err != nil || json.Unmarshal([]byte(raw), &items) != nil || len(items) != 1 {
		return "", errors.New("cannot inspect pinned engine")
	}
	img := items[0]
	id := strings.TrimPrefix(img.ID, "sha256:")
	if !imageID.MatchString("sha256:"+id) || img.Os != "linux" || img.Architecture != runtime.GOARCH || !slices.Contains(img.RepoDigests, r.pin) || !slices.Equal(img.Config.Entrypoint, []string{"/bin/sh", "/usr/local/bin/seenzus-gateway-engine-entry"}) {
		return "", errors.New("unexpected OCI engine digest, platform or entrypoint")
	}
	return id, nil
}

const ownerLabel = "ai.seenzus.instance"

// Never mount an extra host directory or fall back to a network pull. The
// caller still inspects the exact release reference, not the import tag.
func (r *ociRuntime) importArchive(ctx context.Context, sum string, run func(context.Context, io.Reader, string, ...string) (string, error)) error {
	if !imageID.MatchString("sha256:" + sum) {
		return ErrRuntimeIntegrity
	}
	const archive = "share/seenzus-gateway/engine.oci.tar"
	switch r.platform {
	case "windows":
		path := "/usr/local/" + archive
		got, err := r.guest(ctx, "/usr/bin/sha256sum", path)
		if err != nil || got != sum+"  "+path {
			return ErrRuntimeIntegrity
		}
		_, err = r.podman(ctx, "load", "--input", path)
		return err
	case "darwin":
		path := filepath.Join(RuntimeDir(r.client.Root, r.bundle), archive)
		if !safeRuntimePath(path, false) || r.checkLimaHome(false) != nil {
			return ErrRuntimeIntegrity
		}
		f, err := os.Open(path)
		if err != nil {
			return ErrRuntimeIntegrity
		}
		defer f.Close()
		h := sha256.New()
		if _, err = io.Copy(h, f); err != nil || hex.EncodeToString(h.Sum(nil)) != sum {
			return ErrRuntimeIntegrity
		}
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			return ErrRuntimeIntegrity
		}
		_, err = run(ctx, f, "/usr/bin/env", "LIMA_HOME="+r.limaHome, r.bin("limactl"),
			"shell", "--workdir=/", "--", r.guestName(), "/usr/bin/podman", "--remote=false", "load")
		return err
	}
	return ErrRuntimeIntegrity
}

type restartPolicy struct {
	Name              string
	MaximumRetryCount uint
}

type containerState struct {
	id, image, status      string
	startedAt              string
	running, stoppedByUser bool
	policy                 restartPolicy
	env                    []string
}

func (s containerState) stopped() bool {
	return !s.running && (s.status == "exited" || s.status == "stopped" || s.status == "configured" || s.status == "created") &&
		(s.stoppedByUser || s.policy.Name == "no" || s.policy.Name == "never")
}

func (r *ociRuntime) policyOK(s containerState) bool {
	return r.platform != "windows" || s.policy == (restartPolicy{"on-failure", 3})
}

// Inspect a unique exact name, then use only its full immutable ID. An
// unrelated or ambiguous container must never be stopped or replaced.
func (r *ociRuntime) container(ctx context.Context) (containerState, error) {
	name := r.client.Project()
	raw, err := r.podman(ctx, "ps", "-a", "--no-trunc", "--filter", "name=^"+name+"$", "--format", "{{.ID}}")
	if err != nil || raw == "" {
		return containerState{}, err
	}
	if !imageID.MatchString("sha256:" + raw) {
		return containerState{}, errors.New("ambiguous OCI instance")
	}
	return r.inspectOwned(ctx, raw, true)
}

func (r *ociRuntime) inspectOwned(ctx context.Context, raw string, requireName bool) (containerState, error) {
	name := r.client.Project()
	body, err := r.podman(ctx, "container", "inspect", raw)
	if err != nil && !requireName {
		// After stop, only an exact ID lookup can confirm concurrent removal.
		ids, listErr := r.podman(ctx, "ps", "-a", "--no-trunc", "--filter", "id="+raw, "--format", "{{.ID}}")
		if listErr == nil && ids == "" {
			return containerState{}, nil
		}
		return containerState{}, errors.Join(err, listErr)
	}
	var items []struct {
		ID, Image, Name string
		Config          struct {
			Labels map[string]string
			Env    []string
		}
		State struct {
			Running, StoppedByUser bool
			Status, StartedAt      string
		}
		HostConfig struct{ RestartPolicy restartPolicy }
	}
	if err != nil || json.Unmarshal([]byte(body), &items) != nil || len(items) != 1 || items[0].ID != raw ||
		requireName && strings.TrimPrefix(items[0].Name, "/") != name ||
		items[0].Config.Labels[ownerLabel] != name || items[0].Config.Labels["ai.seenzus.runtime"] != r.bundle {
		return containerState{}, errors.New("cannot confirm OCI instance ownership")
	}
	item := items[0]
	return containerState{id: raw, image: strings.TrimPrefix(item.Image, "sha256:"), running: item.State.Running,
		status: item.State.Status, startedAt: item.State.StartedAt, stoppedByUser: item.State.StoppedByUser, policy: item.HostConfig.RestartPolicy, env: item.Config.Env}, nil
}

func (r *ociRuntime) Running(ctx context.Context) (bool, error) {
	if err := r.validate(); err != nil {
		return false, err
	}
	if ok, err := r.guestRunning(ctx); err != nil || !ok {
		return false, err
	}
	state, err := r.container(ctx)
	return state.running, err
}

func (r *ociRuntime) Stop(ctx context.Context) error {
	r.client.ServiceMu.Lock()
	defer r.client.ServiceMu.Unlock()
	if err := r.validate(); err != nil {
		return err
	}
	if ok, err := r.guestRunning(ctx); err != nil || !ok {
		return err
	}
	state, err := r.container(ctx)
	if err != nil || state.id == "" {
		return err
	}
	return r.stopOwned(ctx, state)
}

// An exited container can still have cleanup waiting to restart it. Podman
// persists StoppedByUser even on an already-exited container. Recheck that
// flag and the immutable identity, including after a lost stop receipt.
func (r *ociRuntime) stopOwned(ctx context.Context, state containerState) error {
	for attempt := 0; ; attempt++ {
		_, stopErr := r.podman(ctx, "stop", "--time", "30", state.id)
		now, err := r.inspectOwned(ctx, state.id, false)
		if err != nil {
			return errors.Join(stopErr, err)
		}
		if now.id == "" {
			return nil
		}
		if now.id != state.id || now.image != state.image {
			return errors.New("engine identity changed during stop")
		}
		if now.stopped() {
			return nil
		}
		if attempt != 0 || ctx.Err() != nil {
			return errors.Join(stopErr, ctx.Err(), errors.New("engine stop or restart cancellation not confirmed"))
		}
	}
}

func (r *ociRuntime) Restart(ctx context.Context) error {
	return r.start(ctx, true)
}

func (r *ociRuntime) Start(ctx context.Context) error {
	r.client.ServiceMu.Lock()
	defer r.client.ServiceMu.Unlock()
	return r.start(ctx, false)
}

// Core 2026.12.2 treats a first YAML import that differs from stable as a
// five-minute trial. Its v1 HTTP store migrator normalizes these two fields
// through the same schema as YAML and puts them in stable. Publish before
// the new YAML, never replacing a store or editing an existing installation.
func bootstrapNativeHTTP(dir *os.Root, port int) error {
	store, err := managedDirectory(dir, ".storage")
	if err != nil {
		return err
	}
	defer store.Close()
	seed := httpSeed(port)
	if err := publishNewConfig(store, "http", seed); !errors.Is(err, os.ErrExist) {
		return err
	}
	// A previous attempt may have stopped just before publishing YAML.
	if st, e := store.Lstat("http"); e == nil && st.Mode().IsRegular() && st.Size() == int64(len(seed)) {
		if data, e := store.ReadFile("http"); e == nil && string(data) == seed {
			return nil
		}
	}
	return errNativeHTTP
}

// Restart already holds the integration activation lock (ServiceMu).
func (r *ociRuntime) start(ctx context.Context, restart bool) error {
	if err := r.Preflight(ctx); err != nil {
		return err
	}
	id, err := r.image(ctx)
	if err != nil {
		return err
	}
	state, err := r.container(ctx)
	if err != nil {
		return err
	}
	if state.id != "" && state.image != id {
		return errors.New("retain existing OCI engine until verified rollback is available")
	}
	port := strconv.Itoa(r.client.EnginePort)
	if state.id != "" {
		var bindings []string
		for _, v := range state.env {
			if strings.HasPrefix(v, "SEENZUS_LOOPBACK_PORT=") {
				bindings = append(bindings, v)
			}
		}
		if !slices.Equal(bindings, []string{"SEENZUS_LOOPBACK_PORT=" + port}) {
			return errors.New("existing engine loopback setting differs from the installation")
		}
		if !state.running && !state.stopped() {
			if err := r.stopOwned(ctx, state); err != nil {
				return err
			}
		}
	}
	template := func() (string, error) {
		body, e := r.podman(ctx, "run", "--rm", "--pull=never", "--network", "none", "--user", "1000:1000", "--entrypoint", "cat", id, "/usr/local/share/seenzus-gateway/configuration.yaml")
		if e != nil || strings.Count(body, "\nhttp:\n") != 1 || !strings.Contains(body, "\nzeroconf:\n") || !strings.Contains(body, "\nssdp:\n") {
			return "", errors.New("missing discovery-enabled engine template")
		}
		return strings.Replace(strings.TrimSpace(body), "\nhttp:\n", "\nhttp:\n  server_host: 127.0.0.1\n  server_port: "+port+"\n", 1), nil
	}
	if state.running {
		if err := r.checkLiveHTTP(); err != nil {
			return err
		}
	} else if err = prepareManagedConfig(r.client.Root, template, r.client.EnginePort); err != nil {
		return err
	}
	dir, err := r.mountPath()
	if err != nil {
		return err
	}
	if st, err := os.Lstat(filepath.Join(r.Launch().EngineDir, "configuration.yaml")); err != nil || !st.Mode().IsRegular() {
		return errors.New("expected a regular engine configuration")
	}
	if !state.running {
		if err := r.checkBind(ctx, id); err != nil {
			return err
		}
	}
	if state.id != "" {
		if !r.policyOK(state) {
			if _, err = r.podman(ctx, "update", "--restart=on-failure:3", state.id); err != nil {
				return err
			}
			now, e := r.container(ctx)
			if e != nil || now.id != state.id || now.image != id || now.running != state.running || !r.policyOK(now) {
				return errors.Join(e, errors.New("cannot verify engine restart policy update"))
			}
		}
		if state.running {
			if !restart {
				return r.confirmStart(ctx, state.id, id, nil)
			}
			_, err = r.podman(ctx, "restart", "--time", "30", state.id)
		} else {
			_, err = r.podman(ctx, "start", state.id)
		}
		return r.confirmStart(ctx, state.id, id, err)
	}
	name := r.client.Project()
	mount := dir + ":/config:rw"
	if r.platform == "linux" {
		label, e := r.selinux()
		if e != nil {
			return e
		}
		if label {
			mount += ",Z"
		}
	}
	args := []string{"run", "--detach", "--pull=never", "--name", name, "--label", ownerLabel + "=" + name, "--label", "ai.seenzus.runtime=" + r.bundle,
		"--network", "host", "--userns", "keep-id:uid=1000,gid=1000", "--user", "1000:1000", "--cap-drop=ALL", "--security-opt", "no-new-privileges", "--read-only", "--tmpfs", "/tmp:rw,nosuid,nodev",
		"--volume", mount, "--env", "SEENZUS_LOOPBACK_PORT=" + port}
	if r.platform == "windows" {
		// Core requests a restart with exit 100. Bound crash retries and
		// leave explicit Podman stops (including rollback) authoritative.
		args = append(args, "--restart=on-failure:3")
	}
	cid, err := r.podman(ctx, append(args, id)...)
	return r.confirmStart(ctx, cid, id, err)
}

func selinuxEnforcing() (bool, error) {
	data, e := os.ReadFile("/sys/fs/selinux/enforce")
	if errors.Is(e, os.ErrNotExist) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	switch strings.TrimSpace(string(data)) {
	case "0":
		return false, nil
	case "1":
		return true, nil
	}
	return false, errors.New("cannot determine SELinux enforcement")
}

// A failed command can leave a running container if the receipt was lost.
// Reconcile under the same lock, even on cancellation. Never stop a
// different image or an unrelated instance.
func (r *ociRuntime) confirmStart(ctx context.Context, cid, image string, launchErr error) error {
	recoverCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
	defer cancel()
	current, err := r.container(recoverCtx)
	if err != nil {
		return errors.Join(launchErr, err)
	}
	if launchErr == nil && ctx.Err() == nil && current.id == cid && current.image == image && current.running && r.policyOK(current) {
		// Running does not prove that HTTP started. Recovery mode can
		// select a wildcard listener even after a successful bind probe.
		launchErr = r.checkListener(ctx, cid)
		if launchErr == nil {
			var after containerState
			after, launchErr = r.inspectOwned(ctx, cid, true)
			// An automatic retry keeps its ID but invalidates the socket sample.
			if launchErr == nil && after.image == image && after.running && after.startedAt == current.startedAt && r.policyOK(after) && ctx.Err() == nil {
				return nil
			}
		}
	}
	if current.id != "" && current.image == image && (cid == "" || cid == current.id) {
		// Give cleanup a fresh budget even if listener verification timed out.
		stopCtx, end := context.WithTimeout(context.WithoutCancel(ctx), 45*time.Second)
		defer end()
		err = r.stopOwned(stopCtx, current)
	}
	return errors.Join(fmt.Errorf("engine startup was not confirmed for %s", r.client.Project()), launchErr, ctx.Err(), err)
}
