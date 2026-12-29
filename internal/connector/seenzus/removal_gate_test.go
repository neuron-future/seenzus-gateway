package seenzus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

func gateClient(t *testing.T, h *catalogHarness, handler http.HandlerFunc) *engine.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	if err := config.WritePrivate(h.c.root, "engine.json", object{"token": "fixture"}); err != nil {
		t.Fatal(err)
	}
	client := engine.New(h.c.root, "", srv.Listener.Addr().(*net.TCPAddr).Port, 0)
	client.BeforeFlowWrite = h.c.BeforeFlowWrite
	return client
}

func TestCatalogRemovalDetachedCreate(t *testing.T) {
	h := newCatalogHarness(t)
	h.round(1, "baseline", 200, nil)
	posted, reply := make(chan struct{}), make(chan struct{})
	cleaning, cleaned := make(chan struct{}), make(chan struct{})
	released := make(chan struct{})
	respond := sync.OnceFunc(func() { close(reply) })
	finish := sync.OnceFunc(func() { close(cleaned) })
	const path = "/api/config/config_entries/flow"
	client := gateClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST " + path:
			close(posted)
			<-reply
			_ = json.NewEncoder(w).Encode(object{"type": "form", "flow_id": "late", "step_id": "user"})
		case "DELETE /api/config/config_entries/entry/entry":
			_ = json.NewEncoder(w).Encode(object{"require_restart": false})
		case "DELETE " + path + "/late":
			close(cleaning)
			<-cleaned
			w.WriteHeader(204)
		default:
			t.Error("unexpected engine request")
			w.WriteHeader(400)
		}
	})
	defer respond()
	defer finish()
	client.BeforeFlowWrite = func(ctx context.Context) (func(), error) {
		release, err := h.c.BeforeFlowWrite(ctx)
		return func() { release(); close(released) }, err
	}
	wait := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("detached create stalled")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := flow.Run(flow.WithRemoteCreate(ctx, func() {}), client, "connect", object{"domain": "demo", "request_id": "detached"})
		result <- err
	}()
	wait(posted)
	cancel()
	if !errors.Is(<-result, context.Canceled) {
		t.Fatal("caller did not detach")
	}
	// No deletion existed at entry. FlowMu is free now, but the network
	// request is still live and may register the very IDs being removed.
	if _, err := flow.Remove(t.Context(), client, object{"id": "entry", "yes": true}, h.c.PrepareRemoval); err != nil {
		t.Fatal(err)
	}
	h.p.replace(removalSnapshot("d3"))
	checkHeld := func(stage string) {
		t.Helper()
		h.c.life.Lock()
		active := h.c.flowWrites
		h.c.life.Unlock()
		if active != 1 {
			t.Errorf("gate open during %s", stage)
			return
		}
		h.c.catalogRound(t.Context())
		rec := removalRecord(t, h.c)
		if rec.Catalog.Flight != nil || len(rec.Removals) != 1 || rec.Removals[0].State != readyToSend || len(h.requests) != 0 {
			t.Errorf("deletion escaped during %s", stage)
		}
	}
	checkHeld("POST")
	respond()
	wait(cleaning)
	checkHeld("late cleanup")
	finish()
	wait(released)
	var flows map[string]object
	if err := config.ReadPrivate(h.c.root, "flows.json", &flows); err != nil || flows["connect/demo/detached"] != nil {
		t.Fatal("gate released before durable late receipt cleanup", err)
	}
	h.round(2, "", 0, nil)
	h.p.replace(removalSnapshot("d1", "d3"))
	var f catalogFrame
	if json.Unmarshal(h.round(2, "integration_removed", 200, nil), &f) != nil || len(f.Removed) != 1 || f.Removed[0].DeviceID != "d2" {
		t.Fatal("did not revalidate against post-cleanup registry")
	}
}

func TestCatalogRemoval413Revoked(t *testing.T) {
	h := newCatalogHarness(t)
	h.round(1, "baseline", 200, nil)
	h.remove()
	h.round(2, "integration_removed", 413, nil)
	h.steps <- catalogStep{"status", 403, nil}
	if release, err := h.c.BeforeFlowWrite(t.Context()); err == nil || release != nil {
		t.Fatal("revocation opened gate")
	}
	h.restart()
	h.status(2)
	if release, err := h.c.BeforeFlowWrite(t.Context()); err == nil || release != nil || len(h.requests) != 0 {
		t.Fatal("stale size exception bypassed revocation")
	}
}

