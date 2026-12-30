// Package installer manages only machine-local resources. It has no remote API.
package installer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/hostmap"
	"github.com/neuron-future/seenzus-gateway/internal/updater"
)

type Options struct {
	Uninstall, DryRun, Yes, PurgeData, NoHosts bool
	Mode, Scope, Sandbox                       string
	Distribution                               *Distribution
	Doctor                                     Doctor
	OpenWeb                                    func(string) error
	ResumeWeb                                  func(string) error
	// Desktop packages embed the normal console/daemon executable. Never
	// install the graphical launcher itself or accept a caller-supplied path.
	Gateway        *EmbeddedGateway
	ResumeOnly     bool
	sandboxRuntime engine.Runtime
}

type EmbeddedGateway struct {
	ConfirmDocker func() bool
	Bytes         []byte
	SHA256        string
	// Only the graphical launcher supplies an offline sidecar or owns a
	// persistent Windows login entry. The native adapter still owns setup.
	OfflinePath string
	Resume      DesktopResume
}

type DesktopResume interface {
	ArmResume(context.Context) error
	DisarmResume(context.Context) error
	ConfirmEnable() bool
}

type plan struct {
	Options
	tx                                  *transaction
	backend                             string
	dockerTarget                        string
	binary, data, unit, launcher, state string
	sid, wscript                        string
}

type receipt struct {
	InitializingID                                                string `json:",omitempty"`
	Backend                                                       string `json:",omitempty"`
	Installing                                                    bool   `json:",omitempty"`
	InstalledEngine                                               string `json:",omitempty"`
	RollbackImage                                                 string `json:",omitempty"`
	Binary, Data, Mode, Scope, SHA256, UnitSHA256, LauncherSHA256 string
	AddedPath                                                     bool
	PathWasMissing                                                bool
	Hosts                                                         bool
	Deactivated                                                   bool
}

func bad(message string) error { return config.NewError(2, "installer_options", message) }

func prepare(opts Options) (plan, error) {
	p := plan{Options: opts}
	if opts.ResumeOnly {
		hasPlatform := opts.Distribution != nil && opts.Distribution.Platform != nil
		if opts.DryRun || opts.Gateway == nil || (!hasPlatform && opts.Gateway.Resume == nil) {
			return p, bad("Expected a pending desktop deployment.")
		}
	}
	if g := opts.Gateway; g != nil {
		if opts.Uninstall || opts.OpenWeb == nil || opts.Scope == "system" || opts.Mode == "service" ||
			len(g.Bytes) == 0 || digest(g.Bytes) != g.SHA256 {
			return p, ErrIntegrity
		}
	}
	if opts.Uninstall && (opts.Distribution != nil || opts.OpenWeb != nil || opts.Doctor != nil) ||
		(opts.OpenWeb != nil || opts.Distribution != nil) && opts.Doctor == nil {
		return p, bad("Runtime and desktop setup require installation with a local doctor.")
	}
	if opts.Distribution != nil {
		if err := opts.Distribution.Artifact.Validate(); err != nil {
			return p, err
		}
	}
	if p.Scope == "" {
		p.Scope = "user"
	}
	if p.Scope != "user" && p.Scope != "system" || p.PurgeData && !p.Uninstall {
		return p, bad("Select user or system scope. Purge applies only to uninstall.")
	}
	if p.Sandbox != "" {
		root := p.Sandbox
		if !filepath.IsAbs(root) || filepath.Clean(root) != root || !strings.HasPrefix(filepath.Base(root), "seenzus-gateway-m3-") || p.Scope != "user" || (p.Mode != "" && p.Mode != "task" && p.Mode != "auto") {
			return p, bad("Expected an isolated seenzus-gateway-m3- test directory.")
		}
		if !hostmap.Sandbox(root) {
			return p, bad("Missing isolation marker.")
		}
		p.Mode = "task"
		p.sid = "S-1-5-21-100-200-300-1000"
		p.wscript = `C:\Windows\System32\wscript.exe`
		p.binary = filepath.Join(root, "bin", "seenzus-gateway.exe")
		p.launcher = filepath.Join(root, "bin", "launch.vbs")
		p.unit = filepath.Join(root, "task.xml")
		p.data = filepath.Join(root, "data")
		if err := checkPath(filepath.Join(root, "path.txt")); err != nil {
			return p, err
		}
	} else if err := systemPlan(&p); err != nil {
		return p, err
	}
	if p.Gateway != nil && (p.Scope != "user" || (p.Mode != "task" && p.Mode != "launchd")) {
		return p, bad("Desktop setup requires user login startup.")
	}
	p.state = p.binary + ".install.json"
	for _, name := range []string{"config.json", ".daemon.lock", ".settings.lock", "private/daemon.json", "deploy/compose.base.yml", "deploy/compose.machine.yml", "deploy/engine_guard.py"} {
		if err := checkPath(filepath.Join(p.data, name)); err != nil {
			return p, err
		}
	}
	for _, path := range []string{p.state, p.binary, p.unit, p.launcher, p.data, p.state + ".lock", p.stamp()} {
		if path != "" {
			if err := checkPath(path); err != nil {
				return p, err
			}
		}
	}
	return p, nil
}

