package engine

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// BrokerEndpoint is local to the host. Do not restore a LAN exposure from a
// portable backup. Only a matching address on the selected interface qualifies.
type BrokerEndpoint struct {
	Interface string `json:"interface"`
	Address   string `json:"address"`
	Port      int    `json:"port"`
	Pending   bool   `json:"pending,omitempty"`
}

func privateLAN(address string) bool {
	a, err := netip.ParseAddr(address)
	return err == nil && a.Is4() && a.IsPrivate()
}

func BrokerCandidates(port int) []BrokerEndpoint {
	var endpoints []BrokerEndpoint
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, i := range interfaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&(net.FlagLoopback|net.FlagPointToPoint) != 0 {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			prefix, err := netip.ParsePrefix(a.String())
			if err == nil && privateLAN(prefix.Addr().String()) {
				endpoints = append(endpoints, BrokerEndpoint{Interface: i.Name, Address: prefix.Addr().String(), Port: port})
			}
		}
	}
	return endpoints
}

func (c *Client) BrokerSelection() (BrokerEndpoint, error) {
	return ReadBrokerSelection(c.Root)
}
func ReadBrokerSelection(root string) (BrokerEndpoint, error) {
	var endpoint BrokerEndpoint
	err := config.ReadPrivate(filepath.Join(root, "broker-runtime"), "scope.json", &endpoint)
	if errors.Is(err, os.ErrNotExist) {
		return BrokerEndpoint{}, nil
	}
	return endpoint, err
}
func (c *Client) SaveBrokerSelection(endpoint BrokerEndpoint) error {
	if endpoint != (BrokerEndpoint{}) && endpoint != (BrokerEndpoint{Pending: true}) && (!privateLAN(endpoint.Address) || endpoint.Interface == "" || endpoint.Port != c.BrokerPort) {
		return errors.New("invalid MQTT endpoint")
	}
	if err := config.RestrictDir(filepath.Join(c.Root, "broker-runtime")); err != nil {
		return err
	}
	return config.WritePrivate(filepath.Join(c.Root, "broker-runtime"), "scope.json", endpoint)
}
func (c *Client) brokerHost(candidates func(int) []BrokerEndpoint) string {
	if !config.MachineGateway(c.Root) {
		e, err := c.BrokerSelection()
		if err == nil && !e.Pending && privateLAN(e.Address) && e.Port == c.BrokerPort && slices.Contains(candidates(c.BrokerPort), e) {
			return e.Address
		}
	}
	return "127.0.0.1"
}
func (c *Client) BrokerHost() string { return c.brokerHost(BrokerCandidates) }

// Resolve the active Docker endpoint without talking to the engine. Refuse a
// remote Docker context even if its host happens to have the same private IP.
func VerifyLocalBrokerDocker(ctx context.Context) error {
	bin, err := DockerPath()
	if err != nil {
		return err
	}
	cmd, err := DockerCommand(ctx, bin, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	if err != nil {
		return err
	}
	config.HideWindow(cmd)
	for _, env := range cmd.Env {
		key, v, _ := strings.Cut(env, "=")
		if strings.EqualFold(key, "DOCKER_HOST") && v != "" && !localDockerEndpoint(v) {
			return errors.New("local Docker required")
		}
	}
	out, err := cmd.Output()
	if err != nil || !localDockerEndpoint(strings.TrimSpace(string(out))) {
		return errors.New("local Docker required")
	}
	return nil
}
func localDockerEndpoint(host string) bool {
	return strings.HasPrefix(host, "unix:///") && !strings.HasPrefix(host, "unix:////") || strings.HasPrefix(host, "npipe:////./pipe/")
}
