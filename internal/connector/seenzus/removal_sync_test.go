package seenzus

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

// The script and all client observation cross channels. The server never
// guesses the expected request type from what the client happened to send.
type catalogStep struct {
	kind string
	code int
	body object
}

type catalogHarness struct {
	t           *testing.T
	c           *Connector
	p           *syncFixturePool
	b           Binding
	epoch       string
	steps       chan catalogStep
	requests    chan []byte
	pauseCancel chan (<-chan struct{})
}

func newCatalogHarness(t *testing.T) *catalogHarness {
	t.Helper()
	t.Setenv("SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS", "fixture")
	proof := fixtureProof()
	c := testPairConnector(t)
	c.parent = nil
	h := &catalogHarness{t: t, c: c, epoch: uuid(), steps: make(chan catalogStep, 8), requests: make(chan []byte, 8)}
	h.pauseCancel = make(chan (<-chan struct{}), 1)
	root := c.root
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || r.URL.RequestURI() != "/api/seenzus/mote/catalog-removal/v1" || r.Method != "POST" ||
			r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Cache-Control") != "no-store" || r.Header.Get("Authorization") != "Bearer "+proof {
			t.Error("incorrect catalog transport")
			w.WriteHeader(400)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		o := jointObject(raw)
		var step catalogStep
		select {
		case step = <-h.steps:
		default:
			t.Error("unscripted request")
			w.WriteHeader(400)
			return
		}
		if o["kind"] != step.kind || o["bridgeId"] != "bridge" || wireNumber(o["version"]) != 1 {
			t.Error("unexpected request shape", step.kind)
		}
		if step.kind == "status" {
			if len(o) != 3 {
				t.Error("extra status fields")
			}
		} else {
			rec, err := readRecordFile(root)
			if err != nil || rec.Catalog == nil || rec.Catalog.Flight == nil {
				t.Error("frame sent before persistence")
				return
			}
			x := rec.Catalog.Flight
			want := x.Raw
			if x.Cancel {
				f, ok := rec.Catalog.decode()
				if !ok {
					t.Error("invalid flight")
				}
				want = f.cancelBody(x.Digest)
			}
			if !bytes.Equal(raw, want) || frameDigest(x.Raw) != x.Digest || len(o) != 8 && step.kind != "cancel" ||
				o["bindingId"] != nil || o["eventId"] != nil || o["removedDeviceIds"] != nil || o["removedConfigEntryIds"] != nil {
				t.Error("frame changed after publication")
			}
			if step.body == nil {
				state := "committed"
				if x.Cancel {
					state = "cancelled"
				}
				step.body = object{"version": 1, "bridgeId": "bridge", "epoch": o["epoch"], "seq": o["seq"], "operationId": o["operationId"], "frameSha256": x.Digest, "state": state}
			}
			h.requests <- raw
			if x.Cancel {
				select {
				case release := <-h.pauseCancel:
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				default:
				}
			}
		}
		if step.code == 0 {
			<-r.Context().Done()
			return
		}
		if step.code == 302 {
			w.Header().Set("Location", "/refused")
		}
		w.WriteHeader(step.code)
		_ = json.NewEncoder(w).Encode(step.body)
	}))
	old := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { srv.Close(); http.DefaultTransport = old })
	h.b = storeUnbindFixture(t, c, Binding{Source: "web_pair", Broker: "mqtts://fixture.invalid", BridgeID: "bridge", TopicRoot: "test", Environment: "fixture",
		CatalogRemoval: removalCredential{srv.URL + "/api/seenzus", "bridge", proof}})
	h.p = &syncFixturePool{changed: make(chan struct{}), view: removalSnapshot("d1", "d2", "d3")}
	h.p.view.Owners["d3"] = ""
	c.pool = h.p
	c.afterRemoval = func() { h.p.replace(pool.Snapshot{}) }
	return h
}

func (h *catalogHarness) status(next int) {
	o := object{"version": 1, "bridgeId": "bridge", "enabled": next != 0}
	if next != 0 {
		o["epoch"], o["nextSeq"] = h.epoch, next
	}
	h.steps <- catalogStep{"status", 200, o}
}

