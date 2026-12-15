package seenzus

import (
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestBrowserStartPreservesNewerLANInvitation(t *testing.T) {
	c := testPairConnector(t)
	web := access.WithPairingAuthority(t.Context(), access.PairingAuthority{Owner: "local-admin", Browser: true})
	inspect := func() object {
		t.Helper()
		v, err := c.Do(web, "bind", object{"mode": "relay", "operation": "inspect"})
		if err != nil {
			t.Fatal(err)
		}
		return obj(v)
	}
	if inspect()["status"] != "idle" {
		t.Fatal("expected idle")
	}
	for round := range 2 {
		expected := ""
		if round > 0 {
			expected = str(inspect()["invitation_id"])
			if expected == "" {
				t.Fatal("missing previous invitation")
			}
		}
		// A CLI start without a selector wins the gap between browser requests.
		lan := lanTicket(t, c, t.Context())
		id := str(inspect()["invitation_id"])
		if id == "" || id == expected {
			t.Fatal("CLI did not rotate")
		}
		_, err := c.Do(web, "bind", object{"mode": "relay", "operation": "start", "expected_invitation_id": expected, "environment": "custom"})
		if f, ok := err.(*config.Fault); !ok || f.Exit != 3 || f.Code != "pairing_changed" {
			t.Fatalf("expected pairing_changed, got %v", err)
		}
		if v := inspect(); v["invitation_id"] != id || v["mode"] != "lan" || v["address"] != lan["address"] {
			t.Fatal("CLI invitation lost")
		}
		// Exercise the same pinned listener without consuming the invitation.
		if status, err := submitClaim(t, lan, "/api/pair/claim", testPayload("wrong")); err != nil || status != 403 {
			t.Fatalf("listener lost: %d %v", status, err)
		}
	}
}

func TestOnlyOneConcurrentStartMatchesInvitation(t *testing.T) {
	c := testPairConnector(t)
	web := access.WithPairingAuthority(t.Context(), access.PairingAuthority{Owner: "local-admin", Browser: true})
	start := func(expected any) error {
		_, err := c.Do(web, "bind", object{"mode": "lan", "operation": "start", "expected_invitation_id": expected})
		return err
	}
	for _, bad := range []any{nil, false, 42, " "} {
		if f, ok := start(bad).(*config.Fault); !ok || f.Code != "invalid_binding" {
			t.Fatal("invalid selector accepted")
		}
	}
	if f, ok := start(uuid()).(*config.Fault); !ok || f.Code != "pairing_changed" {
		t.Fatal("accepted missing invitation")
	}
	expected := ""
	for range 2 {
		ready := make(chan struct{})
		done := make(chan error, 2)
		for range 2 {
			go func(id string) { <-ready; done <- start(id) }(expected)
		}
		close(ready)
		success, conflict := 0, 0
		for range 2 {
			err := <-done
			if err == nil {
				success++
			} else if f, ok := err.(*config.Fault); ok && f.Code == "pairing_changed" {
				conflict++
			}
		}
		if success != 1 || conflict != 1 {
			t.Fatalf("success=%d conflict=%d", success, conflict)
		}
		v, err := c.Do(web, "bind", object{"mode": "lan", "operation": "inspect"})
		if err != nil || str(obj(v)["invitation_id"]) == "" || obj(v)["invitation_id"] == expected {
			t.Fatal("missing new invitation")
		}
		expected = str(obj(v)["invitation_id"])
	}
}
