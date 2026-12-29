package seenzus

import (
	"context"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// BeforeFlowWrite runs under engine.FlowMu. A configuration POST can add
// devices immediately, before it returns an entry ID. We cannot predict the
// IDs. A detached POST can outlive FlowMu, so even an empty queue must stay
// fenced until the request and any late cleanup have finished.
func (c *Connector) BeforeFlowWrite(ctx context.Context) (func(), error) {
	c.life.Lock()
	defer c.life.Unlock()
	rec, err := readRecordFile(c.root)
	if err != nil {
		return nil, err
	}
	l := rec.Catalog
	deleting := false
	if l.current(rec.Binding) && l.Flight != nil {
		f, valid := l.decode()
		if !valid {
			return nil, unavailable()
		}
		deleting = f.Kind == "integration_removed"
	}
	c.flowWrites++
	c.flowRefresh = c.flowRefresh || deleting || len(rec.Removals) != 0
	if !deleting {
		return c.finishFlowWrite, nil
	}

	// Persist the veto before yielding life. A crash, lost cancellation
	// reply or cancelled flow must never turn this back into a DELETE retry.
	allow := false
	defer func() {
		if !allow {
			c.finishFlowWriteLocked()
		}
	}()
	if c.catalogCancel != nil {
		c.catalogCancel()
	}
	l.Flight.Cancel = true
	if c.publishBinding(rec) != nil {
		return nil, unavailable()
	}
	if done := c.catalogDone; done != nil {
		// The interrupted request may still return an exact committed ACK.
		// Let it finish applying its result before issuing any other request.
		c.life.Unlock()
		select {
		case <-ctx.Done():
		case <-done:
		}
		c.life.Lock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	resolved := func() (bool, error) {
		current, err := readRecordFile(c.root)
		if err != nil || c.syncBindingRecord() != nil {
			return false, unavailable()
		}
		now := current.Catalog
		if !now.current(current.Binding) || now.BindingID != l.BindingID || now.BridgeID != l.BridgeID || now.Epoch != l.Epoch {
			return false, changedBinding()
		}
		// Only settle consumes a slot, after verifying the seven-field ACK.
		return now.Next == l.Next+1 && now.Flight == nil, nil
	}
	ok, err := resolved()
	if err == nil && !ok {
		c.catalogRoundLocked(ctx, true)
		ok, err = resolved()
	}
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, config.NewError(4, "catalog_removal_pending", "Waiting for confirmation of an earlier device removal. Retry this configuration step later.")
	}
	allow = true
	return c.finishFlowWrite, nil
}

func (c *Connector) finishFlowWrite() {
	c.life.Lock()
	defer c.life.Unlock()
	c.finishFlowWriteLocked()
}

func (c *Connector) finishFlowWriteLocked() {
	c.flowWrites--
	if c.flowWrites != 0 {
		return
	}
	// Fence all older views after the last overlapping writer, even on
	// ambiguous failure. Leave unrelated flows' ready snapshots intact.
	if c.flowRefresh {
		c.afterRemoval()
		c.flowRefresh = false
	}
	c.wakeCatalog()
}