func (h *catalogHarness) round(next int, kind string, code int, body object) []byte {
	h.t.Helper()
	h.status(next)
	if kind != "" {
		h.steps <- catalogStep{kind, code, body}
	}
	_, retry := h.c.catalogRound(h.t.Context())
	if len(h.steps) != 0 || retry != (kind != "" && (!stopCatalog(code) && (code != 200 || body != nil))) {
		h.t.Fatal("unexpected attempt or retry", kind, code, retry)
	}
	if kind == "" {
		return nil
	}
	select {
	case raw := <-h.requests:
		return raw
	default:
		h.t.Fatal("missing frame")
		return nil
	}
}

func (h *catalogHarness) remove() {
	h.t.Helper()
	if err := prepareTestRemoval(h.t, h.c)(); err != nil {
		h.t.Fatal(err)
	}
	h.p.replace(removalSnapshot("d3"))
}

func (h *catalogHarness) restart() {
	h.c = &Connector{root: h.c.root, pool: h.p, afterRemoval: h.c.afterRemoval}
	h.c.projectCatalog(removalRecord(h.t, h.c))
}

func TestCatalogRemovalTransport(t *testing.T) {
	h := newCatalogHarness(t)
	h.round(0, "", 0, nil)
	if plan, err := h.c.PrepareRemoval("entry"); err != nil || plan.Confirm != nil || plan.Reason != "cloud_disabled" {
		t.Fatal("collected while disabled")
	}
	original := h.round(1, "baseline", 503, nil)
	if plan, err := h.c.PrepareRemoval("entry"); err != nil || plan.Confirm != nil || plan.Reason != "baseline_pending" {
		t.Fatal("failed baseline marked ready")
	}
	h.restart()
	for _, code := range []int{429, 302, 500, 200} {
		got := h.round(2, "baseline", code, nil)
		if !bytes.Equal(got, original) {
			t.Fatal("lost ACK changed request bytes")
		}
	}
	h.round(2, "", 0, nil)
	h.remove()
	drop := h.round(2, "integration_removed", 200, object{"state": "committed"})
	h.restart()
	if !bytes.Equal(drop, h.round(3, "integration_removed", 503, nil)) {
		t.Fatal("cursor treated as ACK")
	}
	rec := removalRecord(t, h.c)
	first := rec.Catalog.Instances["d1"]
	readd := removalSnapshot("d1", "d3")
	h.p.replace(readd)
	h.c.observeRegistry(readd.Owners)
	cancel := h.round(3, "cancel", 500, nil)
	h.restart()
	if !bytes.Equal(cancel, h.round(3, "cancel", 200, nil)) || jointObject(cancel)["frameSha256"] != frameDigest(drop) {
		t.Fatal("cancel not durable")
	}
	h.restart()
	next := h.round(3, "integration_removed", 200, nil)
	var f catalogFrame
	if json.Unmarshal(next, &f) != nil || f.Seq != 3 || f.Operation == jointObject(drop)["operationId"] || len(f.Removed) != 1 ||
		f.Removed[0].DeviceID != "d2" || len(f.Members) != 2 || f.Members[0].InstanceID == first {
		t.Fatal("incorrect partial retry")
	}
	h.round(4, "", 0, nil)
	h.epoch = uuid()
	h.round(1, "baseline", 200, nil)
	if l := removalRecord(t, h.c).Catalog; l.Next != 2 || l.Epoch != h.epoch || l.Instances["d1"] == f.Members[0].InstanceID {
		t.Fatal("epoch not isolated")
	}
}

func TestCatalogRemovalPermanentRejection(t *testing.T) {
	for _, code := range []int{400, 401, 403, 409, 413} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			h := newCatalogHarness(t)
			h.round(1, "baseline", 200, nil)
			h.remove()
			raw := h.round(2, "integration_removed", code, nil)
			h.restart()
			h.round(2, "", 0, nil)
			l := removalRecord(t, h.c).Catalog
			if !l.Stopped || l.Next != 2 || l.Flight == nil || !bytes.Equal(l.Flight.Raw, raw) {
				t.Fatal("lost quarantine")
			}
			if code == 413 && (h.c.status(h.b)["catalog_removal_reason"] != catalogRejectedSize || len(h.requests) != 0) {
				t.Fatal("413 retried or not visible")
			}
			want := "ledger_paused"
			if code == 413 {
				want = catalogRejectedSize
			}
			if plan, err := h.c.PrepareRemoval("entry"); err != nil || plan.Confirm != nil || plan.Reason != want {
				t.Fatal("wrong removal pause reason", plan.Reason, err)
			}
			h.round(0, "", 0, nil)
			rec := removalRecord(t, h.c)
			if rec.Catalog != nil || len(rec.Removals) != 0 {
				t.Fatal("disabled epoch replayable")
			}
			h.epoch = uuid()
			h.round(1, "baseline", 200, nil)
		})
	}
}

