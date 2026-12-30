package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

var overlay = map[string]string{"mosquitto": "mosquitto", "zigbee2mqtt": "zigbee2mqtt", "matter-server": "matter"}
var companions = []string{"mosquitto", "zigbee2mqtt", "matter-server"}

type ServiceState struct {
	Enabled        bool   `json:"enabled"`
	EntryID        string `json:"entry_id,omitempty"`
	DisablePending bool   `json:"disable_pending,omitempty"`
}
type ServiceStates map[string]ServiceState

func (c *Client) Services() (ServiceStates, error) {
	s := ServiceStates{}
	err := config.ReadPrivate(c.Root, "services.json", &s)
	if errors.Is(err, os.ErrNotExist) {
		return ServiceStates{}, nil
	}
	if s == nil {
		s = ServiceStates{}
	}
	return s, err
}
func (c *Client) SaveServices(s ServiceStates) error {
	return config.WritePrivate(c.Root, "services.json", s)
}
func (c *Client) Project() string {
	key := filepath.Clean(c.Root)
	if runtime.GOOS == "windows" {
		key = strings.ToLower(key)
	}
	hash := sha256.Sum256([]byte(key))
	return "seenzus-gateway-" + hex.EncodeToString(hash[:6])
}

// MacDockerSearchPath keeps inherited absolute entries first. Finder and
// launchd do not load shell profiles. Never add the working directory.
func MacDockerSearchPath(inherited, home string) string {
	dirs := strings.Split(inherited, ":")
	dirs = append(dirs, "/Applications/Docker.app/Contents/Resources/bin", "/usr/local/bin", "/opt/homebrew/bin")
	if path.IsAbs(home) && home != "/" && path.Clean(home) == home && !strings.ContainsAny(home, ":\x00\r\n") {
		dirs = append(dirs, path.Join(home, ".docker/bin"))
	}
	var result []string
	for _, dir := range dirs {
		if path.IsAbs(dir) && !strings.ContainsAny(dir, "\x00\r\n") && !slices.Contains(result, dir) {
			result = append(result, dir)
		}
	}
	return strings.Join(result, ":")
}

func MacDockerPathEnv() string {
	home, _ := os.UserHomeDir()
	if os.Geteuid() == 0 {
		home = ""
	}
	return MacDockerSearchPath(os.Getenv("PATH"), home)
}

func findMacDocker(search string, lookup func(string) (string, error)) (string, error) {
	for _, dir := range strings.Split(search, ":") {
		if exe, err := lookup(dir + "/docker"); err == nil {
			return exe, nil
		}
	}
	return "", config.NewError(4, "docker_unavailable", "Docker CLI is unavailable")
}

func DockerPath() (string, error) {
	if secureDocker() {
		return trustedDocker(false)
	}
	if runtime.GOOS == "darwin" {
		return findMacDocker(MacDockerPathEnv(), exec.LookPath)
	}
	if exe, err := exec.LookPath("docker"); err == nil {
		return exe, nil
	}
	if runtime.GOOS == "windows" {
		exe := filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "DockerDesktop", "resources", "bin", "docker.exe")
		if _, err := os.Stat(exe); err == nil {
			return exe, nil
		}
	}
	return "", config.NewError(4, "docker_unavailable", "Docker CLI is unavailable")
}

// Compose always applies the project selector before command arguments. All
// resources belong to this data root, including two gateways on the same host.
func (c *Client) Compose(ctx context.Context, services []string, args ...string) (string, error) {
	return c.ComposeInput(ctx, nil, services, args...)
}
func (c *Client) ComposeInput(ctx context.Context, input io.Reader, services []string, args ...string) (string, error) {
	return c.composeInput(ctx, input, services, "", args...)
}

