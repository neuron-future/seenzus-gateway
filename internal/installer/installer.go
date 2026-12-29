// Package installer manages only machine-local resources. It has no remote API.
package installer

import (
	"bytes"
	"context"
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
}

type plan struct {
	Options
	binary, data, unit, launcher, state string
	sid, wscript                        string
}

type receipt struct {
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

func Run(ctx context.Context, opts Options) (any, error) {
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
	if !p.Uninstall && engine.ReleaseEngine != "" {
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
		if err := engine.VerifyInstallEngine(ctx, p.data, os.Getenv("SEENZUS_GATEWAY_INSTALL_ENGINE"), p.Mode == "service" || p.Scope == "system", prior); err != nil {
			return nil, err
		}
		report["engine_image"] = engine.ReleaseEngine
	}
	if p.DryRun {
		return report, nil
	}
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
	lock := flock.New(p.state + ".lock")
	locked, err := lock.TryLock()
	if err != nil || !locked {
		return nil, config.NewError(4, "install_busy", "Cannot lock this installation. Check permissions and concurrent installs.")
	}
	// Keep the empty lock file so a concurrent installer cannot acquire a
	// different inode between Unlock and Remove.
	defer lock.Unlock()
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
	if p.Mode != "service" && updater.HasPending(p.data) {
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
	if p.Uninstall {
		if err = p.uninstall(ctx, old, installed, report); err != nil {
			return nil, err
		}
	} else if err = p.install(ctx, old, installed, report); err != nil {
		return nil, err
	} else if cfg, e := config.Load(p.data); e == nil {
		report["gateway_name"], report["dashboard_url"] = cfg.DisplayName(), cfg.ControlURL()
		report["dashboard_status"] = "seenzus-gateway status --target local"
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

type changes []func() error

func (c *changes) replace(name string, data []byte, mode os.FileMode, expected string) error {
	old, err := config.ReadManagedFile(name)
	if err == nil {
		if expected == "" || digest(old) != expected {
			return bad("An existing file is unmanaged or has changed: " + name)
		}
		if bytes.Equal(old, data) {
			return nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := atomicFile(name, data, mode); err != nil {
		return err
	}
	*c = append(*c, func() error {
		if old == nil {
			return os.Remove(name)
		}
		return atomicFile(name, old, mode)
	})
	return nil
}

func (p plan) initData(c *changes) error {
	defaults, err := config.Defaults()
	if err != nil {
		return err
	}
	if defaults.EnginePort == 8123 {
		defaults.EnginePort = 18123
	}
	defaults.Desired = true
	existing, err := config.Load(p.data)
	fresh := errors.Is(err, os.ErrNotExist)
	if !fresh && err != nil {
		return err
	}
	if err = config.Init(p.data, defaults); err != nil {
		return err
	}
	if fresh {
		if err = atomicFile(p.stamp(), []byte(digest([]byte(p.data+"\n"+p.binary))), 0600); err != nil {
			return err
		}
	} else if !existing.Desired {
		if err = config.Update(p.data, func(s *config.Settings) { s.Desired = true }); err != nil {
			return err
		}
		*c = append(*c, func() error { return config.Update(p.data, func(s *config.Settings) { s.Desired = false }) })
	}
	return nil
}

func (p plan) install(ctx context.Context, old receipt, installed bool, report map[string]any) (err error) {
	source, err := os.Executable()
	if err != nil {
		return err
	}
	binary, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	r := receipt{Binary: p.binary, Data: p.data, Mode: p.Mode, Scope: p.Scope, SHA256: digest(binary), AddedPath: old.AddedPath, PathWasMissing: old.PathWasMissing, Hosts: old.Hosts}
	if engine.ReleaseEngine != "" {
		r.RollbackImage = os.Getenv("SEENZUS_GATEWAY_RETAIN_LOCAL_ID")
		if r.RollbackImage != "" {
			r.InstalledEngine = engine.ReleaseEngine
		}
	}
	var undo changes
	defer func() {
		if err != nil {
			for i := len(undo) - 1; i >= 0; i-- {
				if e := undo[i](); e != nil {
					err = errors.Join(err, e)
				}
			}
		}
	}()
	if installed && old.SHA256 != r.SHA256 {
		return bad("Uninstall the previous binary without --purge-data before installing another version.")
	}
	if old.Deactivated {
		return bad("Finish the previous uninstall before reinstalling.")
	}
	if err = undo.replace(p.binary, binary, 0755, old.SHA256); err != nil {
		return err
	}
	if p.launcher != "" {
		r.LauncherSHA256 = digest([]byte(launcherScript))
		if err = undo.replace(p.launcher, []byte(launcherScript), 0600, old.LauncherSHA256); err != nil {
			return err
		}
	}
	if p.unit != "" {
		unit := p.unitBytes()
		r.UnitSHA256 = digest(unit)
		if err = undo.replace(p.unit, unit, 0644, old.UnitSHA256); err != nil {
			return err
		}
	}
	if err = p.initData(&undo); err != nil {
		return err
	}
	if p.Mode == "task" {
		if err = p.editPath(&r, false, &undo); err != nil {
			return err
		}
	}
	state, err := json.Marshal(r)
	if err != nil {
		return err
	}
	previous := ""
	if installed {
		bytes, readErr := config.ReadManagedFile(p.state)
		if readErr != nil {
			return readErr
		}
		previous = digest(bytes)
	}
	if err = undo.replace(p.state, state, 0600, previous); err != nil {
		return err
	}
	if p.Sandbox == "" {
		if p.Mode != "service" {
			report["checks"] = p.checks(ctx)
		}
		if err = p.activate(ctx, installed); err != nil {
			return err
		}
		if p.Mode == "service" {
			report["checks"] = map[string]bool{"docker": true, "compose": true}
		}
	}
	if !p.NoHosts && (p.Mode == "task" || p.Mode == "service") {
		result, e := hostmap.Apply(ctx, p.Sandbox, false)
		report["hosts"] = result
		if e != nil {
			report["hosts_warning"] = e.Error()
		} else if result == "added" && !r.Hosts {
			// A pre-existing mapping may belong to another installation.
			// Claim only a line actually added by this operation.
			r.Hosts = true
			owned, _ := json.Marshal(r)
			if e = atomicFile(p.state, owned, 0600); e != nil {
				_, rollback := hostmap.Apply(ctx, p.Sandbox, true)
				report["hosts_warning"] = errors.Join(e, rollback).Error()
			}
		}
	}
	return nil
}

func (p plan) checks(ctx context.Context) map[string]bool {
	checks := map[string]bool{}
	if docker, err := engine.DockerPath(); err == nil {
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		check, e := engine.DockerCommand(probe, docker, "version", "--format", "{{.Server.Version}}")
		if e != nil {
			checks["docker"] = false
			return checks
		}
		config.HideWindow(check)
		checks["docker"] = check.Run() == nil
	} else {
		checks["docker"] = false
	}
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
			if err := p.editPath(&r, true, nil); err != nil {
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
		if _, err = os.Stat(filepath.Join(p.data, "deploy", "compose.base.yml")); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return engineClient.Down(ctx)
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
