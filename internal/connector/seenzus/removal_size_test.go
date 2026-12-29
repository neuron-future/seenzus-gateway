package seenzus

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

// Count real JSON bytes with mixed UTF-8 and escaped IDs. The frame envelope
// and every member except the last have a known width for a given fixture.
func sizedCatalog(t *testing.T, f catalogFrame, size int) pool.Snapshot {
	t.Helper()
	const prefix = "灯&"
	member := catalogMember{prefix, uuid()}
	one, _ := json.Marshal(member)
	envelope, _ := json.Marshal(f)
	if !bytes.Contains(one, []byte(`灯\u0026`)) {
		t.Fatal("expected UTF-8 and Go HTML escaping")
	}
	remaining := size - len(envelope)
	var ids []string
	for remaining > 0 {
		id := prefix + strconv.Itoa(len(ids))
		width := len(one) + len(id) - len(prefix)
		if len(ids) > 0 {
			width++
		}
		padding := remaining - width
		if padding > 256 {
			padding = 96
		}
		ids = append(ids, id+strings.Repeat("x", padding))
		remaining -= width + padding
	}
	return removalSnapshot(ids...)
}

func TestCatalogRemovalBodyLimit(t *testing.T) {
	h := newCatalogHarness(t)
	f := catalogFrame{1, h.b.BridgeID, h.epoch, 1, uuid(), "baseline", []catalogMember{}, []catalogMember{}}
	h.p.replace(sizedCatalog(t, f, 150<<10))
	if raw := h.round(1, "baseline", 200, nil); len(raw) != 150<<10 {
		t.Fatalf("medium frame length %d", len(raw))
	}
	rec := bindingRecord{Binding: h.b, Catalog: newCatalogLedger(h.b, h.epoch)}
	if !rec.planFrame(sizedCatalog(t, f, 4194304), uuid) || len(rec.Catalog.Flight.Raw) != 4194304 {
		t.Fatal("exactly 4 MiB refused")
	}
	raw := rec.Catalog.Flight.Raw
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("Content-Encoding") != "" || !bytes.Equal(data, raw) {
			t.Error("wire body differs from compact JSON")
		}
		_, _ = w.Write([]byte("{}"))
	}))
	defer server.Close()
	old := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	defer func() { http.DefaultTransport = old }()
	cred := removalCredential{server.URL + "/api/seenzus", h.b.BridgeID, fixtureProof()}
	if code, _ := catalogPost(t.Context(), cred, raw); code != 200 {
		t.Fatal("boundary not transmitted", code)
	}
	if code, _ := catalogPost(t.Context(), cred, append(raw, ' ')); code != 413 {
		t.Fatal("oversized recovered frame transmitted")
	}
}

func TestCatalogRemovalOverLimitRetainsEvidence(t *testing.T) {
	h := newCatalogHarness(t)
	h.round(1, "baseline", 200, nil)
	h.remove()
	rec := removalRecord(t, h.c)
	f := catalogFrame{1, h.b.BridgeID, h.epoch, 2, uuid(), "integration_removed", []catalogMember{}, []catalogMember{
		{"d1", rec.Catalog.Instances["d1"]}, {"d2", rec.Catalog.Instances["d2"]},
	}}
	s := sizedCatalog(t, f, 4194305)
	for _, d := range s.Devices {
		f.Members = append(f.Members, catalogMember{d.ID, uuid()})
	}
	if raw, _ := json.Marshal(f); len(raw) != 4194305 {
		t.Fatal("wrong boundary fixture", len(raw))
	}
	h.p.replace(s)
	h.round(2, "", 0, nil)
	h.restart()
	rec = removalRecord(t, h.c)
	status := h.c.status(h.b)
	if rec.Catalog.Next != 2 || rec.Catalog.Flight != nil || len(rec.Catalog.Instances) != 3 || len(rec.Removals) != 1 ||
		len(rec.Removals[0].DeviceIDs) != 2 || len(h.requests) != 0 || status["catalog_removal_reason"] != catalogTooLarge ||
		status["catalog_removal_limit_bytes"] != 4194304 || status["catalog_removal_enabled"] != false {
		t.Fatal("oversized operation consumed a slot, lost evidence or failed to warn")
	}
	h.p.replace(removalSnapshot("d3"))
	if wireNumber(jointObject(h.round(2, "integration_removed", 200, nil))["seq"]) != 2 || h.c.status(h.b)["catalog_removal_reason"] != nil {
		t.Fatal("smaller snapshot did not recover on the original sequence")
	}
}
