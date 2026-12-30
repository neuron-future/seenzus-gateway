package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Set by the hosted builder, independently of flags, environment and mutable settings.
var ReleaseEngine string

type imageProbe func(...string) (string, error)

func verifyPinnedImage(run imageProbe, pin, selected, configured, arch string) error {
	return verifyImages(run, pin, selected, configured, arch, "", config.BuiltinEngine)
}

var imageID = regexp.MustCompile("^sha256:[a-f0-9]{64}$")

// MissingImage carries the validated pin, target and daemon identity. Docker
// diagnostics may contain credentials or paths and must never reach the CLI.
type MissingImage struct {
	arch, pin, daemon string
	target            installDocker
}

func (*MissingImage) Error() string {
	return "The pinned engine image is missing from this Docker daemon."
}

func (m *MissingImage) Suggestion() string {
	return fmt.Sprintf("Ask the user to confirm the pull. Docker may use saved credentials or a credential helper. For anonymous access, use a configuration without credentials or helpers and verify the daemon is unchanged. With the same user and Docker context, run docker pull --platform linux/%s %s then repeat the original dry-run.", m.arch, m.pin)
}

func absent(raw string, err error, pin string) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || strings.TrimSpace(raw) != "" {
		return false
	}
	line := strings.TrimSuffix(strings.TrimSuffix(string(exit.Stderr), "\n"), "\r")
	return line == "Error response from daemon: No such image: "+pin || line == "Error: No such image: "+pin
}

var daemonID = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")

func healthyDaemon(run imageProbe, arch string) string {
	raw, err := run("info", "--format", "{{.ID}} {{.OSType}}/{{.Architecture}}")
	id, platform, ok := strings.Cut(strings.TrimSpace(raw), " ")
	if err != nil || !ok || !daemonID.MatchString(id) {
		return ""
	}
	if arch == "amd64" && (platform == "linux/x86_64" || platform == "linux/amd64") ||
		arch == "arm64" && (platform == "linux/aarch64" || platform == "linux/arm64") {
		return id
	}
	return ""
}

// A missing-looking error alone is insufficient. Repeat the read-only probes
// between two health checks on the same Linux daemon, without changing tags.
func confirmMissing(run imageProbe, pin, arch string) string {
	id := healthyDaemon(run, arch)
	if id == "" {
		return ""
	}
	existing, err := run("image", "ls", "--quiet", "--no-trunc", config.BuiltinEngine)
	if err != nil || strings.TrimSpace(existing) != "" {
		return ""
	}
	raw, err := run("image", "inspect", "--format", "{{json .}}", pin)
	if absent(raw, err, pin) && healthyDaemon(run, arch) == id {
		return id
	}
	return ""
}

// Only a separately confirmed personal rollback image can remain under
// the old tag. It is never selected for Compose or used as a pull fallback.
func verifyImages(run imageProbe, pin, selected, configured, arch, rollback, localTag string) error {
	if !config.ValidEngineImage(pin) || !strings.HasPrefix(pin, config.EngineRepository+"@sha256:") || selected != pin ||
		configured != "" && configured != pin || rollback != "" && (!imageID.MatchString(rollback) || configured != "") {
		return errors.New("engine reference conflict: retain the existing installation and restore its verified configuration or use its matching release")
	}
	existing, err := run("image", "ls", "--quiet", "--no-trunc", localTag)
	if err != nil {
		return errors.New("cannot check the local engine tag")
	}
	if rollback != "" && strings.TrimSpace(existing) != rollback && strings.TrimSpace(existing) != strings.TrimPrefix(rollback, "sha256:") {
		return errors.New("old image ID changed or missing; keep the original installation")
	}
	var id string
	for _, ref := range []string{localTag, pin} {
		if ref == localTag && strings.TrimSpace(existing) == "" {
			continue
		}
		raw, err := run("image", "inspect", "--format", "{{json .}}", ref)
		if err != nil {
			if ref == pin && strings.TrimSpace(existing) == "" && absent(raw, err, pin) {
				if id := confirmMissing(run, pin, arch); id != "" {
					return &MissingImage{arch: arch, pin: pin, daemon: id}
				}
			}
			return errors.New("cannot verify local engine image")
		}
		var image struct {
			ID               string
			RepoTags         []string
			RepoDigests      []string
			Os, Architecture string
			Config           struct {
				Entrypoint []string
				Labels     map[string]string
			}
		}
		if json.Unmarshal([]byte(raw), &image) != nil || image.ID == "" || image.Os != "linux" || image.Architecture != arch {
			return errors.New("cannot confirm engine architecture or ID")
		}
		if ref == localTag && rollback != "" {
			legacy := strings.Replace("https://github.com/neuron-future/seenzus-gateway-releases/releases", "-releases/", "-ota/", 1)
			// Docker Desktop may report the local tag's own ID as a digest.
			// Accept only that single reference for the independently confirmed ID.
			localDigest := slices.Equal(image.RepoTags, []string{localTag}) &&
				slices.Equal(image.RepoDigests, []string{"seenzus-gateway-engine@" + rollback})
			if image.ID != rollback || (len(image.RepoDigests) != 0 && !localDigest) ||
				image.Config.Labels["org.opencontainers.image.documentation"] != legacy ||
				!slices.Equal(image.Config.Entrypoint, []string{"/bin/sh", "/usr/local/bin/seenzus-gateway-engine-entry"}) {
				return errors.New("cannot verify original local rollback image")
			}
			continue
		}
		if !slices.Contains(image.RepoDigests, pin) || id != "" && image.ID != id || image.ID == rollback {
			return errors.New("engine digest or platform conflict: keep the existing image and installation, verify the matching ZIP or use a clean Docker environment")
		}
		id = image.ID
	}
	return nil
}