// checkPath rejects links at every existing component, including junctions on Windows.
func checkPath(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\r\n") {
		return bad("Installation requires a clean absolute path.")
	}
	for current := path; ; current = filepath.Dir(current) {
		info, e := os.Lstat(current)
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		if e == nil && (isLink(info) || !info.IsDir() && (current != path || !info.Mode().IsRegular())) {
			return bad("Installation path contains a link or special file.")
		}
		if current == filepath.Dir(current) {
			return nil
		}
	}
}

func digest(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func (p plan) stamp() string { return filepath.Join(p.data, ".seenzus-gateway-installed-data") }

func (p plan) ownsData() bool {
	b, e := config.ReadManagedFile(p.stamp())
	return e == nil && string(b) == digest([]byte(p.data+"\n"+p.binary))
}

func (p plan) load() (receipt, bool, error) {
	var r receipt
	b, err := config.ReadManagedFile(p.state)
	if errors.Is(err, os.ErrNotExist) {
		return r, false, nil
	}
	if err != nil {
		return r, false, err
	}
	if json.Unmarshal(b, &r) != nil || r.Binary != p.binary || r.Data != p.data || r.Mode != p.Mode || r.Scope != p.Scope || len(r.SHA256) != 64 {
		return r, false, bad("The installation receipt does not match this scope.")
	}
	return r, true, nil
}

// priorPackage reads only the two small metadata files in the separately
// verified current ZIP. Its binary digest must match the installed receipt
// and executable. No code from the supplied directory is executed.
func priorPackage(dir, sha string) (string, error) {
	read := func(name string) string {
		path := filepath.Join(dir, name)
		if dir == "" || checkPath(path) != nil {
			return ""
		}
		stat, err := os.Lstat(path)
		if err != nil || !stat.Mode().IsRegular() || stat.Size() > 256 {
			return ""
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		return string(data)
	}
	name := "seenzus-gateway"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	raw := read("engine-image.txt")
	pin := strings.TrimSuffix(raw, "\n")
	if read("SHA256SUMS.txt") != sha+"  "+name+"\n" || raw != pin+"\n" || !config.ValidEngineImage(pin) || !strings.HasPrefix(pin, config.EngineRepository+"@sha256:") {
		return "", bad("Provide the verified current signed ZIP directory matching this installation before removal.")
	}
	return pin, nil
}

func (p *plan) verifyDocker(ctx context.Context, prior engine.Retention, inspect func(context.Context, bool) (hostState, error)) error {
	selected := os.Getenv("SEENZUS_GATEWAY_INSTALL_ENGINE")
	machine := p.Mode == "service" || p.Scope == "system"
	personal := !machine && p.Sandbox == "" && !p.ResumeOnly && engine.ReleaseRuntime == "" &&
		prior == (engine.Retention{}) && !deploy.LegacyFull(filepath.Join(p.data, "deploy"))
	if (p.Gateway != nil || personal) && selected == "" {
		selected = engine.ReleaseEngine
	}
	if !personal || !p.Yes || p.DryRun || p.Uninstall {
		return engine.VerifyInstallEngine(ctx, p.data, selected, machine, prior)
	}
	target, err := engine.VerifyPersonalInstallEngine(ctx, p.data, selected)
	if err == nil {
		p.dockerTarget = target
		return nil
	}
	var missing *engine.MissingImage
	if !errors.As(err, &missing) {
		return err
	}
	// Under the install lock, reject local conflicts before changing the
	// daemon. Run repeats these checks before publishing any files.
	if updater.HasPending(p.data) {
		return bad("Complete the pending update before downloading the engine.")
	}
	old, installed, err := p.load()
	if err != nil {
		return err
	}
	r, _, err := p.installFiles(old, installed)
	if err != nil {
		return err
	}
	if installed {
		if r.InitializingID == "" {
			cfg, e := config.Load(p.data)
			if e != nil || cfg.Backend != p.backend {
				return bad("Restore the installed gateway configuration.")
			}
		}
		if err = p.verifyFiles(old); err != nil {
			return err
		}
	}
	if _, err = inspect(ctx, installed); err != nil {
		return err
	}
	if err = missing.PullForInstall(ctx, p.data); err != nil {
		return err
	}
	p.dockerTarget = target
	return nil
}

func Run(ctx context.Context, opts Options) (_ any, failure error) {
	step := "prepare"
	if opts.Gateway != nil {
		defer func() { failure = StepFailure(step, failure) }()
	}
	p, err := prepare(opts)
	if err != nil {
		return nil, err
	}
	report := map[string]any{"binary": p.binary, "data": p.data, "mode": p.Mode, "scope": p.Scope, "dry_run": p.DryRun, "uninstall": p.Uninstall, "purge_data": p.PurgeData, "autostart": p.unit}
	if p.Mode == "task" {
		report["autostart"] = p.taskName()
	}
	if p.Mode == "service" {
		report["autostart"] = "SeenzusGateway"
	}
	// A stopped retained container or a provisional receipt may be the
	// result of the interrupted trial itself. Replay under the install lock
	// before deriving the backend, retention identity or live image checks.
	if !p.DryRun {
		if !p.Yes {
			return nil, config.NewError(3, "confirmation_required", "Review --dry-run and pass --yes to apply changes.")
		}
		// Check ancestors before even creating bin or opening the receipt lock.
		// Revalidate under the lock below before consuming existing state.
		if p.Mode == "service" {
			if err = config.ValidateSystemData(p.data); err != nil {
				return nil, err
			}
		}
		if p.Uninstall && !p.PurgeData {
			if _, err = os.Stat(filepath.Dir(p.binary)); errors.Is(err, os.ErrNotExist) && !p.PurgeData {
				return report, nil
			}
		} else if err = os.MkdirAll(filepath.Dir(p.binary), 0755); err != nil {
			return nil, err
		}
		step = "lock"
		lock := flock.New(p.state + ".lock")
		locked, err := lock.TryLock()
		if err != nil || !locked {
			return nil, config.NewError(4, "install_busy", "Cannot lock this installation. Check permissions and concurrent installs.")
		}
		// Keep the empty lock file so a concurrent installer cannot acquire a
		// different inode between Unlock and Remove.
		defer lock.Unlock()
		step = "selection"
		if p.ResumeOnly {
			state, err := p.checkpoint()
			if err != nil {
				return nil, err
			}
			if state.Phase == "ready" || state.Phase == "idle" {
				// Commit or cancellation already completed. A stale login
				// entry only retries cleanup, never activation or Web launch.
				var cleanup error
				if p.Gateway.Resume != nil {
					cleanup = p.Gateway.Resume.DisarmResume(ctx)
				} else {
					cleanup = p.Distribution.Platform.DisarmResume(ctx)
				}
				if cleanup != nil {
					report["resume_cleanup_pending"] = true
				}
				return report, nil
			}
			if state.Phase != "reboot" && !state.ResumeArmed {
				return nil, bad("No matching restart pending for this package.")
			}
			// Linked native packages check the pending digest, backend and
			// entry point in selectPackage below, before recovery.
			if d := p.Distribution; d != nil && (state.Pending != d.Artifact.SHA256 || state.Backend != d.Backend) {
				return nil, bad("No matching restart pending for this package.")
			}
		}
		if p.Scope == "system" {
			validate := config.ValidateSystemData
			if !p.Uninstall && p.Mode == "systemd" {
				validate = config.ValidateSystemInstall
				for _, path := range []string{p.binary, p.unit, p.state} {
					if _, e := os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
						validate = config.ValidateSystemData
						break
					}
				}
			}
			if err = validate(p.data); err != nil {
				return nil, err
			}
		}
		// Recovery must precede loading the receipt: an interrupted install may
		// have published a provisional or final receipt for an uncommitted host.
		if err = p.selectPackage(); err != nil {
			return nil, err
		}
		if p.ResumeOnly && p.Distribution == nil {
			return nil, bad("Missing runtime for pending restart.")
		}
		step = "recovery"
		if err = p.recoverInstall(ctx); err != nil {
			return nil, err
		}

	} else if state, e := p.checkpoint(); e != nil {
		return nil, e
	} else if state.Host != nil || state.Changes != nil {
		return nil, bad("Resume the interrupted installation before previewing another operation.")
	} else if err = p.selectPackage(); err != nil {
		return nil, err
	}
	step = "selection"
	cfg, loadErr := config.Load(p.data)
	if loadErr != nil && !errors.Is(loadErr, os.ErrNotExist) {
		return nil, loadErr
	}
	p.backend = cfg.Backend
	if p.Distribution != nil {
		if !p.Uninstall && !p.DryRun {
			state, e := p.checkpoint()
			if e != nil {
				return nil, e
			}
			if state.Phase == "reboot" && state.Pending == p.Distribution.Artifact.SHA256 && state.Backend == p.Distribution.Backend {
				if !state.OpenWeb {
					p.OpenWeb = nil
				} else if p.OpenWeb == nil {
					if p.ResumeWeb == nil {
						return nil, bad("Resume the original desktop installer.")
					}
					p.OpenWeb = p.ResumeWeb
				}
				if native, ok := p.Distribution.Platform.(*nativePlatform); ok {
					native.plan.OpenWeb = p.OpenWeb
				}
			}
		}
		if loadErr == nil && engine.IsDocker(cfg.Backend) && !engine.IsDocker(p.Distribution.Backend) {
			state, e := p.checkpoint()
			if e != nil || state.Identity != cfg.InstallID || state.Backend != p.Distribution.Backend || state.Pending != p.Distribution.Artifact.SHA256 {
				return nil, bad("Keep the existing Docker installation and its original runtime.")
			}
		}
		p.backend = p.Distribution.Backend
	}
	if p.Distribution != nil {
		report["runtime_sha256"] = p.Distribution.Artifact.SHA256
	}
	report["runtime_backend"] = p.backend
	if p.backend == "" {
		report["runtime_backend"] = "docker"
	}
	if !engine.IsDocker(p.backend) {
		if errors.Is(loadErr, os.ErrNotExist) {
			cfg, err = installDefaults()
			if err != nil {
				return nil, err
			}
		}
		if _, err = engine.ResolveRuntime(engine.New(p.data, filepath.Join(p.data, "deploy"), cfg.EnginePort, cfg.BrokerPort), p.backend); err != nil {
			return nil, err
		}
	}
	if !p.Uninstall && engine.IsDocker(p.backend) && engine.ReleaseEngine != "" {
		step = "docker"
		if ref := os.Getenv("SEENZUS_GATEWAY_SERVICE_ENGINE"); p.Mode == "service" && ref != "" && ref != engine.ReleaseEngine {
			return nil, errors.New("service engine conflicts with release")
		}
		rollback := os.Getenv("SEENZUS_GATEWAY_RETAIN_LOCAL_ID")
		current := os.Getenv("SEENZUS_GATEWAY_CURRENT_PACKAGE")
		prior := engine.Retention{ID: rollback}
		if current != "" && rollback == "" {
			return nil, bad("Current package requires the independently verified retained ID.")
		}
		if rollback != "" || deploy.LegacyFull(filepath.Join(p.data, "deploy")) {
			if !p.ownsData() {
				return nil, bad("Rollback image requires the original managed data root.")
			}
			old, installed, err := p.load()
			if err != nil {
				return nil, err
			}
			prior.Installed = installed && rollback != ""
			prior.AfterRemoval = !installed && rollback != ""
			if installed {
				if old.RollbackImage != "" {
					prior.CurrentPin, err = priorPackage(current, old.SHA256)
					if err != nil {
						return nil, err
					}
					if old.InstalledEngine != "" && prior.CurrentPin != old.InstalledEngine {
						return nil, bad("Current package pin differs from the installation receipt.")
					}
				} else if current != "" || old.InstalledEngine != "" && rollback != "" {
					return nil, bad("Original rollback identity is missing.")
				}
				if old.Deactivated || old.RollbackImage != "" && old.RollbackImage != rollback || p.verifyFiles(old) != nil {
					return nil, bad("Original installation receipt or image identity differs.")
				}
				if b, err := config.ReadManagedFile(p.binary); err != nil || digest(b) != old.SHA256 {
					return nil, bad("Original executable differs from its receipt.")
				}
			}
		}
		if err := p.verifyDocker(ctx, prior, p.installHostState); err != nil {
			return nil, err
		}
		report["engine_image"] = engine.ReleaseEngine
	}
	if p.DryRun {
		return report, nil
	}
	step = "receipt"
	if p.Mode != "service" && updater.HasPending(p.data) {
		if p.Gateway != nil {
			return nil, bad("Complete the pending update before desktop setup.")
		}
		if _, installed, loadErr := p.load(); loadErr != nil || !installed {
			return nil, bad("Invalid pending installation.")
		}
		if err = updater.Offline(p.data, p.binary, true); err != nil {
			return nil, err
		}
	}
	old, installed, err := p.load()
	if err != nil {
		return nil, err
	}
	if p.Distribution == nil {
		latest, e := config.Load(p.data)
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return nil, e
		}
		if latest.Backend != p.backend {
			return nil, bad("Runtime changed during installation.")
		}
	}
	if installed && old.Installing && p.Uninstall {
		return nil, bad("Finish the interrupted installation before removing it.")
	}
	if p.Uninstall {
		err = p.provision(ctx, func(*transaction) error { return p.uninstall(ctx, old, installed, report) })
	} else {
		step = "install"
		err = p.install(ctx, old, installed, report)
	}
	if err != nil {
		return nil, err
	}
	if p.Uninstall {
		return report, nil
	}
	if cfg, e := config.Load(p.data); e == nil {
		report["gateway_name"], report["dashboard_url"] = cfg.DisplayName(), cfg.ControlURL()
		report["dashboard_status"] = "seenzus-gateway status --target local"
	}
	if p.OpenWeb != nil {
		step = "browser"
		if err = p.openLocal(report); err != nil {
			return report, err
		}
	}
	return report, nil
}