func TestCatalogRemoval413CancelOnly(t *testing.T) {
	h := newCatalogHarness(t)
	h.round(1, "baseline", 200, nil)
	h.remove()
	raw := h.round(2, "integration_removed", 413, nil)
	var original catalogFrame
	if json.Unmarshal(raw, &original) != nil {
		t.Fatal("bad fixture")
	}
	want := original.cancelBody(frameDigest(raw))
	h.restart()
	h.round(2, "", 0, nil)
	var writes atomic.Int32
	client := gateClient(t, h, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Error("unexpected engine call")
		}
		rec, err := readRecordFile(h.c.root)
		if err != nil || rec.Catalog.Flight != nil || rec.Catalog.Next != 3 || rec.Catalog.Stopped || rec.Catalog.Epoch != h.epoch {
			t.Error("configuration write before exact cancellation")
		}
		writes.Add(1)
		_ = json.NewEncoder(w).Encode(object{"flow_id": "f1", "type": "form", "step_id": "user", "data_schema": []any{}})
	})
	run := func(reply object, code string) {
		t.Helper()
		h.status(2)
		h.steps <- catalogStep{"cancel", 200, reply}
		_, err := flow.Run(t.Context(), client, "connect", object{"domain": "demo", "request_id": "resume", "data": object{}})
		var fault *config.Fault
		if !errors.As(err, &fault) || fault.Code != code {
			t.Fatal("unexpected configuration result", err)
		}
		select {
		case got := <-h.requests:
			if !bytes.Equal(got, want) {
				t.Fatal("did not cancel exact rejected slot")
			}
		default:
			t.Fatal("413 blocked cancelOnly")
		}
	}
	bad := jointObject(want)
	delete(bad, "kind")
	bad["state"], bad["frameSha256"] = "cancelled", frameDigest(nil)
	run(bad, "catalog_removal_pending")
	l := removalRecord(t, h.c).Catalog
	if !l.Stopped || l.Next != 2 || l.Flight == nil || !bytes.Equal(l.Flight.Raw, raw) || writes.Load() != 0 {
		t.Fatal("bad receipt changed quarantined operation")
	}
	h.round(2, "", 0, nil) // no background business or cancel retries
	run(nil, "flow_input_required")
	if writes.Load() != 2 || len(h.requests) != 0 || len(h.steps) != 0 {
		t.Fatal("create and submit did not both proceed")
	}
	h.p.replace(removalSnapshot("d1", "d3"))
	var next catalogFrame
	if json.Unmarshal(h.round(3, "integration_removed", 200, nil), &next) != nil || next.Seq != 3 || next.Operation == original.Operation ||
		len(next.Removed) != 1 || next.Removed[0].DeviceID != "d2" {
		t.Fatal("old operation replayed or sequence skipped")
	}
}

