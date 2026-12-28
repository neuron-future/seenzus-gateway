package seenzus

import (
	"context"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
)

// life protects the scheduler. Callbacks only enqueue a hint, never join
// a worker, touch disk or choose an endpoint.
type cloudSync struct {
	barrier        func(string) error // optional fault injection for private directory sync
	resync         bool               // a failed replacement may already be visible
	wake           chan string
	ack            chan struct{}
	busy           bool
	offlineID      string
	next, earliest time.Time
	delay          time.Duration
}

func (c *Connector) resetChecks() {
	c.cloud.next, c.cloud.earliest = time.Time{}, time.Time{}
	c.cloud.delay, c.cloud.offlineID = 0, ""
}

func (c *Connector) wakeBinding(b Binding) {
	if b.Cloud != nil {
		select {
		case c.cloud.wake <- b.Cloud.ID:
		default:
		}
	}
}

func (c *Connector) receiptLoop(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for ctx.Err() == nil {
		c.sendReceipts(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-c.cloud.ack:
		}
	}
}

func (c *Connector) reconcile(ctx context.Context, hint string) {
	c.life.Lock()
	defer c.life.Unlock()
	if c.cloud.busy || c.committing || ctx.Err() != nil {
		return
	}
	now := time.Now()
	if hint != "" && now.Before(c.cloud.earliest) && c.cloud.next.After(c.cloud.earliest) {
		c.cloud.next = c.cloud.earliest
	}
	delayed := now.Before(c.cloud.earliest) || hint == "" && now.Before(c.cloud.next)
	if delayed && !c.cloud.resync {
		return
	}
	b, err := c.load()
	if err != nil {
		return
	}
	// Recover the local side of a visible rename even during a server-imposed
	// polling delay. A read error is never evidence of an empty binding.
	cleared := b == (Binding{}) && c.pending.Load()
	if c.cloud.resync || cleared {
		if c.syncBindingRecord() != nil {
			return
		}
		c.cloud.resync = false
		if b.Retiring {
			c.stopRetiring()
		} else if cleared {
			c.finishLocalClear()
		}
	}
	if delayed {
		return
	}
	if b.Pending != nil || b.Cloud == nil || hint != "" && hint != b.Cloud.ID {
		if b.Cloud == nil {
			c.cloud.next = time.Now().Add(time.Minute)
		}
		return
	}
	_, _ = c.syncCloud(ctx, b, false, false)
}

func unconfirmed() error {
	return config.NewError(4, "unbind_unverified", "Cloud removal has not been confirmed. The binding is still saved.")
}
func deniedUnbind() error {
	return config.NewError(3, "insufficient_permission", "Permission denied or the pairing delegation was revoked. Check access in the seenzus app.")
}
func forceUnavailable() error {
	return config.NewError(3, "force_not_allowed", "Force local removal is available only when the cloud is unreachable.")
}
func changedBinding() error {
	return config.NewError(3, "binding_changed", "The connector binding has changed. Check the current binding before retrying.")
}

// Called with life held. The daemon's controller can be reached by old
// browsers and agents with no local confirmation, which must never gain
// implicit cloud deletion rights.
func (c *Connector) requestCloudUnbind(ctx context.Context, b Binding, args object) (any, error) {
	if args["binding_id"] != b.BindingID || args["bridge_id"] != b.BridgeID {
		return nil, changedBinding()
	}
	force := control.Bool(args, "force")
	initial := !force && !b.Retiring && b.Cloud.Request == "" && b.Cloud.Operation == ""
	if initial {
		b.Cloud.Request = uuid()
		b.Cloud.Denied = false
		if c.writeBinding(b) != nil {
			return nil, unavailable()
		}
		if c.cloud.busy {
			// An in-flight background read will fail its identity check.
			// Recover this durable intent by querying the new key first.
			c.resetChecks()
			c.wakeBinding(b)
		}
	}
	if c.cloud.busy {
		return nil, unconfirmed()
	}
	return c.syncCloud(ctx, b, initial, force)
}