func atomicFile(name string, data []byte, mode os.FileMode) error {
	if err := checkPath(name); err != nil {
		return err
	}
	dir := filepath.Dir(name)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f, e := os.CreateTemp(dir, ".seenzus-gateway-install-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(data); e == nil {
		e = f.Chmod(mode)
	}
	if e == nil {
		e = f.Sync()
	}
	if closeErr := f.Close(); e == nil {
		e = closeErr
	}
	if e != nil {
		return e
	}
	return os.Rename(f.Name(), name)
}

func installDefaults() (config.Settings, error) {
	defaults, err := config.Defaults()
	if err != nil {
		return defaults, err
	}
	if defaults.EnginePort == 8123 {
		defaults.EnginePort = 18123
	}
	defaults.Desired = false
	return defaults, nil
}

func (p plan) initData(reservation string) error {
	defaults, err := installDefaults()
	if err != nil {
		return err
	}
	if err = config.InitInstall(p.data, defaults, reservation); err != nil {
		return err
	}
	if reservation != "" {
		cfg, e := config.Load(p.data)
		if e != nil || cfg.InstallID != reservation || cfg.Initializing {
			return bad("Installation reservation changed.")
		}
		return atomicFile(p.stamp(), []byte(digest([]byte(p.data+"\n"+p.binary))), 0600)
	}
	return nil
}