// previewID resolves the rollback overlay without executing any service action.
func (c *Client) composeInput(ctx context.Context, input io.Reader, services []string, previewID string, args ...string) (string, error) {
	bin, err := DockerPath()
	if err != nil {
		return "", err
	}
	base := "compose.base.yml"
	if config.MachineGateway(c.Root) {
		if err := deploy.VerifyMachine(c.Deploy); err != nil {
			return "", err
		}
		base = "compose.machine.yml"
	}
	argv := []string{"compose", "--project-name", c.Project(), "-f", filepath.Join(c.Deploy, base)}
	owner := DataOwner()
	if owner != "" {
		argv = append(argv, "-f", filepath.Join(c.Deploy, "compose.owner-engine.yml"))
	}
	for _, s := range services {
		suffix, ok := overlay[s]
		if !ok {
			return "", errors.New("unknown companion service")
		}
		argv = append(argv, "-f", filepath.Join(c.Deploy, "compose."+suffix+".yml"))
		if s == "mosquitto" && owner != "" {
			argv = append(argv, "-f", filepath.Join(c.Deploy, "compose.owner-mosquitto.yml"))
		}
	}
	image := config.BuiltinEngine
	settings, loadErr := config.Load(c.Root)
	if previewID != "" {
		if ReleaseEngine != "" || loadErr != nil || !imageID.MatchString(previewID) {
			return "", errors.New("invalid local recovery preview")
		}
		settings.EngineImage = previewID
	}
	// Machine provisioning always uses local images, including an unsigned
	// fixture using the built-in tag. Check both resolved services before
	// Compose can run init or start the engine.
	machine := config.MachineGateway(c.Root)
	if machine && loadErr != nil {
		return "", loadErr
	}
	if ReleaseEngine != "" {
		if loadErr != nil || settings.EngineImage != "" && settings.EngineImage != ReleaseEngine {
			return "", errors.New("configured engine differs from signed build")
		}
		if err := deploy.CheckReleaseTemplates(c.Deploy, config.MachineGateway(c.Root)); err != nil {
			return "", err
		}
		argv = pinnedArgs(argv, c.Deploy, config.MachineGateway(c.Root))
		image = ReleaseEngine
	} else if machine {
		if err := deploy.VerifyPins(c.Deploy, true); err != nil {
			return "", err
		}
		if settings.EngineImage != "" {
			image = settings.EngineImage
		}
		argv = pinnedArgs(argv, c.Deploy, true)
	} else if loadErr == nil && imageID.MatchString(settings.EngineImage) {
		// Local recovery IDs must never be interpreted as pullable registry tags.
		if err := deploy.VerifyPins(c.Deploy, config.MachineGateway(c.Root)); err != nil {
			return "", err
		}
		image = settings.EngineImage
		argv = pinnedArgs(argv, c.Deploy, config.MachineGateway(c.Root))
	} else if loadErr == nil && settings.EngineImage != "" {
		if e := deploy.VerifyUpdate(c.Deploy); e != nil {
			return "", e
		}
		argv = append(argv, "-f", filepath.Join(c.Deploy, "compose.update.yml"))
		image = settings.EngineImage
	}
	expected := c.InstallDockerTarget
	if expected == "" {
		expected = settings.DockerTarget
	}
	docker, err := boundDocker(ctx, bin, expected)
	if err != nil {
		return "", err
	}
	cmd, err := docker.command(ctx, append(argv, args...)...)
	if err != nil {
		return "", err
	}
	config.HideWindow(cmd)
	if cmd.Dir == "" {
		cmd.Dir = c.Deploy
	}
	cmd.Env = append(cmd.Env, "SEENZUS_GATEWAY_MANAGED_ENGINE="+image, "SEENZUS_GATEWAY_DATA_DIR="+filepath.ToSlash(c.Root), "SEENZUS_GATEWAY_PORT="+strconv.Itoa(c.EnginePort), "SEENZUS_GATEWAY_MQTT_PORT="+strconv.Itoa(c.BrokerPort))
	if index := os.Getenv("SEENZUS_GATEWAY_UV_INDEX_URL"); index != "" && len(args) != 0 && (args[0] == "up" || args[0] == "run") {
		if !config.PublicBaseURL(index) {
			return "", config.NewError(2, "invalid_index", "SEENZUS_GATEWAY_UV_INDEX_URL must be a credential-free HTTPS index.")
		}
		cmd.Env = append(cmd.Env, "UV_INDEX_URL="+index)
	}
	if owner != "" {
		cmd.Env = append(cmd.Env, "SEENZUS_GATEWAY_DATA_OWNER="+owner)
	}
	if ReleaseEngine != "" || machine || imageID.MatchString(image) {
		cmd.Env = append(cmd.Env, platformEnv())
		if err := docker.verifyResolved(ctx, argv, cmd.Env, cmd.Dir, config.MachineGateway(c.Root), image); err != nil {
			return "", err
		}
	}
	if previewID != "" {
		return "", nil
	}
	cmd.Stdin = input
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	// The Docker CLI and companion programs can echo configuration on failure.
	cmd.Stderr = io.Discard
	if expected != "" && docker.currentIdentity(ctx) != expected {
		return "", errDockerTarget
	}
	if err = cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", config.NewError(4, "compose_failed", "Docker Compose failed; verify Docker, local images, ports and the selected service configuration")
	}
	return strings.TrimSpace(stdout.String()), nil
}

