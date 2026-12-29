package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/catalog"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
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

func flowImported(ctx context.Context, client discoveryClient, domain string, afterRestart bool) bool {
	command := "seenzus_loader/discover"
	timeout := 15 * time.Second
	if afterRestart {
		command = "seenzus_loader/verify_flow"
		timeout = 55 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	reply, err := client.WS(ctx, command, map[string]any{"domain": domain})
	// Existing managed configurations keep their original helper. Only an
	// explicit unsupported command after a full restart permits the legacy check.
	if afterRestart && errors.Is(err, engine.ErrUnknownCommand) {
		return flowAvailable(ctx, client, domain)
	}
	result, _ := reply.(map[string]any)
	return err == nil && result["domain"] == domain && result["ready"] == true &&
		result["flow_imported"] == true && flowAvailable(ctx, client, domain)
}

func activatePublished(ctx context.Context, a catalog.Activation, client discoveryClient, restart func(context.Context) error) error {
	if a.FirstInstall && a.ConfigFlow {
		if a.Verify != nil {
			if err := a.Verify(ctx); err != nil {
				return err
			}
		}
		if flowImported(ctx, client, a.Domain, false) {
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
	if a.ConfigFlow && a.Verify != nil {
		if err := a.Verify(ctx); err != nil {
			return err
		}
	}
	if a.ConfigFlow && !flowImported(ctx, client, a.Domain, true) {
		return config.NewError(4, "activation_pending", "The installed configuration flow is still unavailable after engine restart.")
	}
	return nil
}
