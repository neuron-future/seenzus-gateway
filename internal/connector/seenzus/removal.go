package seenzus

import (
	"slices"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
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
	EntryID   string   `json:"entry_id"`
	DeviceIDs []string `json:"device_ids"`
	State     string   `json:"state"`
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
func (c *Connector) PrepareRemoval(entry string) (confirm func() error, ownershipKnown bool, err error) {
	c.life.Lock()
	defer c.life.Unlock()
	snap, _ := c.pool.View()
	ids, known := snap.ExclusiveDevices(entry)
	if len(ids) == 0 {
		return nil, known, nil
	}
	rec, err := readRecordFile(c.root)
	if err != nil {
		return nil, known, err
	}
	if _, err = validatedBinding(rec.Binding); err != nil || rec.RemovalSeq == ^uint64(0) {
		return nil, known, unavailable()
	}
	if !activeForRemoval(rec.Binding) {
		return nil, known, nil
	}
	// Use the same lazy upgrade as authenticated local binding status.
	if rec.BindingID == "" {
		rec.BindingID, err = config.Random()
		if err != nil {
			return nil, known, unavailable()
		}
	}
	rec.RemovalSeq++
	key := removalKey{rec.BridgeID, rec.BindingID, uuid(), rec.RemovalSeq}
	if !key.current(rec.Binding) {
		return nil, known, unavailable()
	}
	rec.Removals = append(rec.Removals, removalEvent{key, entry, ids, pendingRemove})
	if c.publishBinding(rec) != nil {
		return nil, known, unavailable()
	}
	// An invalidation or registry replacement during fsync loses the proof.
	latest, _ := c.pool.View()
	currentIDs, ok := latest.ExclusiveDevices(entry)
	if !ok || snap.Generation != latest.Generation || !slices.Equal(ids, currentIDs) {
		return nil, false, config.NewError(4, "removal_ownership_changed", "Device ownership changed. Retry after synchronization.")
	}
	return func() error { return c.confirmRemoval(key) }, true, nil
}

func (c *Connector) confirmRemoval(key removalKey) error {
	c.life.Lock()
	defer c.life.Unlock()
	c.afterRemoval()
	rec, err := readRecordFile(c.root)
	if err != nil || !key.current(rec.Binding) {
		return err
	}
	for i, e := range rec.Removals {
		if e.removalKey == key && e.State == pendingRemove {
			rec.Removals[i].State = readyToSend
			if c.publishBinding(rec) != nil {
				return unavailable()
			}
			break
		}
	}
	return nil
}

// Called synchronously for each new registry, even while MQTT is offline.
// A coalesced change notification could miss a short-lived reappearance.
func (c *Connector) observeRegistry(owners pool.DeviceOwners) {
	c.life.Lock()
	defer c.life.Unlock()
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
			return c.blockedDevices[id] || present && (e.State == readyToSend || owner != e.EntryID)
		})
		changed = changed || len(e.DeviceIDs) != before
	}
	if changed {
		rec.Removals = slices.DeleteFunc(rec.Removals, func(e removalEvent) bool { return len(e.DeviceIDs) == 0 })
		if err := c.publishBinding(*rec); err != nil {
			return unavailable()
		}
	}
	c.blockedDevices = nil
	return nil
}

// Reopen and fence the durable outbox at each read, including the first
// read after restart. Never return events against an unsynchronized pool.
func (c *Connector) readyRemovals(b Binding) ([]removalEvent, error) {
	c.life.Lock()
	defer c.life.Unlock()
	snap, changed := c.pool.View()
	if !snap.Ready || snap.Owners == nil {
		return nil, nil
	}
	rec, err := readRecordFile(c.root)
	if err != nil || rec.BridgeID != b.BridgeID || rec.BindingID != b.BindingID || !activeForRemoval(rec.Binding) {
		return nil, err
	}
	if _, err = validatedBinding(rec.Binding); err != nil || c.syncBindingRecord() != nil {
		return nil, unavailable()
	}
	if err = c.pruneRemovals(&rec, snap.Owners); err != nil {
		return nil, err
	}
	var events []removalEvent
	for _, e := range rec.Removals {
		if e.current(rec.Binding) && e.State == readyToSend && e.Seq > 0 && e.Seq <= rec.RemovalSeq &&
			e.EventID != "" && e.EntryID != "" && len(e.DeviceIDs) != 0 {
			events = append(events, e)
		}
	}
	// Syncing or pruning may have yielded to a registry update. The observer
	// will run once life is released. Do not hand off a now-stale view.
	select {
	case <-changed:
		return nil, nil
	default:
		return events, nil
	}
}

func (c *Connector) ackRemoval(key removalKey) error {
	c.life.Lock()
	defer c.life.Unlock()
	rec, err := readRecordFile(c.root)
	if err != nil || !key.current(rec.Binding) {
		return err
	}
	for i, e := range rec.Removals {
		if e.removalKey == key && e.State == readyToSend {
			rec.Removals = slices.Delete(rec.Removals, i, i+1)
			return c.publishBinding(rec)
		}
	}
	// A previous ACK may have replaced the file but failed its last sync.
	return c.syncBindingRecord()
}