func VerifyReleaseEngine(ctx context.Context, root, selected string, machine bool) error {
	var rollback string
	if !machine && ReleaseEngine != "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		b, err := config.ReadManagedFile(exe + ".install.json")
		if err == nil {
			var receipt struct{ Binary, Data, RollbackImage string }
			if json.Unmarshal(b, &receipt) != nil || receipt.Binary != exe || receipt.Data != root {
				return errors.New("invalid installed engine receipt")
			}
			rollback = receipt.RollbackImage
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return VerifyInstallEngine(ctx, root, selected, machine, Retention{ID: rollback})
}

// A second manual replacement keeps ID for rollback but checks the
// running container against the previous signed package, never the next.
type Retention struct {
	ID, CurrentPin          string
	Installed, AfterRemoval bool
}

// InstallPullError exposes only public release metadata, never Docker output.
type InstallPullError struct {
	Command      string
	Verification bool
}

func (e *InstallPullError) Error() string {
	message := "Pinned engine download failed. Check Docker and GHCR connectivity."
	if e.Verification {
		message = "Engine verification failed. Check the Docker context, digest, platform and Compose configuration. Keep existing images."
	}
	return message + " In the original Docker context run " + e.Command + " then repeat the dry-run."
}

// PullForInstall is only called under the user installation lock after consent.
// The read-only gate remains the sole way to obtain a usable MissingImage.
func (m *MissingImage) PullForInstall(ctx context.Context, root string) error {
	if m.pin != ReleaseEngine || !config.ValidEngineImage(m.pin) || !strings.HasPrefix(m.pin, config.EngineRepository+"@sha256:") ||
		m.arch != runtime.GOARCH || !daemonID.MatchString(m.daemon) {
		return errors.New("invalid install engine pin")
	}
	failure := &InstallPullError{Command: "docker pull --platform linux/" + m.arch + " " + m.pin}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	health := func() string { return healthyDaemon(m.target.probe(ctx), m.arch) }
	if m.target.host == "" || health() != m.daemon {
		failure.Verification = true
		return failure
	}
	cmd, err := m.target.command(ctx, "pull", "--platform", "linux/"+m.arch, m.pin)
	if err != nil {
		return failure
	}
	config.HideWindow(cmd)
	if cmd.Run() != nil {
		return failure
	}
	if m.target.verifyInstallEngine(ctx, root, m.pin, false, Retention{}) != nil || health() != m.daemon {
		failure.Verification = true
		return failure
	}
	return nil
}

type installDocker struct{ bin, host string }

// Resolve a mutable context only once. Local sockets need no per-context TLS
// or SSH state. Other transports remain eligible for read-only checks only.
func VerifyPersonalInstallEngine(ctx context.Context, root, selected string) (string, error) {
	bin, err := DockerPath()
	if err != nil {
		return "", err
	}
	target := localInstallDocker(ctx, bin)
	err = target.verifyInstallEngine(ctx, root, selected, false, Retention{})
	var missing *MissingImage
	if errors.As(err, &missing) {
		return target.identity(missing.daemon), err
	}
	if err != nil {
		return "", err
	}
	// Cached installs also hand off to a separately launched daemon.
	id := target.currentIdentity(ctx)
	if id == "" {
		return "", errDockerTarget
	}
	return id, nil
}

var errDockerTarget = errors.New("Cannot confirm the installed Docker endpoint and daemon. Restore the original local Docker context.")

func localInstallDocker(ctx context.Context, bin string) installDocker {
	target := installDocker{bin: bin}
	raw, err := target.probe(ctx)("context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	host := strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r")
	if err == nil && localDockerHost(host) {
		target.host = host
	}
	return target
}

// Settings can constrain the target but must never supply a socket address.
func (d installDocker) identity(daemon string) string {
	if d.host == "" || daemon == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(d.host+"\n"+daemon)))
}

