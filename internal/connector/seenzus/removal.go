package seenzus

import (
	"slices"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

// Private storage only. The local binding ID is a generation fence, not a
// cloud credential or a field to serialize onto a transport.
type removalKey struct {
	BridgeID  string `json:"bridge_id"`
	BindingID string `json:"binding_id"`
	EventID   string `json:"event_id"`
	Seq       uint64 `json:"seq"`
}

type removalEvent struct {
	removalKey
	EntryID   string            `json:"entry_id"`
	DeviceIDs []string          `json:"device_ids"`
	State     string            `json:"state"`
	Epoch     string            `json:"epoch"`
	Instances map[string]string `json:"instances"`
}

const (
	pendingRemove = "pending_remove"
	readyToSend   = "ready_to_send"
)

func activeForRemoval(b Binding) bool {
	return b.Broker != "" && b.BridgeID != "" && !b.Retiring && !b.RetireLocalOnly && b.Pending == nil &&
		(b.Cloud == nil || !b.Cloud.Denied && b.Cloud.Request == "" && b.Cloud.Operation == "")
}

func (k removalKey) current(b Binding) bool {
	return activeForRemoval(b) && k.BridgeID == b.BridgeID && k.BindingID == b.BindingID &&
		control.ValidUnbindOption("binding_id", b.BindingID)
}

// PrepareRemoval is called under FlowMu after confirmation. Never hold life
// across engine I/O. Only the caller receiving the engine receipt can promote
// this intent. A later empty catalog is not evidence of an earlier DELETE.
func (c *Connector) PrepareRemoval(entry string) (flow.RemovalPlan, error) {
	c.life.Lock()
	defer c.life.Unlock()
	snap, _ := c.pool.View()
	ids, known := snap.ExclusiveDevices(entry)
	if len(ids) == 0 {
		if !known {
			return flow.RemovalPlan{Reason: "ownership_unproven"}, nil
		}
		return flow.RemovalPlan{Reason: "non_exclusive"}, nil
	}
	rec, err := readRecordFile(c.root)
	if err != nil {
		return flow.RemovalPlan{}, err
	}
	if _, err = validatedBinding(rec.Binding); err != nil || rec.RemovalSeq == ^uint64(0) {
		return flow.RemovalPlan{}, unavailable()
	}
	l := rec.Catalog
	switch {
	case rec.Broker == "":
		return flow.RemovalPlan{Reason: "unbound"}, nil
	case rec.CatalogRemoval.Proof == "":
		return flow.RemovalPlan{Reason: "pairing_missing_catalog_removal_proof"}, nil
	case !c.removalAuthorized(rec.Binding):
		return flow.RemovalPlan{Reason: "pairing_not_authorized"}, nil
	case c.catalogDisabledBinding == rec.BindingID:
		return flow.RemovalPlan{Reason: "cloud_disabled"}, nil
	case l.current(rec.Binding) && l.Stopped:
		if l.Reason == catalogRejectedSize {
			return flow.RemovalPlan{Reason: catalogRejectedSize}, nil
		}
		return flow.RemovalPlan{Reason: "ledger_paused"}, nil
	case !l.current(rec.Binding) || l.Next <= 1 || c.catalogEpoch != l.Epoch:
		return flow.RemovalPlan{Reason: "baseline_pending"}, nil
	}
	instances := map[string]string{}
	for _, id := range ids {
		if !generationID.MatchString(l.Instances[id]) {
			return flow.RemovalPlan{Reason: "baseline_pending"}, nil
		}
		instances[id] = l.Instances[id]
	}
	rec.RemovalSeq++
	key := removalKey{rec.BridgeID, rec.BindingID, uuid(), rec.RemovalSeq}
	if !key.current(rec.Binding) {
		return flow.RemovalPlan{}, unavailable()
	}
	rec.Removals = append(rec.Removals, removalEvent{key, entry, ids, pendingRemove, l.Epoch, instances})
	if c.publishBinding(rec) != nil {
		return flow.RemovalPlan{}, unavailable()
	}
	// An invalidation or registry replacement during fsync loses the proof.
	latest, _ := c.pool.View()
	currentIDs, ok := latest.ExclusiveDevices(entry)
	if !ok || snap.Generation != latest.Generation || !slices.Equal(ids, currentIDs) {
		return flow.RemovalPlan{}, config.NewError(4, "removal_ownership_changed", "Device ownership changed. Retry after synchronization.")
	}
	return flow.RemovalPlan{Confirm: func() (bool, error) { return c.confirmRemoval(key) }}, nil
}

func (c *Connector) confirmRemoval(key removalKey) (bool, error) {
	c.life.Lock()
	defer c.life.Unlock()
	c.afterRemoval()
	defer c.wakeCatalog()
	rec, err := readRecordFile(c.root)
	if err != nil || !key.current(rec.Binding) {
		return false, err
	}
	for i, e := range rec.Removals {
		if e.removalKey == key && e.State == pendingRemove {
			if c.flowWrites != 0 {
				// An initially empty gate may still own a detached POST.
				c.flowRefresh = true
			}
			rec.Removals[i].State = readyToSend
			if c.publishBinding(rec) != nil {
				return false, unavailable()
			}
			return true, nil
		}
	}
	return false, nil
}

// Called synchronously for each new registry, even while MQTT is offline.
// A coalesced change notification could miss a short-lived reappearance.
func (c *Connector) observeRegistry(owners pool.DeviceOwners) {
	c.life.Lock()
	defer c.life.Unlock()
	defer c.wakeCatalog()
	rec, err := readRecordFile(c.root)
	if err == nil {
		err = c.pruneRemovals(&rec, owners)
	}
	if err != nil {
		// Retain the veto across a failed write even if the next view drops
		// these IDs again. Re-read the latest record on every retry.
		if c.blockedDevices == nil {
			c.blockedDevices = make(map[string]bool)
		}
		for id := range owners {
			c.blockedDevices[id] = true
		}
	}
}

// Caller holds life. Membership can only shrink. A shared or different
// owner appearing during the engine call also invalidates the candidate.
func (c *Connector) pruneRemovals(rec *bindingRecord, owners pool.DeviceOwners) error {
	changed := false
	for i := range rec.Removals {
		e := &rec.Removals[i]
		before := len(e.DeviceIDs)
		e.DeviceIDs = slices.DeleteFunc(e.DeviceIDs, func(id string) bool {
			owner, present := owners[id]
			prune := c.blockedDevices[id] || present && (e.State == readyToSend || owner != e.EntryID)
			if prune && e.State == readyToSend {
				rec.Catalog.reappeared(id)
			}
			return prune
		})
		changed = changed || len(e.DeviceIDs) != before
	}
	if changed {
		if rec.Catalog != nil && rec.Catalog.Flight != nil && rec.Catalog.Flight.Cancel && c.catalogCancel != nil {
			c.catalogCancel()
		}
		rec.Removals = slices.DeleteFunc(rec.Removals, func(e removalEvent) bool { return len(e.DeviceIDs) == 0 })
		if err := c.publishBinding(*rec); err != nil {
			return unavailable()
		}
	}
	c.blockedDevices = nil
	return nil
}