// Exercise the actual flow POST sites. Stall the old deletion on the server,
// then independently stall its cancellation before allowing the engine write.
func TestCatalogRemovalControlledReadd(t *testing.T) {
	for _, tc := range []struct{ stage, terminal string }{
		{"create", "committed"}, {"submit", "cancelled"}, {"create", "mismatch"},
	} {
		t.Run(tc.stage+"-"+tc.terminal, func(t *testing.T) {
			h := newCatalogHarness(t)
			h.round(1, "baseline", 200, nil)
			const path = "/api/config/config_entries/flow"
			var writes atomic.Int32
			var released atomic.Bool
			client := gateClient(t, h, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" && (tc.stage == "create" || r.URL.Path == path+"/f1") {
					writes.Add(1)
					rec, err := readRecordFile(h.c.root)
					if !released.Load() || err != nil || rec.Catalog.Flight != nil || rec.Catalog.Next != 3 {
						t.Error("engine wrote before durable terminal ACK")
					}
					if again, retry := h.c.catalogRound(t.Context()); again || retry {
						t.Error("retry during engine write")
					}
				}
				_ = json.NewEncoder(w).Encode(object{"flow_id": "f1", "type": "form", "step_id": "user", "data_schema": []any{}})
			})
			args := object{"domain": "demo", "request_id": "test"}
			if tc.stage == "submit" {
				out, _ := flow.Run(t.Context(), client, "connect", args)
				if obj(out)["flow_id"] != "f1" {
					t.Fatal("missing initial form")
				}
				args["flow_id"], args["data"] = "f1", object{}
			}
			h.remove()
			ctx, stop := context.WithTimeout(t.Context(), 12*time.Second)
			defer stop()
			request := func() []byte {
				t.Helper()
				select {
				case raw := <-h.requests:
					return raw
				case <-ctx.Done():
					t.Fatal("request timeout")
					return nil
				}
			}
			h.status(2)
			h.steps <- catalogStep{"integration_removed", 0, nil}
			idle := make(chan struct{})
			go func() { defer close(idle); h.c.catalogRound(ctx) }()
			raw := request()
			drop := jointObject(raw)
			ack := object{"version": 1, "bridgeId": "bridge", "epoch": h.epoch, "seq": 2, "operationId": drop["operationId"], "frameSha256": frameDigest(raw), "state": tc.terminal}
			if tc.terminal == "mismatch" {
				ack["state"], ack["operationId"] = "cancelled", uuid()
			}
			h.status(3) // cursor alone is never a terminal response
			h.steps <- catalogStep{"cancel", 200, ack}
			resume := make(chan struct{})
			h.pauseCancel <- resume
			done := make(chan error, 1)
			go func() { _, err := flow.Run(ctx, client, "connect", args); done <- err }()
			cancel := jointObject(request())
			if cancel["kind"] != "cancel" || cancel["frameSha256"] != frameDigest(raw) || writes.Load() != 0 {
				t.Fatal("write raced cancellation")
			}
			select {
			case <-idle:
			case <-ctx.Done():
				t.Fatal("old retry not interrupted")
			}
			h.c.catalogRound(ctx)
			if len(h.requests) != 0 || writes.Load() != 0 {
				t.Fatal("progress without terminal receipt")
			}
			released.Store(true)
			close(resume)
			err := <-done
			var fault *config.Fault
			if !errors.As(err, &fault) {
				t.Fatal("unexpected flow result", err)
			}
			if tc.terminal == "mismatch" {
				x := removalRecord(t, h.c).Catalog.Flight
				if fault.Code != "catalog_removal_pending" || writes.Load() != 0 || x == nil || !x.Cancel {
					t.Fatal("bad ACK opened gate")
				}
				h.restart()
				h.round(3, "cancel", 200, nil)
				return
			}
			if fault.Code != "flow_input_required" || writes.Load() != 1 {
				t.Fatal("engine not released after ACK", fault.Code)
			}
			h.round(3, "", 0, nil) // pre-write snapshot cannot authorize the remainder
			v := removalSnapshot("d1", "d3")
			h.p.replace(v)
			h.c.observeRegistry(v.Owners)
			kind := "snapshot"
			if tc.terminal == "cancelled" {
				kind = "integration_removed"
			}
			var next catalogFrame
			if json.Unmarshal(h.round(3, kind, 200, nil), &next) != nil || next.Seq != 3 || next.Operation == drop["operationId"] ||
				kind == "integration_removed" && (len(next.Removed) != 1 || next.Removed[0].DeviceID != "d2") {
				t.Fatal("incorrect residual operation")
			}
		})
	}
}

func TestCatalogRemovalQueuedAtFlowWrite(t *testing.T) {
	h := newCatalogHarness(t)
	h.round(1, "baseline", 200, nil)
	h.remove()
	release, err := h.c.BeforeFlowWrite(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h.c.catalogRound(t.Context())
	release()
	h.round(2, "", 0, nil)
	h.p.replace(removalSnapshot("d1", "d3"))
	var f catalogFrame
	if json.Unmarshal(h.round(2, "integration_removed", 200, nil), &f) != nil || len(f.Removed) != 1 || f.Removed[0].DeviceID != "d2" {
		t.Fatal("queued deletion escaped through flow")
	}
}