func (p plan) install(ctx context.Context, old receipt, installed bool, report map[string]any) error {
	if p.Gateway != nil && installed && (old.SHA256 != p.Gateway.SHA256 || old.Deactivated) {
		return bad("Use the original gateway package or the supported update path.")
	}
	// Check the compatibility package's host runtime before reserving an identity.
	if p.Gateway != nil && p.Distribution == nil {
		cfg, err := config.Load(p.data)
		if errors.Is(err, os.ErrNotExist) {
			cfg, err = installDefaults()
		}
		if err != nil {
			return err
		}
		backend, err := p.hostRuntime(cfg)
		if err != nil {
			return err
		}
		if backend != nil {
			if err := backend.Preflight(ctx); err != nil {
				return p.failure("preflight", err)
			}
		}
	}
	return p.provision(ctx, func(tx *transaction) error {
		p.tx = tx
		return p.applyInstall(ctx, old, installed, report)
	})
}

func (p plan) installFiles(old receipt, installed bool) (receipt, []byte, error) {
	var binary []byte
	var err error
	if g := p.Gateway; g != nil {
		binary = g.Bytes
		if digest(binary) != g.SHA256 {
			return receipt{}, nil, ErrIntegrity
		}
	} else {
		source, e := os.Executable()
		if e != nil {
			return receipt{}, nil, e
		}
		binary, err = os.ReadFile(source)
		if err != nil {
			return receipt{}, nil, err
		}
	}
	r := receipt{Binary: p.binary, Data: p.data, Mode: p.Mode, Scope: p.Scope, SHA256: digest(binary), AddedPath: old.AddedPath, PathWasMissing: old.PathWasMissing, Hosts: old.Hosts}
	if engine.IsDocker(p.backend) && engine.ReleaseEngine != "" {
		r.RollbackImage = os.Getenv("SEENZUS_GATEWAY_RETAIN_LOCAL_ID")
		if r.RollbackImage != "" {
			r.InstalledEngine = engine.ReleaseEngine
		}
	}
	if installed && old.SHA256 != r.SHA256 {
		return receipt{}, nil, bad("Uninstall the previous binary without --purge-data before installing another version.")
	}
	if old.Deactivated {
		return receipt{}, nil, bad("Finish the previous uninstall before reinstalling.")
	}
	if p.launcher != "" {
		r.LauncherSHA256 = digest([]byte(launcherScript))
	}
	if p.unit != "" {
		r.UnitSHA256 = digest(p.unitBytes())
	}
	// Reserve only absent targets. An interrupted first install may replay
	// the same package, but never adopt a pre-existing or modified file.
	if !installed {
		for _, path := range []string{p.binary, p.launcher, p.unit} {
			if path != "" {
				if _, e := os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
					return receipt{}, nil, bad("Installation target is already occupied: " + path)
				}
			}
		}
	} else if old.Installing {
		if old.Backend != p.backend || old.UnitSHA256 != r.UnitSHA256 || old.LauncherSHA256 != r.LauncherSHA256 || old.InstalledEngine != r.InstalledEngine || old.RollbackImage != r.RollbackImage {
			return receipt{}, nil, bad("Resume using the original installer and runtime.")
		}
		r.Installing = true
		r.InitializingID, r.Backend = old.InitializingID, old.Backend
	}
	return r, binary, nil
}

