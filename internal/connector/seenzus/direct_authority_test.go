package seenzus

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
)

func TestOperatorReviewsMCPNomineeAndChecksIssuerAtCommit(t *testing.T) {
	for _, disposition := range []string{"approve", "reject", "rotate", "expire", "revoke"} {
		t.Run(disposition, func(t *testing.T) {
			c := testPairConnector(t)
			var live atomic.Bool
			live.Store(true)
			issuer := access.PairingAuthority{Owner: "mcp/owner", MCP: true, Commit: func(f func() error) error {
				if !live.Load() {
					return invalid()
				}
				return f()
			}}
			agent := access.WithPairingAuthority(t.Context(), issuer)
			ticket := lanTicket(t, c, agent)
			op := func(ctx context.Context, operation, id string) (object, error) {
				args := object{"mode": "lan", "operation": operation}
				if id != "" {
					args["approval_id"] = id
				}
				v, e := c.Do(ctx, "bind", args)
				return obj(v), e
			}
			operator := t.Context()
			open, e := op(operator, "open", "")
			if e != nil || open["operator_review"] != true || open["connection_code"] != nil {
				t.Fatal("open rotated or exposed the Agent ticket")
			}
			if n, e := submitClaim(t, ticket, "/api/pair/claim", testPayload(ticket["claim_token"])); e != nil || n != 202 {
				t.Fatal(n, e)
			}
			preview, e := op(operator, "inspect", "")
			id := str(preview["approval_id"])
			if e != nil || id == "" || preview["status"] != "approval_required" || preview["broker"] != "mqtt://127.0.0.1:1" || preview["bridge_id"] != "one" {
				t.Fatal("missing operator preview", preview)
			}
			agentView, e := op(agent, "poll", "")
			if e != nil || agentView["approval_id"] != nil || agentView["broker"] != nil {
				t.Fatal("proposal details escaped operator view")
			}
			for _, bad := range []struct {
				ctx context.Context
				id  string
			}{{agent, id}, {operator, ""}, {operator, "stale"}} {
				if _, e = op(bad.ctx, "approve", bad.id); e == nil {
					t.Fatal("unexpected approval")
				}
			}
			switch disposition {
			case "revoke":
				live.Store(false)
			case "expire":
				c.life.Lock()
				c.pairing.expires = time.Now().Add(-time.Second)
				c.life.Unlock()
			case "rotate":
				lanTicket(t, c, agent)
			}
			verb := "approve"
			if disposition == "reject" {
				verb = "reject"
			}
			_, e = op(operator, verb, id)
			if (e == nil) != (disposition == "approve" || disposition == "reject") {
				t.Fatal("wrong review result", e)
			}
			b, e := c.load()
			if e != nil || (b.Broker != "") != (disposition == "approve") {
				t.Fatal("approval persisted the wrong state")
			}
		})
	}
}

func TestSlowRelayLeavesCancelAndStatusResponsive(t *testing.T) {
	c := testPairConnector(t)
	entered, finished := make(chan struct{}), make(chan struct{})
	stop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			_ = json.NewEncoder(w).Encode(object{"sessionId": "slow", "pairingPageUrl": "http://" + r.Host + "/approve"})
			return
		}
		close(entered)
		select {
		case <-r.Context().Done():
		case <-stop:
		}
		close(finished)
	}))
	defer server.Close()
	defer close(stop)
	_, e := c.Do(t.Context(), "bind", object{"mode": "relay", "api_base": server.URL + "/api", "callback_scope": "local"})
	if e != nil {
		t.Fatal(e)
	}
	select {
	case <-entered:
	case <-time.After(8 * time.Second):
		t.Fatal("poll did not start")
	}
	done := make(chan error, 1)
	go func() {
		if _, e := c.Do(t.Context(), "status", nil); e != nil {
			done <- e
			return
		}
		_, e := c.Do(t.Context(), "bind", object{"mode": "relay", "operation": "cancel"})
		done <- e
	}()
	select {
	case e := <-done:
		if e != nil {
			t.Fatal(e)
		}
	case <-time.After(time.Second):
		t.Fatal("network poll holds connector lock")
	}
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("cancellation did not interrupt relay")
	}
}

func TestRelayCommitRechecksIssuerAndQRCapacity(t *testing.T) {
	base := "https://example.invalid"
	if !validCloudLink(base, base+"/"+strings.Repeat("x", 2953-len(base)-1), "") || validCloudLink(base, base+"/"+strings.Repeat("x", 2953-len(base)), "") {
		t.Fatal("relay URL exceeds QR byte-mode capacity")
	}
	c := testPairConnector(t)
	p := &directPair{mode: "relay", expires: time.Now().Add(time.Minute), issuer: access.PairingAuthority{MCP: true, Commit: func(func() error) error { return invalid() }}}
	c.life.Lock()
	defer c.life.Unlock()
	c.pairing = p
	next, _ := binding(object{"broker": "mqtt://127.0.0.1:1", "bridge_id": "fixture"})
	if _, err := c.finishDirect(p, next); err == nil || c.pairing != nil {
		t.Fatal("revoked relay result retained")
	}
	b, e := c.load()
	if e != nil || b.Broker != "" {
		t.Fatal("revoked relay persisted")
	}
}