func TestCatalogRemoval413StopWriteFailure(t *testing.T) {
	h := newCatalogHarness(t)
	h.round(1, "baseline", 200, nil)
	h.remove()
	h.round(2, "integration_removed", 503, nil)
	before := removalRecord(t, h.c)
	h.c.cloud.barrier = func(root string) error {
		if removalRecord(t, h.c).Catalog.Stopped {
			// Simulate a failed replacement leaving the old slot visible.
			if err := config.WritePrivate(root, bindingFile, before); err != nil {
				t.Fatal(err)
			}
			return context.DeadlineExceeded
		}
		return nil
	}
	h.round(2, "integration_removed", 413, nil)
	h.c.cloud.barrier = nil
	h.round(2, "", 0, nil)
	l := removalRecord(t, h.c).Catalog
	if !l.Stopped || l.Next != 2 || l.Reason != catalogRejectedSize || l.Flight == nil || !bytes.Equal(l.Flight.Raw, before.Catalog.Flight.Raw) {
		t.Fatal("413 stop lost after storage failure")
	}
}

func TestCatalogRemovalInFlightReadd(t *testing.T) {
	h := newCatalogHarness(t)
	h.round(1, "baseline", 200, nil)
	h.remove()
	h.status(2)
	h.steps <- catalogStep{"integration_removed", 0, nil}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); h.c.catalogRound(ctx) }()
	select {
	case <-h.requests:
	case <-ctx.Done():
		t.Fatal("missing in-flight delete")
	}
	v := removalSnapshot("d1", "d3")
	h.p.replace(v)
	h.c.observeRegistry(v.Owners)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("old retry not interrupted")
	}
	if !removalRecord(t, h.c).Catalog.Flight.Cancel {
		t.Fatal("cancel not staged")
	}
	h.round(2, "cancel", 200, nil)
	h.round(3, "integration_removed", 200, nil)
}

func TestCatalogRemovalRevokeAndCursor(t *testing.T) {
	h := newCatalogHarness(t)
	h.round(1, "baseline", 200, nil)
	h.remove()
	h.round(2, "integration_removed", 500, nil)
	h.steps <- catalogStep{"status", 403, nil}
	h.c.catalogRound(t.Context())
	if !removalRecord(t, h.c).Catalog.Stopped {
		t.Fatal("revoked proof retried")
	}
	h.epoch = uuid()
	h.round(4, "", 0, nil)
	if !removalRecord(t, h.c).Catalog.Stopped {
		t.Fatal("skipped baseline")
	}
}

func TestCatalogRemovalOldInstanceAndStorageFence(t *testing.T) {
	h := newCatalogHarness(t)
	h.round(1, "baseline", 200, nil)
	h.remove()
	rec := removalRecord(t, h.c)
	rec.Catalog.Instances["d1"] = uuid()
	snap, _ := h.p.View()
	if rec.planFrame(snap, uuid) || !slices.Equal(rec.Removals[0].DeviceIDs, []string{"d1", "d2"}) {
		t.Fatal("old instance consumed")
	}
	var count atomic.Int32
	h.c.cloud.barrier = func(string) error {
		if count.Add(1) == 2 {
			return context.DeadlineExceeded
		}
		return nil
	}
	h.status(2)
	if _, retry := h.c.catalogRound(t.Context()); !retry || len(h.requests) > 0 {
		t.Fatal("sent despite failed barrier")
	}
	h.c.cloud.barrier = nil
	h.restart()
	h.round(2, "integration_removed", 200, nil)
	if len(removalRecord(t, h.c).Removals) != 0 {
		t.Fatal("recovery lost ACK")
	}
}

func TestCatalogRemovalTransientAbsence(t *testing.T) {
	h := newCatalogHarness(t)
	h.round(1, "baseline", 200, nil)
	id := removalRecord(t, h.c).Catalog.Instances["d1"]
	h.p.replace(pool.Snapshot{})
	h.round(2, "", 0, nil)
	h.p.replace(removalSnapshot())
	h.round(2, "snapshot", 200, nil)
	h.restart()
	h.p.replace(removalSnapshot("d1"))
	h.round(3, "snapshot", 200, nil)
	if removalRecord(t, h.c).Catalog.Instances["d1"] != id {
		t.Fatal("ordinary absence rotated identity")
	}
}
