package daemon

import (
	"net/http"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestDiscoveryWebOwnerAndIndependentDevices(t *testing.T) {
	s, auth := deviceFixture(t, &deviceEngine{states: map[string]string{"switch.lamp": "off"}})
	cmd := map[string]any{"group": "connector", "action": "bind", "args": map[string]any{
		"kind": "seenzus", "mode": "lan", "operation": "discover", "environment": "cn", "expected_invitation_id": "",
	}}
	// Deliberately do not start the connector worker or any LAN listener.
	// Only an approved request should reach its not_running check.
	host := webReader(t, s, auth.Admin)
	reader := webReader(t, s, auth.Read)
	if w := entryResponse(s, reader("command", cmd)); w.Code != 403 {
		t.Fatal("read-only opened invitation", w.Code)
	}
	if w := entryResponse(s, host("command", cmd)); !strings.Contains(w.Body.String(), "not_running") {
		t.Fatal("trusted installer failed", w.Code)
	}
	code, err := config.IssueOwnerCode(s.root)
	if err != nil {
		t.Fatal(err)
	}
	if w := entryResponse(s, host("command", cmd)); w.Code != 403 {
		t.Fatal("bypassed setup", w.Code)
	}
	s.lanOrigin = siteA
	w := lanRequest(s, "owner-setup", ownerInput{Username: "owner", Password: "isolated test passphrase", Code: code}, nil)
	proof := entryData(t, w)["proof"]
	cookie := w.Result().Cookies()[0]
	use := func(r *http.Request) { r.AddCookie(cookie); r.Header.Set("X-seenzus-gateway-Session-Proof", proof) }
	host = webReader(t, s, auth.Admin)
	if w := entryResponse(s, host("command", cmd)); w.Code != 403 {
		t.Fatal("host token bypassed local owner", w.Code)
	}
	if w := lanRequest(s, "command", cmd, use); !strings.Contains(w.Body.String(), "not_running") {
		t.Fatal("owner failed", w.Code)
	}
	for _, args := range []map[string]any{
		{"kind": "seenzus", "mode": "lan", "operation": "cancel", "invitation_id": "active"},
		{"kind": "seenzus", "mode": "lan", "operation": "start", "expected_invitation_id": "active"},
		{"kind": "seenzus", "mode": "relay", "operation": "start", "expected_invitation_id": "active"},
	} {
		change := map[string]any{"group": "connector", "action": "bind", "args": args}
		w := lanRequest(s, "command", change, func(r *http.Request) {
			use(r)
			r.Header.Set("X-seenzus-gateway-Read-Only", "1")
		})
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "read_only") {
			t.Fatal("read-only session reached invitation management", w.Code)
		}
	}
	checkDevice := func() {
		t.Helper()
		view, _ := s.pool.View()
		if len(view.Devices) != 1 || view.Devices[0].ID != "lamp" || len(view.Devices[0].Entities) != 1 || view.Devices[0].Entities[0].ID != "switch.lamp" {
			t.Fatal("expected exactly the original device and entity")
		}
	}
	checkDevice()
	// Exercise the same durable store used by LAN finishDirect with the
	// synthetic registry still online. No MQTT worker is running here.
	if _, err := s.connector.Do(t.Context(), "bind", map[string]any{"manual": true, "broker": "mqtt://127.0.0.1:1", "bridge_id": "existing-bridge", "topic_root": "fixture"}); err != nil {
		t.Fatal(err)
	}
	if w := lanRequest(s, "command", cmd, use); !strings.Contains(w.Body.String(), "already_bound") || strings.Contains(w.Body.String(), "existing-bridge") {
		t.Fatal("bound gateway disclosure", w.Code)
	}
	checkDevice()
	call := map[string]any{"group": "device", "action": "call", "args": map[string]any{"id": "lamp", "service": "switch.turn_on"}}
	if w := lanRequest(s, "command", call, use); w.Code != 200 || !strings.Contains(w.Body.String(), `"on"`) {
		t.Fatal("missing device readback", w.Code)
	}
	if _, err := s.connector.Do(t.Context(), "unbind", map[string]any{"force": true, "yes": true}); err != nil {
		t.Fatal(err)
	}
	checkDevice()
	if w := lanRequest(s, "me", map[string]any{}, use); w.Code != 200 {
		t.Fatal("lost local management")
	}
}