func (p plan) applyInstall(ctx context.Context, old receipt, installed bool, report map[string]any) error {
	r, binary, err := p.installFiles(old, installed)
	if err != nil {
		return err
	}
	if !installed {
		r.Installing = true
		r.Backend = p.backend
		if _, e := config.Load(p.data); errors.Is(e, os.ErrNotExist) {
			r.InitializingID = "seenzus-gateway-" + rand.Text()
		} else if e != nil {
			return e
		}
		intent, _ := json.Marshal(r)
		if err = p.replace("receipt", intent, 0600, ""); err != nil {
			return err
		}
	}
	if err = p.replace("binary", binary, 0755, old.SHA256); err != nil {
		return p.failure("binary", err)
	}
	if p.launcher != "" {
		if err = p.replace("launcher", []byte(launcherScript), 0600, old.LauncherSHA256); err != nil {
			return err
		}
	}
	if p.unit != "" {
		unit := p.unitBytes()
		if err = p.replace("unit", unit, 0644, old.UnitSHA256); err != nil {
			return err
		}
	}
	if installed && r.InitializingID == "" {
		if _, e := config.Load(p.data); e != nil {
			return bad("Restore the installed gateway configuration.")
		}
	}
	if err = p.initData(r.InitializingID); err != nil {
		return p.failure("data", err)
	}
	expected, err := config.Load(p.data)
	if err != nil {
		return err
	}
	prior := hostState{Desired: expected.Desired, Backend: expected.Backend, Generation: expected.Generation,
		DockerTarget: expected.DockerTarget, ActivationTarget: p.dockerTarget}
	host, e := p.installHostState(ctx, installed)
	if e != nil {
		return e
	}
	prior.Registered, prior.Running, prior.Enabled = host.Registered, host.Running, host.Enabled
	if p.tx.switchRuntime == nil {
		backend, e := p.hostRuntime(expected)
		if e != nil {
			return e
		}
		if backend != nil {
			prior.Engine, e = engine.CaptureRuntime(ctx, backend)
			if e != nil {
				return e
			}
			prior.EnginePort, prior.BrokerPort = expected.EnginePort, expected.BrokerPort
		}
	}
	journal := p.tx.state
	if expected.InstallID == "" || journal.Identity != "" && expected.InstallID != journal.Identity {
		return bad("Gateway changed before activation.")
	}
	journal.Identity, journal.Host, journal.Phase = expected.InstallID, &prior, "activating"
	if p.tx.switchRuntime != nil {
		journal.Phase = "trial"
	}
	if err = p.tx.save(); err != nil {
		return err
	}
	if p.tx.switchRuntime != nil {
		if err = p.tx.switchRuntime(prior); err != nil {
			return err
		}
		expected.Backend, expected.Generation = p.backend, rand.Text()
		if !engine.IsDocker(p.backend) && (p.Sandbox == "" || p.backend != engine.NativeBackend(runtime.GOOS)) {
			backend, e := engine.ResolveRuntime(engine.New(p.data, filepath.Join(p.data, "deploy"), expected.EnginePort, expected.BrokerPort), p.backend)
			if e != nil {
				return e
			}
			if err = backend.Preflight(ctx); err != nil {
				return err
			}
		}
	}
	matched := false
	if err = config.Update(p.data, func(s *config.Settings) {
		if s.InstallID == expected.InstallID && s.Backend == prior.Backend && s.Generation == prior.Generation && s.DockerTarget == prior.DockerTarget {
			matched = true
			if p.dockerTarget != "" {
				s.DockerTarget = p.dockerTarget
			}
			s.Desired, s.Backend, s.Generation = true, expected.Backend, expected.Generation
		}
	}); err != nil {
		return err
	}
	if !matched {
		return bad("Gateway changed before activation.")
	}
	if p.Sandbox == "" && p.Mode != "service" && p.Distribution == nil {
		report["checks"] = p.checks(ctx)
	}
	if err = p.startHost(ctx, installed); err != nil {
		return p.failure("start", err)
	}
	if p.Mode == "service" && engine.IsDocker(p.backend) {
		report["checks"] = map[string]bool{"docker": true, "compose": true}
	}
	if p.Doctor != nil {
		if err = p.ready(ctx, expected); err != nil {
			return p.failure("doctor", err)
		}
		cfg, e := config.Load(p.data)
		if e != nil || cfg.InstallID != expected.InstallID || cfg.Generation != expected.Generation || cfg.Backend != expected.Backend {
			return bad("Gateway changed during activation.")
		}
	}
	if p.Mode == "task" {
		if err = p.editPath(&r, false); err != nil {
			return p.failure("path", err)
		}
	}
	if !p.NoHosts && (p.Mode == "task" || p.Mode == "service") {
		result, e := hostmap.ApplyGuarded(ctx, p.Sandbox, false, func(before, after, lease string) error {
			journal.Changes.HostsLease = lease
			journal.Changes.Hosts = &fingerprints{Before: before, After: after}
			return p.tx.save()
		})
		report["hosts"] = result
		if e != nil {
			if journal.Changes.Hosts != nil {
				return e
			}
			report["hosts_warning"] = e.Error()
		} else if result == "added" {
			r.Hosts = true
		}
	}
	r.Installing, r.InitializingID, r.Backend = false, "", p.backend
	state, err := json.Marshal(r)
	if err != nil {
		return err
	}
	previous, err := config.ReadManagedFile(p.state)
	if err != nil {
		return err
	}
	return p.replace("receipt", state, 0600, digest(previous))
}

