package authsession

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestCompletedSummaryReconcilesDelayedDevices(t *testing.T) {
	const existing = "private-existing-device"
	const late = "private-late-device"
	const entry = "account-created"
	var scoped []any
	var unavailable bool
	scopedReads := 0
	flowCalls := 0
	m := New(t.TempDir(), 8123, guarded(t, func(_ context.Context, g, a string, in object) (any, error) {
		switch g + "/" + a {
		case "device/list":
			if in["fields"] != "id" {
				t.Fatal("only device IDs are needed")
			}
			if in["integration"] == nil {
				return []object{{"id": existing}}, nil
			}
			if in["integration"] != entry {
				t.Fatal("wrong account for completion summary")
			}
			scopedReads++
			if unavailable {
				return nil, errors.New("device pool is synchronizing")
			}
			return scoped, nil
		case "integration/search":
			return []object{{"domain": "mqtt", "source": "builtin"}}, nil
		case "integration/connect":
			flowCalls++
			return object{"entry_id": entry, "state": "loaded"}, nil
		}
		t.Fatal("unexpected command")
		return nil, nil
	}))
	defer m.Close()
	session := start(t, m, Request{Kind: "integration", Domain: "mqtt"})
	scoped = []any{object{"id": existing}}
	initial := submit(t, m, session.SessionID, 1, "start", nil)
	if initial.State != "completed" || initial.Summary.DeviceCount == nil || *initial.Summary.DeviceCount != 0 {
		t.Fatal("incorrect initial completion")
	}
	if _, e := m.View("other", session.SessionID); e == nil {
		t.Fatal("other browser read completion")
	}
	if _, e := m.Status("other", session.SessionID); e == nil {
		t.Fatal("other agent read completion")
	}
	if scopedReads != 1 {
		t.Fatal("unauthorized reads reached the device pool")
	}
	unavailable = true
	pending, e := m.Status("owner", session.SessionID)
	if e != nil || pending.State != "completed" || pending.Summary.EntryID != entry || pending.Summary.DeviceCount != nil {
		t.Fatal("unavailable pool fabricated a count")
	}
	unavailable = false
	scoped = append(scoped, object{"id": late}, object{"id": late})
	browser, e := m.View("browser", session.SessionID)
	if e != nil || browser.Summary.DeviceCount == nil || *browser.Summary.DeviceCount != 1 || browser.Revision != initial.Revision {
		t.Fatal("browser did not reconcile the delayed device")
	}
	scoped = append(scoped, object{"id": "second-private-device"})
	agent, e := m.Status("owner", session.SessionID)
	if e != nil || agent.Summary.DeviceCount == nil || *agent.Summary.DeviceCount != 2 || agent.FirstConnection || agent.Status != "completed" || agent.AuthURL != "" {
		t.Fatal("poll did not reconcile the latest snapshot")
	}
	if *initial.Summary.DeviceCount != 0 || *browser.Summary.DeviceCount != 1 || flowCalls != 1 {
		t.Fatal("a read mutated an earlier result or repeated the authorization")
	}
	waited, err := m.Wait(t.Context(), "owner", session.SessionID, time.Second)
	if err != nil || waited.Summary.DeviceCount == nil || *waited.Summary.DeviceCount != 2 || flowCalls != 1 {
		t.Fatal("wait did not reconcile discovery")
	}
	assertHidden(t, agent, existing, late, "second-private-device")
	assertHidden(t, browser, existing, late)
	held := m.sessions[session.SessionID]
	m.Close()
	if held.before != nil {
		t.Fatal("expiry retained the device baseline")
	}
}

func TestCompletedSummaryRequiresBaseline(t *testing.T) {
	m := New(t.TempDir(), 8123, guarded(t, func(_ context.Context, g, a string, in object) (any, error) {
		switch g + "/" + a {
		case "device/list":
			if in["integration"] != nil {
				t.Fatal("cannot infer newly added devices without a baseline")
			}
			return nil, errors.New("pool unavailable when authorization began")
		case "integration/search":
			return []object{}, nil
		case "integration/connect":
			return object{"entry_id": "created", "state": "loaded"}, nil
		}
		t.Fatal("unexpected command")
		return nil, nil
	}))
	defer m.Close()
	session := start(t, m, Request{Kind: "integration", Domain: "mqtt"})
	v := submit(t, m, session.SessionID, 1, "start", nil)
	p, e := m.Status("owner", session.SessionID)
	if e != nil || v.State != "completed" || p.State != "completed" || v.Summary.DeviceCount != nil || p.Summary.DeviceCount != nil {
		t.Fatal("a missing baseline must leave the count unknown")
	}
}
