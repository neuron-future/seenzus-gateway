package seenzus

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

type jointRow struct {
	RawBody                string
	Ack, Cancel, CancelAck object
}
type jointCatalog struct {
	Only, Route        string
	Status, Enabled    object
	Frames             map[string]jointRow
	Traces             map[string][]string
	MQTTCatalog        struct{ Devices []object }
	MQTTStateCandidate object
}

func jointFixture(t *testing.T) jointCatalog {
	t.Helper()
	path := os.Getenv("SEENZUS_CATALOG_JOINT")
	if path == "" {
		t.Skip("set SEENZUS_CATALOG_JOINT to the read-only joint-v1.json fixture")
	}
	raw, err := os.ReadFile(path)
	if err != nil || frameDigest(raw) != "1bb385db2aabb0455e54d56f7aea577924c08fdf4ccb68748427da67dfff21fa" {
		t.Fatal("unexpected joint fixture")
	}
	var j jointCatalog
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&j) != nil || j.Only != "synthetic" || j.Route != "/api/seenzus/mote/catalog-removal/v1" ||
		len(j.Frames) != 4 || len(j.Traces) != 3 {
		t.Fatal("joint schema changed")
	}
	return j
}

func jointObject(raw []byte) object {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var o object
	_ = d.Decode(&o)
	return o
}

func (row jointRow) frame(t *testing.T) catalogFrame {
	t.Helper()
	// Never remarshal rawBody before checking its exact UTF-8 digest.
	raw := []byte(row.RawBody)
	digest := frameDigest(raw)
	var f catalogFrame
	if json.Unmarshal(raw, &f) != nil || f.receipt(row.Ack, digest) != "committed" || f.receipt(row.CancelAck, digest) != "cancelled" ||
		!maps.Equal(jointObject(f.cancelBody(digest)), row.Cancel) {
		t.Fatal("fixture bytes/ack/cancel mismatch")
	}
	return f
}

