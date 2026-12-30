package seenzus

import (
	"maps"
	"slices"

	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

type catalogProjection struct {
	binding string
	ids     map[string]string
	blocked map[string]bool
	reason  string
}

// Called under life only after a durable write or a startup barrier. The
// MQTT workers never acquire life (retirement joins them under that lock).
func (c *Connector) projectCatalog(rec bindingRecord) {
	var next *catalogProjection
	if l := rec.Catalog; l.current(rec.Binding) {
		next = &catalogProjection{binding: rec.BindingID, ids: map[string]string{}, blocked: map[string]bool{}, reason: l.Reason}
		if next.reason == "" {
			switch {
			case l.Stopped:
				next.reason = "ledger_paused"
			case l.Next <= 1:
				next.reason = "baseline_pending"
			}
		}
		maps.Copy(next.blocked, l.Protected)
		for _, m := range l.Members {
			if l.Instances[m.DeviceID] == m.InstanceID {
				next.ids[m.DeviceID] = m.InstanceID
			}
		}
		for _, e := range rec.Removals {
			if e.State == readyToSend {
				for _, id := range e.DeviceIDs {
					next.blocked[id] = true
				}
			}
		}
	}
	old := c.catalogView.Load()
	if old == nil && next == nil || old != nil && next != nil && old.binding == next.binding && old.reason == next.reason && maps.Equal(old.ids, next.ids) && maps.Equal(old.blocked, next.blocked) {
		return
	}
	c.catalogView.Store(next)
	if c.catalogChanged != nil {
		c.catalogChanged()
	}
}

type projectedPool struct {
	devicePool
	c       *Connector
	binding string
}

func (c *Connector) mqttPool(b Binding) devicePool {
	if b.CatalogRemoval.Proof == "" {
		return c.pool
	}
	return projectedPool{c.pool, c, b.BindingID}
}

// Hold back a re-add until the old operation has an exact terminal ACK
// and a new snapshot has committed the replacement instance.
func (p projectedPool) View() (pool.Snapshot, <-chan struct{}) {
	v, ch := p.devicePool.View()
	view := p.c.catalogView.Load()
	if view == nil || view.binding != p.binding || !v.Ready {
		return v, ch
	}
	devices := make([]pool.Device, 0, len(v.Devices))
	for _, d := range v.Devices {
		if view.blocked[d.ID] {
			continue
		}
		// Absence from the HTTPS ledger is not a removal. Carry ordinary
		// MQTT traffic without optional tags until its first committed ACK.
		if id := view.ids[d.ID]; id != "" {
			d.InstanceID = id
			d.Entities = slices.Clone(d.Entities)
			for i := range d.Entities {
				d.Entities[i].InstanceID = id
			}
		}
		devices = append(devices, d)
	}
	v.Devices = devices
	return v, ch
}
