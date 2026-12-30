package seenzus

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

func removalSnapshot(ids ...string) pool.Snapshot {
	s := pool.Snapshot{Ready: true, Owners: pool.DeviceOwners{}}
	for _, id := range ids {
		s.Owners[id] = "entry"
		s.Devices = append(s.Devices, pool.Device{ID: id, Sources: []pool.Source{{ID: "entry"}}})
	}
	return s
}

func removalFixture(t *testing.T) (*Connector, *syncFixturePool, Binding) {
	t.Helper()
	c := testPairConnector(t)
	c.parent = nil
	b := storeUnbindFixture(t, c, Binding{Broker: "mqtt://127.0.0.1:1", BridgeID: "bridge", TopicRoot: "test", Source: "web_pair", Environment: "cn", CatalogRemoval: removalCredential{environments["cn"], "bridge", fixtureProof()}})
	s := removalSnapshot("a", "b", "shared")
	s.Owners["shared"] = ""
	p := &syncFixturePool{changed: make(chan struct{}), view: s}
	c.pool = p
	c.afterRemoval = func() { p.replace(pool.Snapshot{}) }
	seedRemovalLedger(t, c, b)
	return c, p, b
}

func seedRemovalLedger(t *testing.T, c *Connector, b Binding) {
	t.Helper()
	c.catalogEpoch = uuid()
	l := newCatalogLedger(b, c.catalogEpoch)
	l.Next = 2
	for _, id := range []string{"a", "b", "new", "shared"} {
		l.Instances[id] = uuid()
		l.Members = append(l.Members, catalogMember{id, l.Instances[id]})
	}
	if err := c.publishBinding(bindingRecord{Binding: b, Catalog: l}); err != nil {
		t.Fatal(err)
	}
}

