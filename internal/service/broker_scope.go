package service

import (
	"context"
	"errors"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

// Deliberately outside Run: only the direct, authenticated browser route may
// request an exposure. A service toggle cannot supply an address or password.
func BrokerPage(ctx context.Context, c *engine.Client, input map[string]any) (any, error) {
	if c == nil || config.MachineGateway(c.Root) || config.ExternalEngine(c.Root) {
		return nil, brokerInvalid()
	}
	c.ServiceMu.Lock()
	defer c.ServiceMu.Unlock()
	current, err := c.BrokerSelection()
	if err != nil {
		current = engine.BrokerEndpoint{Pending: true}
	}
	var candidates []engine.BrokerEndpoint
	if input["action"] == "view" || input["action"] == "apply" {
		candidates = engine.BrokerCandidates(c.BrokerPort)
	}
	if input["action"] == "view" && len(input) == 1 {
		return map[string]any{"selection": current, "candidates": candidates, "port": c.BrokerPort,
			"username": deviceUser(c), "available": slices.Contains(candidates, current)}, nil
	}
	states, err := c.Services()
	if err != nil {
		return nil, err
	}
	if err = engine.VerifyLocalBrokerDocker(ctx); err != nil {
		return nil, err
	}
	if err = deploy.VerifyBroker(c.Deploy); err != nil {
		return nil, err
	}
	state := states["mosquitto"]
	enabled := state.Enabled && !state.DisablePending
	if input["action"] == "apply" && !enabled {
		return nil, brokerInvalid()
	}
	backend := localBrokerBackend(c, enabled)
	defer c.Companions.Changed(nil)
	if input["action"] == "apply" {
		running, e := c.ServiceRunning(ctx, "mosquitto")
		if e != nil || !running {
			return nil, brokerInvalid()
		}
	}
	err = backend.change(ctx, current, candidates, c.BrokerPort, input)
	return err == nil, err
}

func deviceUser(c *engine.Client) string { return "device-" + c.Project() }
func brokerInvalid() error {
	return config.NewError(2, "broker_scope", "Review the local broker settings and confirm the selected endpoint.")
}

type brokerBackend struct {
	save    func(engine.BrokerEndpoint) error
	account func(context.Context, string) error
	stop    func(context.Context) error
	start   func(context.Context, string) error
}

func (b brokerBackend) change(ctx context.Context, current engine.BrokerEndpoint, options []engine.BrokerEndpoint, port int, input map[string]any) error {
	var empty engine.BrokerEndpoint
	if input["action"] == "revoke" && len(input) == 2 && input["confirm"] == "loopback" {
		if current == empty {
			return brokerInvalid()
		}
		return b.closeLAN(ctx)
	}
	ip, _ := input["address"].(string)
	iface, _ := input["interface"].(string)
	password, _ := input["password"].(string)
	choice := engine.BrokerEndpoint{Interface: iface, Address: ip, Port: port}
	if input["action"] != "apply" || len(input) != 5 || current != empty || !slices.Contains(options, choice) ||
		input["confirm"] != net.JoinHostPort(ip, strconv.Itoa(port)) || len(password) < 20 || len(password) > 128 {
		return brokerInvalid()
	}
	for _, ch := range password {
		if ch < 33 || ch > 126 {
			return brokerInvalid()
		}
	}
	if err := b.account(ctx, password); err != nil {
		return config.NewError(4, "broker_account", "Could not prepare the device account.")
	}
	staged := choice
	staged.Pending = true
	err := b.save(staged)
	if err == nil {
		err = b.start(ctx, ip)
	}
	if err == nil {
		err = b.save(choice)
	}
	if err == nil {
		return nil
	}
	rollback, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if e := b.closeLAN(rollback); e != nil {
		return e
	}
	return config.NewError(4, "broker_reverted", "LAN setup failed. Loopback restored. Check interface and port availability.")
}

// Do not require the old interface to still exist. A failed recreation must
// never be reported as a successful withdrawal of network access.
func (b brokerBackend) closeLAN(ctx context.Context) error {
	// Rotate only the dedicated device account. The engine, Zigbee2MQTT and
	// existing user entries keep their original credentials.
	secret, err := config.Random()
	saveErr := b.save(engine.BrokerEndpoint{Pending: true})
	stopErr := b.stop(ctx)
	if err != nil || saveErr != nil || stopErr != nil || b.account(ctx, secret) != nil || b.start(ctx, "127.0.0.1") != nil || b.save(engine.BrokerEndpoint{}) != nil {
		return withdrawalFailure()
	}
	return nil
}

func localBrokerBackend(c *engine.Client, enabled bool) brokerBackend {
	return brokerBackend{
		save: c.SaveBrokerSelection,
		account: func(ctx context.Context, password string) error {
			return writeBrokerAccount(ctx, c, brokerAuth{deviceUser(c), password})
		},
		stop: func(ctx context.Context) error {
			_, err := c.Compose(ctx, []string{"mosquitto"}, "stop", "mosquitto")
			if err != nil {
				return err
			}
			running, err := c.ServiceRunning(ctx, "mosquitto")
			if err != nil || running {
				return errors.New("MQTT stop unconfirmed")
			}
			return nil
		},
		start: func(ctx context.Context, host string) error {
			if !enabled {
				return nil
			}
			err := c.RecreateBroker(ctx, host)
			if err != nil {
				return err
			}
			published, err := c.Compose(ctx, []string{"mosquitto"}, "port", "mosquitto", "1883")
			if err != nil || published != net.JoinHostPort(host, strconv.Itoa(c.BrokerPort)) {
				return errors.New("unexpected MQTT mapping")
			}
			return waitPort(ctx, host, c.BrokerPort)
		},
	}
}
