package seenzus

import (
	"encoding/json"
	"encoding/json/jsontext"
	"slices"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

// Exactly one operation may occupy Next. A cancel never edits its original
// bytes. Members is the last committed snapshot. Instances also retains
// identities across ordinary discovery gaps, which are not removals.
type catalogLedger struct {
	BridgeID, BindingID, Epoch string
	Next                       uint64
	Instances                  map[string]string
	// Only IDs with explicit removal evidence need a re-addition fence.
	Protected map[string]bool `json:",omitempty"`
	Members   []catalogMember
	Flight    *storedFrame
	Stopped   bool
	Reason    string `json:",omitempty"`
}

func newCatalogLedger(b Binding, epoch string) *catalogLedger {
	return &catalogLedger{BridgeID: b.BridgeID, BindingID: b.BindingID, Epoch: epoch, Next: 1, Instances: map[string]string{}}
}

func (l *catalogLedger) current(b Binding) bool {
	return l != nil && l.BindingID == b.BindingID && l.BridgeID == b.BridgeID && b.BindingID != "" && activeForRemoval(b)
}

func (l *catalogLedger) decode() (catalogFrame, bool) {
	var f catalogFrame
	x := l.Flight
	if x == nil || frameDigest(x.Raw) != x.Digest || !jsontext.Value(x.Raw).IsValid() || json.Unmarshal(x.Raw, &f) != nil ||
		f.Version != 1 || f.BridgeID != l.BridgeID || f.Epoch != l.Epoch || f.Seq != l.Next || !generationID.MatchString(f.Operation) ||
		f.Members == nil || f.Removed == nil || (f.Kind == "baseline") != (f.Seq == 1) ||
		(f.Kind != "baseline" && f.Kind != "snapshot" && f.Kind != "integration_removed") ||
		(f.Kind == "integration_removed") != (len(f.Removed) > 0) {
		return catalogFrame{}, false
	}
	return f, true
}

func memberOrder(a, b catalogMember) int { return strings.Compare(a.DeviceID, b.DeviceID) }

// The local event sequence and cloud sequence are deliberately separate:
// baseline, snapshots and a cancelled batch each consume one cloud slot.
func (rec *bindingRecord) planFrame(s pool.Snapshot, mint func() string) bool {
	l := rec.Catalog
	if !l.current(rec.Binding) || l.Stopped || l.Next == 0 || l.Next > 1<<53-1 || l.Flight != nil || !s.Ready || s.Owners == nil || l.Instances == nil {
		return false
	}
	f := catalogFrame{Version: 1, BridgeID: l.BridgeID, Epoch: l.Epoch, Seq: l.Next, Kind: "snapshot", Members: []catalogMember{}, Removed: []catalogMember{}}
	for _, d := range s.Devices {
		if _, ok := s.Owners[d.ID]; !ok || d.ID == "" {
			return false
		}
		instance := l.Instances[d.ID]
		if instance == "" {
			instance = mint()
		}
		f.Members = append(f.Members, catalogMember{d.ID, instance})
	}
	slices.SortFunc(f.Members, memberOrder)
	x := &storedFrame{}
	if l.Next == 1 {
		f.Kind = "baseline"
	} else {
		seen := map[string]bool{}
		for _, e := range rec.Removals {
			if !e.current(rec.Binding) || e.State != readyToSend || e.Epoch != l.Epoch {
				continue
			}
			if e.Seq == 0 || e.Seq > rec.RemovalSeq || e.EventID == "" || e.EntryID == "" || len(e.DeviceIDs) == 0 {
				return false
			}
			for _, id := range e.DeviceIDs {
				instance := e.Instances[id]
				_, present := s.Owners[id]
				// Never reinterpret a stale local proof as authority over a
				// different instance. Keep unresolved evidence for review.
				if present || instance == "" || l.Instances[id] != instance {
					return false
				}
				if !seen[id] {
					f.Removed = append(f.Removed, catalogMember{id, instance})
					seen[id] = true
				}
			}
			x.Keys = append(x.Keys, e.removalKey)
		}
		if len(f.Removed) > 0 {
			f.Kind = "integration_removed"
			slices.SortFunc(f.Removed, memberOrder)
		} else if slices.Equal(l.Members, f.Members) {
			return false
		}
	}
	f.Operation = mint()
	x.Raw, _ = json.Marshal(f)
	// Count the actual compact bytes (including JSON escaping), before
	// reserving either a slot or any newly generated instance identities.
	if len(x.Raw) > maxCatalogBytes {
		l.Reason = catalogTooLarge
		return false
	}
	for _, m := range f.Members {
		l.Instances[m.DeviceID] = m.InstanceID
	}
	x.Digest = frameDigest(x.Raw)
	l.Flight = x
	return true
}

func (l *catalogLedger) protect(id string) {
	if l.Protected == nil {
		l.Protected = map[string]bool{}
	}
	l.Protected[id] = true
}

// Prune only local evidence. Reappearing members fence the entire immutable
// operation even when just one of several removed devices has returned.
func (l *catalogLedger) reappeared(id string) {
	if l == nil {
		return
	}
	delete(l.Instances, id)
	l.protect(id)
	if l.Flight == nil {
		return
	}
	f, ok := l.decode()
	if !ok {
		l.Stopped = true
		return
	}
	for _, m := range f.Removed {
		if m.DeviceID == id {
			l.Flight.Cancel = true
			return
		}
	}
}

func (rec *bindingRecord) settle(f catalogFrame, digest string, reply object) bool {
	l := rec.Catalog
	if !l.current(rec.Binding) || l.Flight == nil || l.Flight.Digest != digest || f.Epoch != l.Epoch || f.Seq != l.Next {
		return false
	}
	saved, valid := l.decode()
	if !valid || saved.Operation != f.Operation {
		return false
	}
	f = saved
	switch f.receipt(reply, digest) {
	case "committed":
		l.Members = f.Members
		for _, m := range f.Members {
			if l.Instances[m.DeviceID] == m.InstanceID {
				delete(l.Protected, m.DeviceID)
			}
		}
		for _, m := range f.Removed {
			l.protect(m.DeviceID)
			if l.Instances[m.DeviceID] == m.InstanceID {
				delete(l.Instances, m.DeviceID)
			}
		}
		rec.Removals = slices.DeleteFunc(rec.Removals, func(e removalEvent) bool {
			return e.State == readyToSend && slices.Contains(l.Flight.Keys, e.removalKey)
		})
	case "cancelled":
		// The pruned queue still holds all other targets. Re-prove their
		// absence on the next ready view and assign fresh operation bytes.
		if f.Kind == "baseline" {
			l.Stopped = true
		}
	default:
		return false
	}
	l.Next++
	l.Flight = nil
	return true
}