func removalRecord(t *testing.T, c *Connector) bindingRecord {
	t.Helper()
	rec, err := readRecordFile(c.root)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func prepareTestRemoval(t *testing.T, c *Connector) func() error {
	t.Helper()
	plan, err := c.PrepareRemoval("entry")
	if err != nil || plan.Confirm == nil {
		t.Fatal("intent not staged", err)
	}
	return func() error { _, err := plan.Confirm(); return err }
}

func TestActiveRemovalEngineEvidence(t *testing.T) {
	const success = `{"require_restart":false}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"confirmed", 200, success}, {"already absent", 404, ""}, {"failed", 500, success},
		{"accepted", 202, success}, {"empty", 204, ""}, {"invalid", 200, "{"},
		{"unknown", 200, "{}"}, {"conflict", 200, `{"require_restart":false,"success":false}`},
		{"trailing", 200, success + "{}"}, {"timeout", 0, ""}, {"directory sync failure", 200, success},
		{"confirmation sync failure", 200, success},
		{"unready", 200, success}, {"dry run", 200, success}, {"no confirmation", 200, success},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, p, b := removalFixture(t)
			if tc.name == "unready" {
				p.replace(pool.Snapshot{})
			}
			if tc.name == "directory sync failure" {
				c.cloud.barrier = func(string) error { return errors.New("directory sync") }
			}
			var calls atomic.Int32
			if tc.name == "confirmation sync failure" {
				c.cloud.barrier = func(string) error {
					if calls.Load() > 0 {
						return errors.New("confirmation directory sync")
					}
					return nil
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != "DELETE" || r.URL.Path != "/api/config/config_entries/entry/entry" {
					t.Error("unexpected engine call")
				}
				rec, err := readRecordFile(c.root)
				if tc.name != "unready" && (err != nil || len(rec.Removals) != 1 || rec.Removals[0].State != pendingRemove ||
					!rec.Removals[0].current(b) || rec.Removals[0].EntryID != "entry" || rec.Removals[0].Seq != 1 ||
					!slices.Equal(rec.Removals[0].DeviceIDs, []string{"a", "b"})) {
					t.Error("DELETE before exact durable intent")
				}
				if tc.name == "timeout" {
					<-r.Context().Done()
					return
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			if err := config.WritePrivate(c.root, "engine.json", object{"token": "fixture"}); err != nil {
				t.Fatal(err)
			}
			client := engine.New(c.root, "", server.Listener.Addr().(*net.TCPAddr).Port, 0)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			args := object{"id": "entry", "yes": tc.name != "no confirmation", "dry_run": tc.name == "dry run"}
			out, err := flow.Remove(ctx, client, args, c.PrepareRemoval)
			if tc.name == "confirmation sync failure" {
				if err != nil || calls.Load() != 1 || obj(out)["removed"] != "entry" ||
					obj(out)["removal_sync"] != "unknown" || obj(out)["removal_reason"] != "confirmation_failed" {
					t.Fatal("lost local removal receipt or misreported queue after failed confirmation")
				}
				if !c.cloud.resync {
					t.Fatal("failed confirmation did not require a new durability barrier")
				}
				p.replace(removalSnapshot())
				if got, err := c.readyRemovals(b); err == nil || len(got) != 0 {
					t.Fatal("sent unconfirmed event before sync")
				}
				c.cloud.barrier = nil
				if got, err := c.readyRemovals(b); err != nil || len(got) != 1 {
					t.Fatal("lost visible event after sync")
				}
				return
			}
			wantOK := tc.name == "confirmed" || tc.name == "already absent" || tc.name == "unready" || tc.name == "dry run"
			noCall := tc.name == "directory sync failure" || tc.name == "dry run" || tc.name == "no confirmation"
			if (err == nil) != wantOK || noCall && calls.Load() != 0 || !noCall && calls.Load() != 1 {
				t.Fatalf("calls=%d error=%v", calls.Load(), err)
			}
			if tc.name == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("expected engine timeout")
			}
			if tc.name == "unready" && obj(out)["removal_sync"] != "ownership_unproven" {
				t.Fatal("missing ownership warning")
			}
			if tc.name == "confirmed" && obj(out)["removal_sync"] != "queued" {
				t.Fatal("missing queued result")
			}
			if tc.name == "already absent" && obj(out)["removal_reason"] != "already_absent" {
				t.Fatal("missing local-only result")
			}
			rec := removalRecord(t, c)
			if rec.Binding != b {
				t.Fatal("pairing changed")
			}
			if tc.name == "unready" || tc.name == "dry run" || tc.name == "no confirmation" {
				if len(rec.Removals) != 0 || rec.RemovalSeq != 0 {
					t.Fatal("fabricated intent")
				}
				return
			}
			if len(rec.Removals) != 1 || (rec.Removals[0].State == readyToSend) != (tc.name == "confirmed") {
				t.Fatal("wrong durable state")
			}
			p.replace(removalSnapshot())
			restarted := &Connector{root: c.root, pool: p}
			restarted.observeRegistry(pool.DeviceOwners{})
			got, err := restarted.readyRemovals(b)
			if err != nil || (len(got) != 0) != (tc.name == "confirmed") {
				t.Fatal("incorrect restart recovery", err)
			}
		})
	}
}

func TestActiveRemovalRecoveryReaddAndAck(t *testing.T) {
	c, p, b := removalFixture(t)
	if err := prepareTestRemoval(t, c)(); err != nil {
		t.Fatal(err)
	}
	if got, err := c.readyRemovals(b); err != nil || len(got) != 0 {
		t.Fatal("sent before fresh registry")
	}
	p.replace(removalSnapshot())
	got, err := c.readyRemovals(b)
	if err != nil || len(got) != 1 || !slices.Equal(got[0].DeviceIDs, []string{"a", "b"}) {
		t.Fatal("wrong initial event", err)
	}
	key := got[0].removalKey
	for _, change := range []func(*removalKey){
		func(k *removalKey) { k.Seq++ }, func(k *removalKey) { k.EventID = uuid() },
		func(k *removalKey) { k.BindingID = "other" }, func(k *removalKey) { k.BridgeID = "other" },
	} {
		wrong := key
		change(&wrong)
		if err := c.ackRemoval(wrong); err != nil {
			t.Fatal(err)
		}
	}
	// Even a hidden device with a different owner vetoes late deletion.
	c.observeRegistry(pool.DeviceOwners{"a": "other"})
	c.observeRegistry(pool.DeviceOwners{})
	restarted := &Connector{root: c.root, pool: p, afterRemoval: c.afterRemoval, catalogEpoch: c.catalogEpoch}
	got, err = restarted.readyRemovals(b)
	if err != nil || len(got) != 1 || !slices.Equal(got[0].DeviceIDs, []string{"b"}) || got[0].removalKey != key {
		t.Fatal("lost or resurrected devices", err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if err := restarted.ackRemoval(key); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(removalRecord(t, c).Removals) != 0 {
		t.Fatal("ack not durable")
	}
	p.replace(removalSnapshot("b"))
	if err := prepareTestRemoval(t, restarted)(); err != nil {
		t.Fatal(err)
	}
	if err := restarted.ackRemoval(key); err != nil {
		t.Fatal(err)
	}
	rec := removalRecord(t, c)
	if len(rec.Removals) != 1 || rec.Removals[0].Seq != 2 || rec.Removals[0].EventID == key.EventID {
		t.Fatal("sequence or event identity reused")
	}
	restarted.observeRegistry(pool.DeviceOwners{"b": "entry"})
	if len(removalRecord(t, c).Removals) != 0 {
		t.Fatal("empty event left live")
	}
}

func TestActiveRemovalGenerationFences(t *testing.T) {
	for _, transition := range []string{"unbind", "same bridge rebind", "bridge change", "revocation"} {
		t.Run(transition, func(t *testing.T) {
			c, p, b := removalFixture(t)
			if err := prepareTestRemoval(t, c)(); err != nil {
				t.Fatal(err)
			}
			p.replace(removalSnapshot("new"))
			late := prepareTestRemoval(t, c)
			var err error
			switch transition {
			case "unbind":
				_, err = c.Do(t.Context(), "unbind", object{"force": true, "yes": true})
			case "same bridge rebind":
				_, err = c.storeBinding(b, b)
			case "bridge change":
				b.BridgeID = "different"
				err = c.writeBinding(b)
			case "revocation":
				b.Retiring = true
				err = c.writeBinding(b)
			}
			if err != nil || late() != nil {
				t.Fatal("transition", err)
			}
			rec := removalRecord(t, c)
			if len(rec.Removals) != 0 || rec.RemovalSeq != 2 {
				t.Fatal("old generation survived")
			}
		})
	}
}

func TestActiveRemovalBarrierAfterRename(t *testing.T) {
	c, p, b := removalFixture(t)
	done := prepareTestRemoval(t, c)
	fail := func(string) error { return errors.New("directory sync") }
	c.cloud.barrier = fail
	if done() == nil {
		t.Fatal("ignored final barrier")
	}
	p.replace(removalSnapshot())
	restarted := &Connector{root: c.root, pool: p, cloud: cloudSync{barrier: fail}}
	if events, err := restarted.readyRemovals(b); err == nil || len(events) != 0 {
		t.Fatal("visible rename trusted before sync")
	}
	restarted.cloud.barrier = nil
	events, err := restarted.readyRemovals(b)
	if err != nil || len(events) != 1 {
		t.Fatal("durable event missing")
	}
	restarted.cloud.barrier = fail
	if restarted.ackRemoval(events[0].removalKey) == nil || restarted.ackRemoval(events[0].removalKey) == nil {
		t.Fatal("ack trusted before sync")
	}
	restarted.cloud.barrier = nil
	if err := restarted.ackRemoval(events[0].removalKey); err != nil || len(removalRecord(t, c).Removals) != 0 {
		t.Fatal("ack retry failed", err)
	}
}

func TestActiveRemovalRegistryRace(t *testing.T) {
	c, p, b := removalFixture(t)
	c.cloud.barrier = func(string) error {
		p.replace(removalSnapshot("a"))
		return nil
	}
	if plan, err := c.PrepareRemoval("entry"); plan.Confirm != nil || err == nil {
		t.Fatal("allowed DELETE after candidate set changed during intent fsync")
	}
	c.cloud.barrier = nil
	p.replace(removalSnapshot("a", "b"))
	done := prepareTestRemoval(t, c)
	c.observeRegistry(pool.DeviceOwners{"a": "", "b": "entry"})
	if err := done(); err != nil {
		t.Fatal(err)
	}
	p.replace(removalSnapshot())
	got, err := c.readyRemovals(b)
	if err != nil || len(got) != 1 || got[0].Seq != 2 || !slices.Equal(got[0].DeviceIDs, []string{"b"}) {
		t.Fatal("lost concurrent ownership change", err)
	}
	c.cloud.barrier = func(string) error {
		p.replace(removalSnapshot("b"))
		return nil
	}
	if got, err = c.readyRemovals(b); err != nil || len(got) != 0 {
		t.Fatal("re-add during recovery barrier escaped")
	}
	c.cloud.barrier = nil
	if got, err = c.readyRemovals(b); err != nil || len(got) != 0 {
		t.Fatal("re-added ID survived retry")
	}
}

func TestActiveRemovalLegacyRestoreDoesNotRollBackAck(t *testing.T) {
	c, p, b := removalFixture(t)
	if err := prepareTestRemoval(t, c)(); err != nil {
		t.Fatal(err)
	}
	staging := testPairConnector(t)
	backup := removalRecord(t, c)
	if err := config.WritePrivate(staging.root, bindingFile, backup); err != nil {
		t.Fatal(err)
	}
	if err := c.ackRemoval(backup.Removals[0].removalKey); err != nil {
		t.Fatal(err)
	}
	p.replace(removalSnapshot("new"))
	if err := prepareTestRemoval(t, c)(); err != nil {
		t.Fatal(err)
	}
	if err := PreserveCloudBinding(c.root, staging.root); err != nil {
		t.Fatal(err)
	}
	rec := removalRecord(t, staging)
	if rec.Binding != b || rec.RemovalSeq != 2 || len(rec.Removals) != 1 || rec.Removals[0].Seq != 2 {
		t.Fatal("restored stale legacy queue")
	}
}

func TestActiveRemovalCloudRetirement(t *testing.T) {
	t.Setenv("SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS", "fixture")
	f := cloudTest(t, func(*unbindFixture, string, object) (int, object) {
		t.Error("unexpected cloud request")
		return 500, nil
	})
	c := f.c
	c.trust = map[string]bool{"fixture": true}
	f.b.Environment = "fixture"
	f.b.CatalogRemoval = removalCredential{f.b.Cloud.API, f.b.BridgeID, fixtureProof()}
	seedRemovalLedger(t, c, f.b)
	p := &syncFixturePool{changed: make(chan struct{}), view: removalSnapshot("a")}
	c.pool = p
	if err := prepareTestRemoval(t, c)(); err != nil {
		t.Fatal(err)
	}
	ack := unbindReceipt{API: f.b.Cloud.API, ID: f.b.Cloud.ID, Operation: f.op, Proof: f.ack, Expires: time.Now().Add(time.Hour)}
	if err := c.stageReceipt(f.b, ack); err != nil {
		t.Fatal(err)
	}
	rec := removalRecord(t, c)
	if !rec.Retiring || len(rec.Receipts) != 1 || len(rec.Removals) != 0 {
		t.Fatal("cloud retirement did not atomically invalidate deletion")
	}
}

// Local phase-one queue probes only. Production settlement requires the seven-field HTTPS receipt.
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

func TestRemovalReasons(t *testing.T) {
	for _, reason := range []string{"non_exclusive", "cloud_disabled", "baseline_pending", "ledger_paused", "pairing_missing_catalog_removal_proof"} {
		c, p, b := removalFixture(t)
		rec := removalRecord(t, c)
		switch reason {
		case "non_exclusive":
			p.replace(removalSnapshot())
		case "cloud_disabled":
			c.catalogDisabledBinding = b.BindingID
			c.catalogEpoch = ""
			rec.Catalog = nil
		case "baseline_pending":
			rec.Catalog.Next = 1
		case "ledger_paused":
			rec.Catalog.Stopped = true
		case "pairing_missing_catalog_removal_proof":
			rec.CatalogRemoval = removalCredential{}
			rec.Catalog = nil
		}
		if err := c.publishBinding(rec); err != nil {
			t.Fatal(err)
		}
		plan, err := c.PrepareRemoval("entry")
		if err != nil || plan.Reason != reason || plan.Confirm != nil || len(removalRecord(t, c).Removals) != 0 {
			t.Fatal(reason, plan.Reason, err)
		}
		if reason != "non_exclusive" && c.status(rec.Binding)["catalog_removal_reason"] != reason {
			t.Fatal("missing status", reason)
		}
	}
}
