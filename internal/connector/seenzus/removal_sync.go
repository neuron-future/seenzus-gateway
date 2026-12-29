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
	return code == 400 || code == 401 || code == 403 || code == 409
}

// Caller holds life on entry and return. Never apply a response to another
// generation, including a rebind which reuses the same bridge and origin.
func (c *Connector) catalogRequest(ctx context.Context, b Binding, raw []byte) (bindingRecord, int, object, error) {
	req, cancel := context.WithCancel(ctx)
	c.catalogCancel = cancel
	c.life.Unlock()
	code, o := catalogPost(req, b.CatalogRemoval, raw)
	c.life.Lock()
	cancel()
	c.catalogCancel = nil
	rec, err := readRecordFile(c.root)
	if ctx.Err() != nil || err != nil || rec.BindingID != b.BindingID || rec.BridgeID != b.BridgeID ||
		rec.CatalogRemoval != b.CatalogRemoval || !c.removalAuthorized(rec.Binding) {
		return bindingRecord{}, 0, nil, changedBinding()
	}
	return rec, code, o, nil
}

func (c *Connector) haltCatalog(rec bindingRecord) {
	c.catalogEpoch = ""
	if rec.Catalog != nil {
		rec.Catalog.Stopped = true
		_ = c.publishBinding(rec)
	}
}

func (c *Connector) catalogRound(ctx context.Context) (again, retry bool) {
	c.life.Lock()
	defer c.life.Unlock()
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
		c.haltCatalog(rec)
		return false, false
	}
	epoch, next, ok := readCatalogStatus(reply, b.BridgeID)
	if code != 200 || !ok {
		c.catalogEpoch = ""
		return false, true
	}
	l := rec.Catalog
	if epoch == "" {
		c.catalogEpoch = ""
		if l != nil || len(rec.Removals) != 0 {
			rec.Catalog, rec.Removals = nil, nil
			return false, c.publishBinding(rec) != nil
		}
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
	if l.Stopped {
		c.catalogEpoch = ""
		return false, false
	}
	// S+1 can mean a lost ACK. It never settles S. Recover only by
	// replaying the exact same bytes or querying through cancellation.
	if next != l.Next && (l.Flight == nil || next != l.Next+1) {
		c.haltCatalog(rec)
		return false, false
	}
	c.catalogEpoch = epoch
	snap, _ := c.pool.View()
	if snap.Ready && snap.Owners != nil {
		if c.pruneRemovals(&rec, snap.Owners) != nil {
			return false, true
		}
	}
	if l.Flight == nil {
		if !rec.planFrame(snap, uuid) {
			c.projectCatalog(rec)
			return false, false
		}
		if c.publishBinding(rec) != nil {
			return false, true
		}
	}
	f, valid := l.decode()
	if !valid {
		c.haltCatalog(rec)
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
		c.haltCatalog(rec)
		return false, false
	}
	if code != 200 || !rec.settle(f, x.Digest, reply) {
		return false, true
	}
	if c.publishBinding(rec) != nil {
		return false, true
	}
	return true, false
}
