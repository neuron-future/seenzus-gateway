package service

import (
	"context"
	"errors"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

// Recover finishes recorded deactivations. Call on writable daemon startup,
// after restoring the engine and before starting gateway workers.
func Recover(ctx context.Context, c *engine.Client) error {
	return recoverServices(ctx, c, inspectBroker)
}

func recoverServices(ctx context.Context, c *engine.Client, inspect brokerInspection) error {
	c.ServiceMu.Lock()
	defer c.ServiceMu.Unlock()
	// An unrelated unreadable service plan must not delay withdrawal.
	if err := recoverBroker(ctx, c, inspect); err != nil {
		return err
	}
	states, err := c.Services()
	if err != nil {
		return err
	}
	return recoverLocked(ctx, c, states)
}

func recoverLocked(ctx context.Context, c *engine.Client, states engine.ServiceStates) error {
	for _, name := range names {
		if states[name].DisablePending {
			if err := finishDisable(ctx, c, name, states); err != nil {
				return err
			}
		}
	}
	return nil
}

func disable(ctx context.Context, c *engine.Client, s string, states engine.ServiceStates) error {
	// The service name is the map key. Preserve the last committed enabled
	// state and verified entry ID until both stores have reached the target.
	state := states[s]
	state.DisablePending = true
	states[s] = state
	if err := c.SaveServices(states); err != nil {
		return err
	}
	return finishDisable(ctx, c, s, states)
}

func finishDisable(ctx context.Context, c *engine.Client, s string, states engine.ServiceStates) error {
	state := states[s]
	var deferred error
	if state.EntryID != "" {
		if err := disableEntry(ctx, c, domains[s], state.EntryID); err != nil {
			var fault *config.Fault
			if !errors.As(err, &fault) || fault.Code != "engine_required" {
				return err
			}
			// With the engine intentionally offline we can stop the broker,
			// but retain the intent until its live entry can be disabled.
			deferred = err
		}
	}
	if _, err := c.Compose(ctx, []string{s}, "rm", "--stop", "--force", s); err != nil {
		c.Companions.Changed(nil)
		return err
	}
	running, err := c.ServiceRunning(ctx, s)
	if err != nil {
		c.Companions.Changed(nil)
		return err
	}
	c.Companions.Changed(map[string]bool{s: running})
	if running {
		return config.NewError(4, "service_stop_pending", "The companion has not stopped; its deactivation remains pending")
	}
	if deferred != nil {
		return deferred
	}
	// Commit the final state and retire the intent in the same atomic replace.
	states[s] = engine.ServiceState{EntryID: state.EntryID}
	return c.SaveServices(states)
}

func disableEntry(ctx context.Context, c *engine.Client, domain, id string) error {
	engineUp, err := c.Running(ctx)
	if err != nil {
		return err
	}
	present := false
	if engineUp {
		entry, err := flow.Find(ctx, c, id)
		if err != nil {
			return err
		}
		present = entry != nil
		if present {
			if entry["domain"] != domain {
				return config.NewError(3, "service_ownership_unconfirmed", "The registered entry belongs to another integration")
			}
			if entry["disabled_by"] == nil {
				if err = setEntry(ctx, c, id, "user"); err != nil {
					return err
				}
			}
			entry, err = flow.Find(ctx, c, id)
			if err != nil {
				return err
			}
			present = entry != nil
			if present && (entry["disabled_by"] == nil || entry["state"] == "loaded") {
				return config.NewError(4, "entry_disable_pending", "The engine has not finished disabling the companion entry")
			}
		}
	}
	// If the gateway rebooted too, a prior in-memory acknowledgement is not
	// evidence that the entry will remain disabled after the next engine boot.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for {
		durable, err := flow.DisabledOnDisk(c.Root, domain, id, present)
		if err != nil {
			return err
		}
		if durable {
			return nil
		}
		if !engineUp {
			return config.NewError(4, "engine_required", "Start the engine to complete the recorded companion deactivation")
		}
		select {
		case <-ctx.Done():
			return config.NewError(4, "entry_disable_pending", "Waiting for the engine to persist the disabled entry")
		case <-time.After(200 * time.Millisecond):
		}
	}
}