// Only the initial request can send immediately. All ambiguous outcomes,
// including a crash between persisting Request and sending, query first.
func (c *Connector) syncCloud(ctx context.Context, b Binding, initial, force bool) (any, error) {
	if c.syncBindingRecord() != nil {
		return nil, unavailable()
	}
	c.cloud.busy = true
	defer func() { c.cloud.busy = false }()
	g := *b.Cloud
	if b.Retiring {
		c.stopRetiring()
		staged, err := c.staged(b)
		if err != nil {
			return nil, err
		}
		if staged || b.RetireLocalOnly {
			return c.clearCloud(ctx, b)
		}
	}
	if force && g.Denied {
		return nil, deniedUnbind()
	}
	if !initial && !force && time.Now().Before(c.cloud.earliest) {
		return nil, unconfirmed()
	}
	// Never hold life across HTTPS. Recheck the complete persisted identity
	// after every trip, including the read before a conditional resend.
	call := func(send bool) (bindingAnswer, error) {
		c.life.Unlock()
		var r bindingAnswer
		if send {
			r = g.unbind(ctx)
		} else {
			r = g.status(ctx)
			// A rejected key (for example a lost 403) can stay conflicted
			// forever. A generation-only read can still observe App removal.
			// Never use this unkeyed result to authorize a retry.
			if r.code == 409 && r.body["error"] == "operation_conflict" && g.Request != "" && g.Operation == "" {
				query := g
				query.Request = ""
				clean := query.status(ctx)
				if clean.code == 202 || clean.code == 200 && !clean.active(g) {
					r = clean
				}
			}
		}
		c.life.Lock()
		current, err := c.load()
		if err != nil || ctx.Err() != nil {
			return bindingAnswer{}, unavailable()
		}
		if current.BindingID != b.BindingID || current.Pending != nil || current.Retiring != b.Retiring ||
			current.RetireLocalOnly != b.RetireLocalOnly || !sameCloud(current.Cloud, &g) {
			return bindingAnswer{}, changedBinding()
		}
		return r, nil
	}
	r, err := call(initial)
	if err != nil {
		return nil, err
	}
	if !initial && !force && !b.Retiring && !g.Denied && g.Request != "" && g.Operation == "" &&
		r.active(g) && r.body["operationState"] == "not_accepted" &&
		(r.body["operationId"] == nil || r.body["operationId"] == g.Request) &&
		(r.body["requestOperationId"] == nil || r.body["requestOperationId"] == g.Request) {
		r, err = call(true)
		if err != nil {
			return nil, err
		}
	}
	c.cloud.offlineID = ""
	if r.offline && !g.Denied {
		c.cloud.offlineID = b.BindingID
		if force {
			b.Retiring, b.RetireLocalOnly = true, true
			if c.writeBinding(b) != nil {
				return nil, unavailable()
			}
			return c.clearCloud(ctx, b)
		}
	}
	if r.code == 403 && r.body["error"] == "insufficient_permission" {
		// Stop retries of the destructive intent. Read-only checks continue
		// so that an independent App deletion can still be observed.
		if !b.Retiring && !g.Denied {
			b.Cloud.Denied = true
			b.Cloud.Request = ""
			if c.writeBinding(b) != nil {
				return nil, unavailable()
			}
		}
		c.cloud.earliest = time.Now().Add(time.Second)
		c.cloud.next = time.Now().Add(time.Minute)
		return nil, deniedUnbind()
	}
	if force {
		return nil, forceUnavailable()
	}

	now := time.Now()
	c.cloud.delay = min(time.Minute, max(2*time.Second, 2*c.cloud.delay))
	c.cloud.earliest = now.Add(max(time.Second, r.retry))
	c.cloud.next = now.Add(max(c.cloud.delay, r.retry))
	if ack, ok := r.terminal(g); ok {
		if c.stageReceipt(b, ack) != nil {
			return nil, unavailable()
		}
		b.Retiring = true
		return c.clearCloud(ctx, b)
	}
	if op := r.operation(g); r.code == 202 && r.body["state"] == "revoking" && op != "" {
		if !b.Retiring {
			b.Retiring = true
			b.Cloud.Operation = op
			b.Cloud.Denied = false
			if c.writeBinding(b) != nil {
				return nil, unavailable()
			}
		}
		c.stopRetiring()
		c.cloud.delay = 0
		c.cloud.next = now.Add(max(time.Second, r.retry))
		return nil, config.NewError(4, "unbind_revoking", "Cloud removal is in progress. The gateway will check again.")
	}
	if r.active(g) && !b.Retiring && g.Request == "" {
		c.cloud.delay = 0
		c.cloud.next = now.Add(15 * time.Minute)
		return c.status(b), nil
	}
	if r.offline {
		return nil, config.NewError(4, "unbind_offline", "The cloud is unreachable. The binding is still saved.")
	}
	return nil, unconfirmed()
}

// With life held, apply retirement idempotently even when another pass
// already published the durable flag but failed its directory sync.
func (c *Connector) stopRetiring() {
	changed := !c.pending.Swap(true)
	c.stop()
	if changed {
		c.notify()
	}
}

// A staged receipt and local-only intent both survive restarts. Neither
// goes through broker retirement or needs credentials from a new generation.
func (c *Connector) clearCloud(ctx context.Context, b Binding) (any, error) {
	c.clearPair()
	c.stopRetiring()
	if ctx.Err() != nil || rememberBroker(c.root, b) != nil {
		return nil, unavailable()
	}
	if err := c.clearBinding(); err != nil {
		return nil, err
	}
	result := c.status(Binding{})
	result["cloud_synced"] = !b.RetireLocalOnly
	if b.RetireLocalOnly {
		result["local_only"] = true
	} else {
		select {
		case c.cloud.ack <- struct{}{}:
		default:
		}
	}
	return result, nil
}