func (c *Client) Running(ctx context.Context) (bool, error) {
	id, err := c.Compose(ctx, nil, "ps", "--status", "running", "-q", "seenzus-gateway-engine")
	return id != "", err
}
func (c *Client) Up(ctx context.Context) error {
	c.ServiceMu.Lock()
	defer c.ServiceMu.Unlock()
	if err := os.MkdirAll(c.Root, 0700); err != nil {
		return err
	}
	if st, err := os.Lstat(c.Root); err != nil || !st.IsDir() || st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return errors.New("unsafe gateway data root")
	}
	if err := c.EnsureReadableData(ctx); err != nil {
		return err
	}
	if err := c.prepareTemplate(ctx); err != nil {
		return err
	}
	if config.MachineGateway(c.Root) {
		// This service cannot reach any host port or external interface. The
		// runtime entrypoint independently requires durable owner state.
		if _, err := c.Compose(ctx, nil, "run", "--rm", "--no-deps", "-T", "seenzus-gateway-init"); err != nil {
			return err
		}
	}
	states, err := c.Services()
	if err != nil {
		return err
	}
	var overlays []string
	for _, s := range companions {
		if states[s].Enabled && !states[s].DisablePending {
			overlays = append(overlays, s)
		}
	}
	_, err = c.Compose(ctx, overlays, "up", "--detach")
	// Detached startup gives no guarantee that a companion stayed running.
	c.Companions.Changed(nil)
	return err
}
func (c *Client) Down(ctx context.Context) error {
	c.ServiceMu.Lock()
	defer c.ServiceMu.Unlock()
	_, err := c.Compose(ctx, companions, "down", "--remove-orphans")
	if err != nil {
		c.Companions.Changed(nil)
	} else {
		c.Companions.Changed(companionSet(nil))
	}
	return err
}

// ProjectRunning includes companions and one-off containers even when the
// engine container has already exited or was removed independently.
func (c *Client) ProjectRunning(ctx context.Context) (bool, error) {
	services, err := c.RunningServices(ctx)
	return len(services) > 0, err
}

func (c *Client) RunningServices(ctx context.Context) ([]string, error) {
	bin, err := DockerPath()
	if err != nil {
		return nil, err
	}
	docker, err := boundDocker(ctx, bin, c.InstallDockerTarget)
	if err != nil {
		return nil, err
	}
	cmd, err := docker.command(ctx, "ps", "--filter", "label=com.docker.compose.project="+c.Project(), "--format", `{{.Label "com.docker.compose.service"}}|{{.Label "com.docker.compose.oneoff"}}|{{.State}}`)
	if err != nil {
		return nil, err
	}
	config.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, config.NewError(4, "docker_unavailable", "Cannot inspect the gateway's running containers")
	}
	return parseServices(string(out))
}
func parseServices(raw string) ([]string, error) {
	var result []string
	for _, line := range strings.Fields(raw) {
		cols := strings.Split(line, "|")
		if len(cols) != 3 || !strings.EqualFold(cols[1], "false") || cols[2] != "running" || !knownService(cols[0]) || slices.Contains(result, cols[0]) {
			return nil, config.NewError(4, "unknown_project_container", "This Compose project contains an unrecognized container or lifecycle state; quiesce it before backup or restore")
		}
		result = append(result, cols[0])
	}
	slices.Sort(result)
	return result, nil
}
func knownService(name string) bool {
	_, ok := overlay[name]
	return name == "seenzus-gateway-engine" || ok
}
func (c *Client) StartOnly(ctx context.Context, names []string) error {
	c.ServiceMu.Lock()
	defer c.ServiceMu.Unlock()
	if len(names) == 0 {
		return nil
	}
	var overlays []string
	for i, name := range names {
		if !knownService(name) || slices.Contains(names[:i], name) {
			return errors.New("invalid service set")
		}
		if name != "seenzus-gateway-engine" {
			overlays = append(overlays, name)
		}
	}
	_, err := c.Compose(ctx, overlays, append([]string{"up", "--detach", "--no-deps"}, names...)...)
	return err
}

