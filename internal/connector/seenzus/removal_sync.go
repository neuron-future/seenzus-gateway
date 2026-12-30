package seenzus

import (
	"context"
	"time"
)

func (c *Connector) wakeCatalog() {
	select {
	case c.catalogWake <- struct{}{}:
	default:
	}
}

// Independent of MQTT sessions. Exactly one HTTP request at a time. Life
// is never held across network I/O or while joining the MQTT worker.
func (c *Connector) catalogLoop(ctx context.Context) {
	var delay time.Duration
	for ctx.Err() == nil {
		again, retry := c.catalogRound(ctx)
		wait := 30 * time.Second
		wake := c.catalogWake
		if retry {
			delay = min(time.Minute, max(time.Second, delay*2))
			wait, wake = delay, nil
		} else {
			delay = 0
			if again {
				wait = 100 * time.Millisecond
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-time.After(wait):
		}
	}
}

func stopCatalog(code int) bool {
	return code == 400 || code == 401 || code == 403 || code == 409 || code == 413
}

// Caller holds life on entry and return. Never apply a response to another
// generation, including a rebind which reuses the same bridge and origin.
func (c *Connector) catalogRequest(ctx context.Context, b Binding, raw []byte) (bindingRecord, int, object, error) {
	req, cancel := context.WithCancel(ctx)
	c.catalogCancel = cancel
	c.catalogDone = make(chan struct{})
	c.life.Unlock()
	code, o := catalogPost(req, b.CatalogRemoval, raw)
	c.life.Lock()
	cancel()
	c.catalogCancel = nil
	close(c.catalogDone)
	c.catalogDone = nil
	rec, err := readRecordFile(c.root)
	if ctx.Err() != nil || err != nil || rec.BindingID != b.BindingID || rec.BridgeID != b.BridgeID ||
		rec.CatalogRemoval != b.CatalogRemoval || !c.removalAuthorized(rec.Binding) {
		return bindingRecord{}, 0, nil, changedBinding()
	}
	return rec, code, o, nil
}

type catalogStop struct {
	binding, epoch string
	code           int
}

func (c *Connector) haltCatalog(rec bindingRecord, code int) {
	c.catalogEpoch = ""
	if rec.Catalog != nil {
		rec.Catalog.Stopped = true
		// A later authorization or cursor failure supersedes a size stop.
		rec.Catalog.Reason = ""
		if code == 413 {
			rec.Catalog.Reason = catalogRejectedSize
		}
		// A failed private write must not turn a permanent rejection into
		// a transient transport error. Retry only the local stop marker.
		if c.publishBinding(rec) != nil {
			c.catalogStop = &catalogStop{rec.BindingID, rec.Catalog.Epoch, code}
		} else {
			c.catalogStop = nil
		}
	}
}

func (c *Connector) catalogRound(ctx context.Context) (again, retry bool) {
	c.life.Lock()
	defer c.life.Unlock()
	if c.flowWrites != 0 || c.catalogDone != nil {
		return false, false
	}
	return c.catalogRoundLocked(ctx, false)
}

func (c *Connector) catalogRoundLocked(ctx context.Context, cancelOnly bool) (again, retry bool) {
	b, err := c.load()
	if err != nil || ctx.Err() != nil || !c.removalAuthorized(b) || b.BindingID == "" {
		c.catalogEpoch = ""
		return false, false
	}
	if c.syncBindingRecord() != nil {
		return false, true
	}
	rec, code, reply, err := c.catalogRequest(ctx, b, statusBody(b.BridgeID))
	if err != nil {
		return false, true
	}
	if stopCatalog(code) {
		c.haltCatalog(rec, code)
		return false, false
	}
	if c.flowWrites != 0 && !cancelOnly {
		return false, false
	}
	epoch, next, ok := readCatalogStatus(reply, b.BridgeID)
	if code != 200 || !ok {
		c.catalogEpoch = ""
		return false, true
	}
	l := rec.Catalog
	c.catalogDisabledBinding = ""
	if epoch == "" {
		c.catalogDisabledBinding = b.BindingID
		c.catalogEpoch = ""
		if l != nil || len(rec.Removals) != 0 {
			rec.Catalog, rec.Removals = nil, nil
			if c.publishBinding(rec) != nil {
				return false, true
			}
		}
		c.catalogStop = nil
		c.projectCatalog(rec)
		return false, false
	}
	if !l.current(b) || l.Epoch != epoch {
		c.catalogEpoch = ""
		l = newCatalogLedger(b, epoch)
		rec.Catalog, rec.Removals = l, nil
		if c.publishBinding(rec) != nil {
			return false, true
		}
	}
	if stop := c.catalogStop; stop != nil {
		if stop.binding == b.BindingID && stop.epoch == epoch {
			c.haltCatalog(rec, stop.code)
			if c.catalogStop != nil {
				return false, false
			}
		}
		c.catalogStop = nil
	}
	// A 413 quarantines the business bytes, not a gate's explicit query
	// for that same slot. Background rounds may never use this exception.
	sizeCancel := cancelOnly && l.Stopped && l.Reason == catalogRejectedSize && l.Flight != nil && l.Flight.Cancel
	if l.Stopped && !sizeCancel {
		c.catalogEpoch = ""
		c.projectCatalog(rec)
		return false, false
	}
	// S+1 can mean a lost ACK. It never settles S. Recover only by
	// replaying the exact same bytes or querying through cancellation.
	if next != l.Next && (l.Flight == nil || next != l.Next+1) {
		c.haltCatalog(rec, 0)
		return false, false
	}
	c.catalogEpoch = epoch
	if cancelOnly && (l.Flight == nil || !l.Flight.Cancel) {
		return false, false
	}
	snap, _ := c.pool.View()
	if snap.Ready && snap.Owners != nil {
		if c.pruneRemovals(&rec, snap.Owners) != nil {
			return false, true
		}
	}
	if l.Flight == nil {
		previous := l.Reason
		if snap.Ready && snap.Owners != nil {
			l.Reason = ""
		}
		if !rec.planFrame(snap, uuid) {
			if l.Reason != previous {
				return false, c.publishBinding(rec) != nil
			}
			c.projectCatalog(rec)
			return false, false
		}
		if c.publishBinding(rec) != nil {
			return false, true
		}
	}
	f, valid := l.decode()
	if !valid {
		c.haltCatalog(rec, 0)
		return false, false
	}
	if c.syncBindingRecord() != nil {
		return false, true
	}
	// A device may have returned while the frame was being fsynced.
	latest, _ := c.pool.View()
	if latest.Ready && latest.Owners != nil {
		if c.pruneRemovals(&rec, latest.Owners) != nil {
			return false, true
		}
	} else if !l.Flight.Cancel {
		return false, true
	}
	x := l.Flight
	raw := x.Raw
	if x.Cancel {
		raw = f.cancelBody(x.Digest)
	}
	rec, code, reply, err = c.catalogRequest(ctx, b, raw)
	if err != nil || !rec.Catalog.current(b) || rec.Catalog.Epoch != epoch {
		return false, true
	}
	if stopCatalog(code) {
		c.haltCatalog(rec, code)
		return false, false
	}
	if code != 200 || !rec.settle(f, x.Digest, reply) {
		return false, true
	}
	if sizeCancel {
		// Clear the stop only in the same durable update that consumes the
		// exact operation. The gate still blocks planning until a fresh view.
		rec.Catalog.Stopped = false
		rec.Catalog.Reason = ""
	}
	if c.publishBinding(rec) != nil {
		return false, true
	}
	return true, false
}
