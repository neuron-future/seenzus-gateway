package seenzus

import (
	"context"
	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"time"
)

// All subscriptions and state transitions share life, including the initial
// snapshot. Closing a generation wakes every waiter without per-call workers.
func (c *Connector) notify() {
	if c.changed != nil {
		close(c.changed)
		c.changed = nil
	}
}
func (c *Connector) waitPair(ctx context.Context, args object) (any, error) {
	seconds := 25
	for k, v := range args {
		switch k {
		case "timeout_seconds":
			switch n := v.(type) {
			case int:
				seconds = n
			case float64:
				seconds = int(n)
				if n != float64(seconds) {
					return nil, invalid()
				}
			default:
				return nil, invalid()
			}
			if seconds < 1 || seconds > 45 {
				return nil, invalid()
			}
		case "kind", "mode", "operation":
			if _, ok := v.(string); !ok {
				return nil, invalid()
			}
		default:
			return nil, invalid()
		}
	}
	issuer := access.PairingIssuer(ctx)
	owner := first(issuer.Owner, "local-admin")
	timer := time.NewTimer(time.Duration(seconds) * time.Second)
	defer timer.Stop()
	timedOut := false
	firstPair := c.pairing
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if c.lastOwner != "" && owner != c.lastOwner || c.pairing != nil && owner != c.pairing.issuer.Owner || guarded(issuer, func() error { return nil }) != nil {
			return nil, config.NewError(3, "pairing_busy", "Use the initiating pairing identity.")
		}
		b, e := c.load()
		if e != nil {
			return nil, e
		}
		if issuer.MCP && b.PairOwner != "" && b.PairOwner != owner {
			return nil, config.NewError(3, "pairing_busy", "Use the initiating pairing identity.")
		}
		raw, e := c.direct(ctx, b, object{"mode": args["mode"], "operation": "poll"})
		if e != nil {
			return nil, e
		}
		out := obj(raw)
		if c.pairing != nil && c.pairing != firstPair {
			return nil, config.NewError(3, "pairing_changed", "The pairing invitation changed.")
		}
		if out["status"] != "waiting" {
			return out, nil
		}
		if timedOut {
			out["timed_out"] = true
			return out, nil
		}
		if c.changed == nil {
			c.changed = make(chan struct{})
		}
		changed := c.changed
		c.life.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		case <-timer.C:
			timedOut = true
		}
		c.life.Lock()
	}
}