func (d installDocker) currentIdentity(ctx context.Context) string {
	if d.host == "" {
		return ""
	}
	return d.identity(healthyDaemon(d.probe(ctx), runtime.GOARCH))
}

func boundDocker(ctx context.Context, bin, expected string) (installDocker, error) {
	if expected == "" {
		return installDocker{bin: bin}, nil
	}
	d := localInstallDocker(ctx, bin)
	if d.currentIdentity(ctx) != expected {
		return installDocker{}, errDockerTarget
	}
	return d, nil
}

func localDockerHost(host string) bool {
	if strings.ContainsAny(host, "\x00\r\n") {
		return false
	}
	if runtime.GOOS == "windows" {
		pipe, ok := strings.CutPrefix(host, "npipe:////./pipe/")
		return ok && pipe != "" && pipe != "." && pipe != ".." && !strings.ContainsAny(pipe, "/\\:")
	}
	path, ok := strings.CutPrefix(host, "unix://")
	return ok && filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/"
}

func (d installDocker) command(ctx context.Context, args ...string) (*exec.Cmd, error) {
	cmd, err := DockerCommand(ctx, d.bin, args...)
	if err != nil || d.host == "" {
		return cmd, err
	}
	// DOCKER_CONTEXT takes priority over DOCKER_HOST. Keep registry settings,
	// but never let inherited connection options override the captured host.
	cmd.Env = slices.DeleteFunc(cmd.Env, func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "DOCKER_CONTEXT", "DOCKER_HOST", "DOCKER_TLS", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH":
			return true
		}
		return false
	})
	cmd.Env = append(cmd.Env, "DOCKER_HOST="+d.host)
	return cmd, nil
}

func (d installDocker) probe(ctx context.Context) imageProbe {
	return func(args ...string) (string, error) {
		cmd, err := d.command(ctx, args...)
		if err != nil {
			return "", err
		}
		config.HideWindow(cmd)
		out, err := cmd.Output()
		return string(out), err
	}
}

func VerifyInstallEngine(ctx context.Context, root, selected string, machine bool, prior Retention) error {
	return (installDocker{}).verifyInstallEngine(ctx, root, selected, machine, prior)
}