func (p plan) checks(ctx context.Context) map[string]bool {
	checks := map[string]bool{}
	cfg, err := config.Load(p.data)
	if err != nil {
		return checks
	}
	backend, err := engine.ResolveRuntime(engine.New(p.data, filepath.Join(p.data, "deploy"), cfg.EnginePort, cfg.BrokerPort), cfg.Backend)
	if err != nil {
		return checks
	}
	checks[backend.Info().Backend] = backend.Preflight(ctx) == nil
	if p.Mode == "systemd" {
		_, err := exec.LookPath("avahi-publish-address")
		checks["avahi"] = err == nil
		_, err = os.Stat("/dev/serial")
		checks["serial_available"] = err == nil
		_, err = exec.LookPath("bluetoothctl")
		checks["bluez"] = err == nil
	}
	if p.Mode == "launchd" {
		_, err := os.Stat("/usr/bin/dns-sd")
		checks["dns_sd"] = err == nil
	}
	return checks
}

func (p plan) verifyFiles(r receipt) error {
	for name, sha := range map[string]string{p.binary: r.SHA256, p.launcher: r.LauncherSHA256, p.unit: r.UnitSHA256} {
		if name == "" {
			continue
		}
		b, e := config.ReadManagedFile(name)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return e
		}
		if digest(b) != sha {
			return bad("Refusing to remove a modified file: " + name)
		}
	}
	return nil
}

