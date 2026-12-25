package service

import (
	"context"
	"net"
	"strconv"

	"github.com/neuron-future/seenzus-gateway/deploy"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func withdrawalFailure() error {
	return config.NewError(4, "broker_recovery", "LAN withdrawal unconfirmed. Check the local Docker service and port mapping, then retry withdrawal or restart the gateway.")
}

// RecoverBroker runs before any startup plan can recreate a companion.
func RecoverBroker(ctx context.Context, c *engine.Client) error {
	c.ServiceMu.Lock()
	defer c.ServiceMu.Unlock()
	return recoverBroker(ctx, c, inspectBroker)
}

type brokerInspection func(context.Context, *engine.Client, engine.BrokerEndpoint) (brokerBackend, bool, error)

func recoverBroker(ctx context.Context, c *engine.Client, inspect brokerInspection) error {
	scope, err := c.BrokerSelection()
	if err == nil && scope == (engine.BrokerEndpoint{}) {
		return nil
	}
	if err != nil {
		scope = engine.BrokerEndpoint{Pending: true}
	}
	backend, valid, err := inspect(ctx, c, scope)
	if err != nil {
		// Never reuse an approval when we cannot inspect the local runtime.
		if e := c.SaveBrokerSelection(engine.BrokerEndpoint{Pending: true}); e != nil {
			return config.NewError(4, "broker_recovery", "Cannot persist withdrawal. Check local storage and the actual MQTT mapping before restarting.")
		}
		return withdrawalFailure()
	}
	if !scope.Pending && valid {
		return nil
	}
	return backend.closeLAN(ctx)
}

func inspectBroker(ctx context.Context, c *engine.Client, scope engine.BrokerEndpoint) (brokerBackend, bool, error) {
	if config.MachineGateway(c.Root) || config.ExternalEngine(c.Root) || engine.VerifyLocalBrokerDocker(ctx) != nil || deploy.VerifyBroker(c.Deploy) != nil {
		return brokerBackend{}, false, withdrawalFailure()
	}
	running, err := c.ServiceRunning(ctx, "mosquitto")
	// Never bring up a stopped service just to repair its selection.
	backend := localBrokerBackend(c, running && err == nil)
	if scope.Pending || err != nil || scope.Address == "" || c.BrokerHost() != scope.Address {
		return backend, false, nil
	}
	if !running {
		return backend, true, nil
	}
	published, err := c.Compose(ctx, []string{"mosquitto"}, "port", "mosquitto", "1883")
	return backend, err == nil && published == net.JoinHostPort(scope.Address, strconv.Itoa(c.BrokerPort)), nil
}
