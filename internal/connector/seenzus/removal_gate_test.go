package seenzus

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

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
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			}))
			defer srv.Close()
			if err := config.WritePrivate(h.c.root, "engine.json", object{"token": "fixture"}); err != nil {
				t.Fatal(err)
			}
			client := engine.New(h.c.root, "", srv.Listener.Addr().(*net.TCPAddr).Port, 0)
			client.BeforeFlowWrite = h.c.BeforeFlowWrite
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