func (p plan) uninstall(ctx context.Context, r receipt, installed bool, report map[string]any) error {
	if p.PurgeData && !p.ownsData() {
		if _, err := os.Lstat(p.data); !errors.Is(err, os.ErrNotExist) {
			return bad("Only a data directory created by this installer can be purged.")
		}
	}
	if p.PurgeData && p.ownsData() {
		if _, err := purgeInventory(p.data); err != nil {
			return err
		}
	}
	if installed {
		if err := p.verifyFiles(r); err != nil {
			return err
		}
		if p.Sandbox == "" && !r.Deactivated {
			if err := p.down(ctx); err != nil {
				return err
			}
		}
		if r.Hosts && !p.NoHosts {
			result, e := hostmap.Apply(ctx, p.Sandbox, true)
			report["hosts"] = result
			if e != nil {
				return e
			}
		}
		if p.Mode == "task" && r.AddedPath {
			if err := p.editPath(&r, true); err != nil {
				return err
			}
		}
		if p.Sandbox == "" && !r.Deactivated {
			if err := p.deactivate(ctx); err != nil {
				return err
			}
			r.Deactivated = true
			state, _ := json.Marshal(r)
			if err := atomicFile(p.state, state, 0600); err != nil {
				return err
			}
		}
		for _, name := range []string{p.unit, p.launcher, p.binary, p.state} {
			if name == "" {
				continue
			}
			if err := removeInstalled(name); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	if p.PurgeData && p.ownsData() {
		return p.purge()
	}
	return nil
}

func (p plan) checkUnit(ctx context.Context) (bool, error) {
	args := []string{"show", "--property=FragmentPath,DropInPaths,LoadState", "seenzus-gateway.service"}
	if p.Scope == "user" {
		args = append([]string{"--user"}, args...)
	}
	data, err := exec.CommandContext(ctx, "/usr/bin/systemctl", args...).Output()
	if err != nil {
		return false, fmt.Errorf("checking the active systemd unit: %w", err)
	}
	return p.verifyUnit(string(data))
}

func (p plan) down(ctx context.Context) error {
	// Refuse a foreign unit before stopping the gateway or its engine.
	// deactivate rechecks the identity immediately before disabling it.
	if p.Mode == "systemd" && p.Scope == "system" {
		if _, err := p.checkUnit(ctx); err != nil {
			return err
		}
	}
	if _, e := os.Stat(filepath.Join(p.data, "config.json")); errors.Is(e, os.ErrNotExist) {
		return nil
	}
	cfg, err := config.Load(p.data)
	if err != nil {
		return err
	}
	lock := flock.New(filepath.Join(p.data, ".daemon.lock"))
	idle, err := lock.TryLock()
	if err != nil {
		return err
	}
	if idle {
		defer lock.Unlock()
		engineClient := engine.New(p.data, filepath.Join(p.data, "deploy"), cfg.EnginePort, cfg.BrokerPort)
		backend, err := engine.ResolveRuntime(engineClient, cfg.Backend)
		if err != nil {
			return err
		}
		if _, err = os.Stat(filepath.Join(p.data, "deploy", "compose.base.yml")); engine.IsDocker(cfg.Backend) && errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return backend.Stop(ctx)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, exe, "down", "--target", "local", "--json")
	cmd.Env = append(os.Environ(), "SEENZUS_GATEWAY_HOME="+p.data)
	config.HideWindow(cmd)
	if err = cmd.Run(); err != nil {
		return fmt.Errorf("could not stop the managed gateway: %w", err)
	}
	wait, stop := context.WithTimeout(ctx, 45*time.Second)
	defer stop()
	idle, err = lock.TryLockContext(wait, 100*time.Millisecond)
	if !idle || err != nil {
		return errors.New("gateway is still shutting down")
	}
	return lock.Unlock()
}
