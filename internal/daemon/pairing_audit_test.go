package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/control"
)

func TestRemotePairingLabelRejected(t *testing.T) {
	s, auth := entryFixture(t)
	args := map[string]any{"kind": "seenzus", "mode": "relay", "environment": "custom", "api_base": "https://relay.example.invalid/api", "custom_environment": "staging-lab"}
	r := entryReq(localOrigin, "/v1/connector/bind", args, false)
	r.RemoteAddr = "192.0.2.1:34567"
	r.Header.Set("Authorization", "Bearer "+auth.Admin)
	if w := entryResponse(s, r); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "local_only") {
		t.Fatalf("remote label override returned HTTP %d", w.Code)
	}
}

func TestPairingAuditSkipsOnlyReads(t *testing.T) {
	s, auth := entryFixture(t)
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sessionId": "fixture", "protocolVersion": 2, "environment": "custom", "pairingPageUrl": "http://" + r.Host + "/approve"})
	}))
	defer relay.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); s.connector.Run(ctx) }()
	defer func() { cancel(); <-done }()
	args := func(op string) map[string]any {
		return map[string]any{"kind": "seenzus", "mode": "relay", "operation": op}
	}
	web := func(a map[string]any) (any, error) {
		return s.clientCall(ctx, principal{"local-admin", access.Admin}, localOrigin, "web", "connector", "bind", a)
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		if _, err := web(args("inspect")); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	call := func(a map[string]any) map[string]any {
		t.Helper()
		v, err := web(a)
		if err != nil {
			t.Fatal(err)
		}
		return v.(map[string]any)
	}
	cli := func(op string) {
		t.Helper()
		r := entryReq(localOrigin, "/v1/connector/bind", args(op), false)
		r.Header.Set("Authorization", "Bearer "+auth.Admin)
		if w := entryResponse(s, r); w.Code != 200 {
			t.Fatalf("%s: %d", op, w.Code)
		}
	}
	a := args("start")
	a["environment"], a["api_base"], a["callback_scope"] = "custom", relay.URL+"/api", "local"
	a["expected_invitation_id"] = ""
	id := call(a)["invitation_id"]
	for range 3 {
		for _, op := range []string{"inspect", "poll", "open"} {
			if call(args(op))["invitation_id"] != id {
				t.Fatal("read changed invitation")
			}
			cli(op)
		}
	}
	if got := s.audit.list(); len(got) != 1 || got[0].Client != "web" || !got[0].OK {
		t.Fatal("expected only start", got)
	}
	cli("cancel")
	if got := s.audit.list(); len(got) != 2 || got[0].Client != "cli" || !got[0].OK {
		t.Fatal("cancel missing", got)
	}
	// A legacy open which created an invitation must still be audited.
	cmd, _ := control.Lookup("connector", "bind")
	if pairingRead(cmd, args("open"), map[string]any{"connection_code": "fixture"}) {
		t.Fatal("creating open treated as a read")
	}
}
