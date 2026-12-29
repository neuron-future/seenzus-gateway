package engine

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Launch is bound once per gateway. No command strings, accounts or credentials
// cross the host/guest boundary. The guest gets only EngineDir as writable data.
type Launch struct {
	DataDir, DeployDir, EngineDir string
	EnginePort, BrokerPort        int
}

type RuntimeInfo struct {
	Backend         string `json:"backend"`
	ContractVersion int    `json:"contract_version"`
	Managed         bool   `json:"managed"`
	Companions      bool   `json:"companions"`
	Network         string `json:"network,omitempty"`
	State           string `json:"state,omitempty"`
	Diagnostic      string `json:"diagnostic,omitempty"`
	LANDiscovery    bool   `json:"lan_discovery"`
	ManualIP        bool   `json:"manual_ip"`
	VendorCloud     bool   `json:"vendor_cloud"`
	DiscoveryNote   string `json:"discovery_note,omitempty"`
}

type Health struct {
	Version                string
	SafeMode, RecoveryMode bool
}

// Runtime owns engine lifecycle. Authentication, onboarding, pool readiness
// and optional cloud pairing remain with the gateway. Restart is engine-only
// and is called under the integration activation lock.
type Runtime interface {
	Launch() Launch
	Info() RuntimeInfo
	Preflight(context.Context) error
	Start(context.Context) error
	Stop(context.Context) error
	Restart(context.Context) error
	Running(context.Context) (bool, error)
	Health(context.Context) (Health, error)
}

var factories sync.Map

// RegisterRuntime is called by linked adapters at startup. A settings file
// selects only a compiled-in implementation, never executable code or a path.
func RegisterRuntime(name string, factory func(*Client) Runtime) {
	if IsDocker(name) || factory == nil {
		panic("invalid runtime adapter")
	}
	if _, exists := factories.LoadOrStore(name, factory); exists {
		panic("duplicate runtime adapter")
	}
}

func IsDocker(name string) bool { return name == "" || name == "docker" }

func ResolveRuntime(c *Client, name string) (Runtime, error) {
	if IsDocker(name) {
		return Docker(c), nil
	}
	if factory, ok := factories.Load(name); ok {
		r := factory.(func(*Client) Runtime)(c)
		if r != nil && r.Info().Backend == name && r.Info().ContractVersion == 1 && r.Launch() == launch(c) {
			return r, nil
		}
	}
	return nil, errors.New("unknown or incompatible runtime adapter")
}

type dockerRuntime struct{ *Client }

func Docker(c *Client) Runtime { return dockerRuntime{c} }

func (d dockerRuntime) Launch() Launch { return launch(d.Client) }
func launch(d *Client) Launch {
	return Launch{DataDir: d.Root, DeployDir: d.Deploy, EngineDir: filepath.Join(d.Root, "engine"), EnginePort: d.EnginePort, BrokerPort: d.BrokerPort}
}

func (d dockerRuntime) Info() RuntimeInfo {
	return RuntimeInfo{Backend: "docker", ContractVersion: 1, Managed: !config.ExternalEngine(d.Root), Companions: true, ManualIP: true, VendorCloud: true}
}

func (d dockerRuntime) Preflight(ctx context.Context) error {
	bin, err := DockerPath()
	if err != nil {
		return err
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for _, args := range [][]string{{"version", "--format", "{{.Server.Version}}"}, {"compose", "version"}} {
		cmd, err := DockerCommand(probe, bin, args...)
		if err != nil {
			return err
		}
		config.HideWindow(cmd)
		if err = cmd.Run(); err != nil {
			return config.NewError(4, "runtime_unavailable", "Docker or Compose is unavailable.")
		}
	}
	return nil
}

func (d dockerRuntime) Start(ctx context.Context) error {
	if !d.Info().Managed {
		return nil
	}
	return d.Up(ctx)
}

func (d dockerRuntime) Stop(ctx context.Context) error {
	if !d.Info().Managed {
		return errors.ErrUnsupported
	}
	return d.Down(ctx)
}

func (d dockerRuntime) Restart(ctx context.Context) error {
	if !d.Info().Managed {
		return errors.ErrUnsupported
	}
	_, err := d.Compose(ctx, nil, "restart", "--no-deps", "seenzus-gateway-engine")
	return err
}

func (d dockerRuntime) Health(ctx context.Context) (Health, error) {
	return engineHealth(ctx, d.Client)
}

func engineHealth(ctx context.Context, c *Client) (Health, error) {
	raw, err := c.REST(ctx, http.MethodGet, "/api/config", nil)
	if err != nil {
		return Health{}, err
	}
	cfg, ok := raw.(map[string]any)
	if !ok {
		return Health{}, errors.New("invalid engine health response")
	}
	var h Health
	h.Version, _ = cfg["version"].(string)
	for name, dst := range map[string]*bool{"safe_mode": &h.SafeMode, "recovery_mode": &h.RecoveryMode} {
		flag, valid := cfg[name].(bool)
		if !valid {
			return Health{}, errors.New("missing or invalid engine health flag")
		}
		*dst = flag
	}
	return h, nil
}