// The packaged template remains authoritative. M1 adds the history API for
// device history. Publish the file only if no user configuration exists.
func (c *Client) prepareTemplate(ctx context.Context) error {
	return prepareEngineConfig(c.Root, func() (string, error) {
		return c.Compose(ctx, nil, "run", "--rm", "--no-deps", "-T", "--entrypoint", "cat", "seenzus-gateway-engine", "/usr/local/share/seenzus-gateway/configuration.yaml")
	})
}

func openGatewayRoot(root string) (*os.Root, error) {
	st, err := os.Lstat(root)
	if err != nil || !st.IsDir() || st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil, errors.New("unsafe gateway data root")
	}
	base, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	if held, err := base.Stat("."); err != nil || !os.SameFile(st, held) {
		base.Close()
		return nil, errors.New("gateway data root changed")
	}
	return base, nil
}

func prepareEngineConfig(root string, template func() (string, error)) error {
	return prepareManagedConfig(root, template, 0)
}

const managedSuffix = "\nhistory:\nseenzus_loader:\n"

func prepareManagedConfig(root string, template func() (string, error), loopbackPort int) error {
	base, err := openGatewayRoot(root)
	if err != nil {
		return err
	}
	defer base.Close()
	dir, err := managedDirectory(base, "engine")
	if err != nil {
		return err
	}
	defer dir.Close()
	const path = "configuration.yaml"
	if st, err := dir.Lstat(path); err == nil {
		if loopbackPort != 0 {
			if !st.Mode().IsRegular() || runtimeLink(st) {
				return errNativeHTTP
			}
			if err := checkNativeHTTP(dir, loopbackPort, template); err != nil {
				return err
			}
		}
		// Existing configurations may link their own custom components.
		// Skip these only on startup. Activation still requires a managed path.
		err := refreshDiscovery(dir)
		if errors.Is(err, errUnmanagedDirectory) {
			return nil
		}
		return err
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	source, err := template()
	if err != nil {
		return err
	}
	held, err := dir.Stat(".")
	if current, e := base.Lstat("engine"); err != nil || e != nil || !current.IsDir() || !os.SameFile(held, current) {
		return errors.New("engine directory changed while preparing template")
	}
	if err := prepareDiscovery(dir); err != nil {
		return err
	}
	if loopbackPort != 0 {
		if err := bootstrapNativeHTTP(dir, loopbackPort); err != nil {
			return err
		}
	}
	// A competing owner that created the final file keeps it unchanged.
	if err := publishNewConfig(dir, path, source+managedSuffix); loopbackPort != 0 || !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func publishNewConfig(dir *os.Root, path, body string) error {
	id, err := config.Random()
	if err != nil {
		return err
	}
	name := ".seenzus-gateway-template-" + id
	tmp, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer dir.Remove(name)
	_, err = io.WriteString(tmp, body)
	if err == nil {
		err = tmp.Sync()
	}
	ce := tmp.Close()
	if err != nil {
		return err
	}
	if ce != nil {
		return ce
	}
	return dir.Link(name, path)
}
func (c *Client) ServiceRunning(ctx context.Context, s string) (bool, error) {
	if _, ok := overlay[s]; !ok {
		return false, fmt.Errorf("unknown companion service")
	}
	id, err := c.Compose(ctx, []string{s}, "ps", "--status", "running", "-q", s)
	return id != "", err
}