func TestCatalogRemovalJointV1(t *testing.T) {
	j := jointFixture(t)
	bridge := str(j.Status["bridgeId"])
	epoch, next, ok := readCatalogStatus(j.Enabled, bridge)
	if !ok || next != 1 || !maps.Equal(jointObject(statusBody(bridge)), j.Status) {
		t.Fatal("status schema mismatch")
	}
	for name, row := range j.Frames {
		t.Run(name, func(t *testing.T) {
			f := row.frame(t)
			for k := range row.Ack {
				bad := maps.Clone(row.Ack)
				bad[k] = "wrong"
				if f.receipt(bad, frameDigest([]byte(row.RawBody))) != "" {
					t.Fatal("accepted bad receipt", k)
				}
				delete(bad, k)
				if f.receipt(bad, frameDigest([]byte(row.RawBody))) != "" {
					t.Fatal("accepted incomplete receipt", k)
				}
			}
			extra := maps.Clone(row.Ack)
			extra["ok"] = true
			if f.receipt(extra, frameDigest([]byte(row.RawBody))) != "" {
				t.Fatal("accepted ambiguous receipt")
			}
		})
	}
	for _, trace := range []string{"committedFirst", "cancelFirst"} {
		t.Run(trace, func(t *testing.T) {
			c, p, b := removalFixture(t)
			b.BridgeID = bridge
			b.CatalogRemoval.BridgeID = bridge
			c.catalogEpoch = epoch
			rec := bindingRecord{Binding: b, Catalog: newCatalogLedger(b, epoch)}
			first := removalSnapshot("d1", "d2", "d3")
			first.Owners["d3"] = "" // shared even though only one visible source
			p.replace(first)
			save := func() {
				t.Helper()
				if err := c.publishBinding(rec); err != nil {
					t.Fatal(err)
				}
				rec = removalRecord(t, c)
			}
			plan := func(name string) catalogFrame {
				t.Helper()
				row := j.Frames[name]
				f := row.frame(t)
				mint := []string{}
				for _, m := range f.Members {
					if rec.Catalog.Instances[m.DeviceID] == "" {
						mint = append(mint, m.InstanceID)
					}
				}
				mint = append(mint, f.Operation)
				v, _ := p.View()
				if !rec.planFrame(v, func() string { id := mint[0]; mint = mint[1:]; return id }) {
					t.Fatal("frame not planned", name)
				}
				save()
				if string(rec.Catalog.Flight.Raw) != row.RawBody {
					t.Fatal("wire mismatch", name)
				}
				return f
			}
			apply := func(f catalogFrame, row jointRow, reply object) {
				t.Helper()
				if !rec.settle(f, frameDigest([]byte(row.RawBody)), reply) {
					t.Fatal("exact ACK rejected")
				}
				save()
			}
			f := plan("first")
			apply(f, j.Frames["first"], j.Frames["first"].Ack)
			if err := prepareTestRemoval(t, c)(); err != nil {
				t.Fatal(err)
			}
			p.replace(removalSnapshot("d3"))
			rec = removalRecord(t, c)
			drop := plan("drop")
			row := j.Frames["drop"]
			restart := func() {
				c = &Connector{root: c.root, pool: p, catalogEpoch: epoch}
				rec = removalRecord(t, c)
				if c.syncBindingRecord() != nil {
					t.Fatal("restart barrier")
				}
				c.projectCatalog(rec)
			}
			if trace == "committedFirst" {
				restart()
			}
			v := removalSnapshot("d1", "d3")
			v.Devices[0].Entities = []pool.Entity{{ID: "light.d1", DeviceID: "d1", State: "on", Available: true, Attributes: object{}}}
			p.replace(v)
			c.observeRegistry(v.Owners)
			rec = removalRecord(t, c)
			x := rec.Catalog.Flight
			if !x.Cancel || string(x.Raw) != row.RawBody || !maps.Equal(jointObject(drop.cancelBody(x.Digest)), row.Cancel) {
				t.Fatal("cancel altered original")
			}
			if view, _ := c.mqttPool(b).View(); len(view.Devices) != 1 || view.Devices[0].ID != "d3" {
				t.Fatal("unresolved ID became visible")
			}
			terminal, name := row.Ack, "readdAfterCommit"
			if trace == "cancelFirst" {
				terminal, name = row.CancelAck, "remainingAfterCancel"
			}
			apply(drop, row, terminal)
			replay := func() {
				if rec.settle(drop, x.Digest, terminal) {
					t.Fatal("late duplicate advanced queue")
				}
			}
			if trace == "cancelFirst" {
				restart()
				replay()
			}
			f = plan(name)
			replay()
			apply(f, j.Frames[name], j.Frames[name].Ack)
			replay()
			if rec.Catalog.Next != 4 || len(rec.Removals) != 0 || rec.Catalog.Flight != nil {
				t.Fatal("partial re-add did not settle")
			}
			projected, _ := c.mqttPool(b).View()
			devices := catalog(b, projected, "startup_snapshot", "")["devices"].([]object)
			if len(devices) != 2 || len(projected.Devices[0].Entities) != 1 {
				t.Fatal("re-add absent after ACK")
			}
			state := stateAt(b, projected.Devices[0].Entities[0], "ha_state_changed", "", str(j.MQTTStateCandidate["ts"]))
			for _, k := range []string{"deviceId", "instanceId"} {
				if devices[0][k] != j.MQTTCatalog.Devices[0][k] || state[k] != j.MQTTStateCandidate[k] {
					t.Fatal("MQTT identity mismatch", k)
				}
			}
			for _, k := range []string{"bridgeId", "entityId", "state", "available", "source", "ts"} {
				if state[k] != j.MQTTStateCandidate[k] {
					t.Fatal("state mismatch", k)
				}
			}
			t.Log(j.Traces[trace])
		})
	}
	t.Run("deny", func(t *testing.T) {
		if !slices.Equal(j.Traces["deny"], []string{"same seq different operation or digest", "skipped seq", "old epoch", "wrong bridge", "revoked proof", "old instance after readd", "no baseline"}) {
			t.Fatal("new trace")
		}
		f := j.Frames["drop"].frame(t)
		l := &catalogLedger{BridgeID: bridge, Epoch: epoch, Next: 2, Flight: &storedFrame{Raw: []byte(j.Frames["drop"].RawBody), Digest: str(j.Frames["drop"].Ack["frameSha256"])}}
		if _, ok := l.decode(); !ok {
			t.Fatal("fixture slot rejected")
		}
		for _, key := range []string{"epoch", "bridgeId", "seq", "operationId", "frameSha256"} {
			o := maps.Clone(j.Frames["drop"].Ack)
			o[key] = uuid()
			if f.receipt(o, l.Flight.Digest) != "" {
				t.Fatal("wrong slot accepted", key)
			}
		}
		l.Next = 1
		if _, ok := l.decode(); ok {
			t.Fatal("sent removal without baseline")
		}
		if !stopCatalog(401) || !stopCatalog(403) {
			t.Fatal("revocation did not stop")
		}
	})
}