func (d installDocker) verifyInstallEngine(ctx context.Context, root, selected string, machine bool, prior Retention) error {
	rollback := prior.ID
	if ReleaseEngine == "" {
		return nil
	}
	settings, err := config.Load(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dirName := filepath.Join(root, "deploy")
	if err = deploy.CheckReleaseTemplates(dirName, machine); err != nil {
		return err
	}
	if rollback != "" && (machine || !deploy.LegacyFull(dirName)) || deploy.LegacyFull(dirName) && settings.InstallID == "" {
		return errors.New("rollback image requires a recognized personal installation")
	}
	if d.bin == "" {
		d.bin, err = DockerPath()
		if err != nil {
			return err
		}
	}
	run := d.probe(ctx)
	// A pull cannot fix Compose errors. Defer only the confirmed absence
	// until the remaining read-only checks have succeeded.
	imageErr := verifyImages(run, ReleaseEngine, selected, settings.EngineImage, runtime.GOARCH, "", config.BuiltinEngine)
	var missing *MissingImage
	if imageErr != nil && !errors.As(imageErr, &missing) {
		return imageErr
	}
	if rollback != "" || deploy.LegacyFull(dirName) {
		if err = verifyImages(run, ReleaseEngine, selected, settings.EngineImage, runtime.GOARCH, rollback, "seenzus-gateway-engine:2026.12.1"); err != nil {
			return err
		}
	}
	if prior.Installed || prior.AfterRemoval {
		project := (&Client{Root: root}).Project()
		container, err := run("ps", "--quiet", "--no-trunc", "--filter", "label=com.docker.compose.project="+project, "--filter", "label=com.docker.compose.service=seenzus-gateway-engine")
		if prior.AfterRemoval {
			if err != nil || strings.TrimSpace(container) != "" {
				return errors.New("missing receipt while engine may still be running; verify removal before continuing")
			}
		} else {
			if err != nil || !imageID.MatchString("sha256:"+strings.TrimSpace(container)) {
				return errors.New("cannot identify a unique running engine for this installation")
			}
			active, err := run("container", "inspect", "--format", "{{.Image}}", strings.TrimSpace(container))
			if err != nil {
				return errors.New("cannot inspect running engine")
			}
			expected := rollback
			if pin := prior.CurrentPin; pin != "" {
				if !config.ValidEngineImage(pin) || !strings.HasPrefix(pin, config.EngineRepository+"@sha256:") {
					return errors.New("invalid current package engine reference")
				}
				var info struct {
					ID, Os, Architecture string
					RepoDigests          []string
				}
				raw, err := run("image", "inspect", "--format", "{{json .}}", pin)
				if err != nil || json.Unmarshal([]byte(raw), &info) != nil || !imageID.MatchString(info.ID) || info.ID == rollback || info.Os != "linux" || info.Architecture != runtime.GOARCH || !slices.Contains(info.RepoDigests, pin) {
					return errors.New("cannot verify engine of current signed package; keep existing installation")
				}
				expected = info.ID
			}
			if strings.TrimSpace(active) != expected {
				return errors.New("running engine differs from the verified current installation")
			}
		}
	}
	// Preview the exact installed baseline, including both machine services.
	// Other installations use a scratch tree so preview never changes user data.
	dir := dirName
	if !deploy.StockBaseline(dirName) {
		dir, err = os.MkdirTemp("", "gateway-preview-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if machine && deploy.BaselineMachine(dirName) {
			for _, name := range []string{"compose.machine.yml", "engine_guard.py"} {
				b, e := os.ReadFile(filepath.Join(dirName, name))
				if e != nil {
					return e
				}
				if e = os.WriteFile(filepath.Join(dir, name), b, 0600); e != nil {
					return e
				}
			}
			if !deploy.BaselineMachine(dir) {
				return errors.New("machine template changed during preview")
			}
		}
		if err = deploy.Materialize(dir); err != nil {
			return err
		}
	} else if err = deploy.CheckReleaseTemplates(dirName, machine); err != nil {
		return err
	}
	// Personal legacy YAML may have CRLF line endings. Resolve its
	// exact bytes with the new pin in scratch, never rewrite the data root.
	if !machine && deploy.LegacyFull(dirName) {
		from := filepath.Join(dirName, "compose.base.yml")
		b, err := os.ReadFile(from)
		if err != nil {
			return err
		}
		if err = os.WriteFile(filepath.Join(dir, "compose.base.yml"), b, 0600); err != nil {
			return err
		}
		if err = deploy.CheckReleaseTemplates(dirName, false); err != nil {
			return err
		}
	}
	base := "compose.base.yml"
	if machine {
		base = "compose.machine.yml"
	}
	args := []string{"compose", "--project-name", "gateway-preview", "-f", filepath.Join(dir, base)}
	env := []string{"SEENZUS_GATEWAY_MANAGED_ENGINE=" + ReleaseEngine, "SEENZUS_GATEWAY_DATA_DIR=" + filepath.ToSlash(root), platformEnv()}
	if err := d.verifyResolved(ctx, pinnedArgs(args, dir, machine), env, dir, machine, ReleaseEngine); err != nil {
		return err
	}
	if missing != nil {
		missing.target = d
	}
	return imageErr
}

func platformEnv() string {
	return "SEENZUS_GATEWAY_ENGINE_PLATFORM=linux/" + runtime.GOARCH
}

func pinnedArgs(args []string, dir string, machine bool) []string {
	args = append(args, "-f", filepath.Join(dir, "compose.pinned.yml"))
	if machine {
		args = append(args, "-f", filepath.Join(dir, "compose.pinned-init.yml"))
	}
	return args
}

func (d installDocker) verifyResolved(ctx context.Context, args, env []string, dir string, machine bool, expected string) error {
	cmd, err := d.command(ctx, append(slices.Clone(args), "--profile", "*", "config", "--format", "json")...)
	if err != nil {
		return err
	}
	cmd.Env = append(cmd.Env, env...)
	if cmd.Dir == "" {
		cmd.Dir = dir
	}
	config.HideWindow(cmd)
	raw, err := cmd.Output()
	if err != nil {
		return errors.New("cannot verify final Compose engine configuration")
	}
	return checkResolution(raw, expected, runtime.GOARCH, machine)
}

func checkResolution(raw []byte, pin, arch string, machine bool) error {
	var doc struct {
		Services map[string]struct {
			Image, Platform string
			PullPolicy      string `json:"pull_policy"`
			Build           any
		}
	}
	if json.Unmarshal(raw, &doc) != nil {
		return errors.New("invalid Compose result")
	}
	for _, name := range []string{"seenzus-gateway-engine", "seenzus-gateway-init"} {
		if !machine && name == "seenzus-gateway-init" {
			continue
		}
		item := doc.Services[name]
		if item.Image != pin || item.Build != nil || item.Platform != "linux/"+arch || item.PullPolicy != "never" {
			return errors.New("Compose resolved an unverified engine or platform")
		}
	}
	return nil
}
