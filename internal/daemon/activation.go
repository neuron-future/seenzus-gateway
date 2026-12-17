package daemon

import (
	"context"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/catalog"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

type discoveryClient interface {
	WS(context.Context, string, map[string]any) (any, error)
	REST(context.Context, string, string, any) (any, error)
}

func flowAvailable(ctx context.Context, client discoveryClient, domain string) bool {
	raw, err := client.REST(ctx, "GET", "/api/config/config_entries/flow_handlers", nil)
	if err != nil {
		return false
	}
	handlers, _ := raw.([]any)
	for _, handler := range handlers {
		if handler == domain {
			return true
		}
	}
	return false
}

func activatePublished(ctx context.Context, a catalog.Activation, client discoveryClient, restart func(context.Context) error) error {
	if a.FirstInstall && a.ConfigFlow {
		if a.Verify != nil {
			if err := a.Verify(ctx); err != nil {
				return err
			}
		}
		probe, cancel := context.WithTimeout(ctx, 15*time.Second)
		reply, err := client.WS(probe, "seenzus_loader/discover", map[string]any{"domain": a.Domain})
		result, _ := reply.(map[string]any)
		ready := err == nil && result["ready"] == true && result["domain"] == a.Domain && flowAvailable(probe, client, a.Domain)
		cancel()
		if ready {
			return nil
		}
	}
	if a.Verify != nil {
		if err := a.Verify(ctx); err != nil {
			return err
		}
	}
	if err := restart(ctx); err != nil {
		return err
	}
	if a.ConfigFlow && !flowAvailable(ctx, client, a.Domain) {
		return config.NewError(4, "activation_pending", "The installed configuration flow is still unavailable after engine restart.")
	}
	return nil
}
