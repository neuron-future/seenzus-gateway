package seenzus

import (
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/access"
)

func TestBrowserCancelsOnlyDisplayedInvitation(t *testing.T) {
	c := testPairConnector(t)
	ctx := access.WithPairingAuthority(t.Context(), access.PairingAuthority{Owner: "local-admin", Browser: true})
	run := func(mode, op, id string) (object, error) {
		args := object{"mode": mode, "operation": op}
		if id != "" {
			args["invitation_id"] = id
		}
		v, e := c.Do(ctx, "bind", args)
		return obj(v), e
	}
	first, e := run("lan", "start", "")
	if e != nil {
		t.Fatal(e)
	}
	id := str(first["invitation_id"])
	current, e := c.Do(t.Context(), "bind", object{"mode": "lan"})
	if e != nil {
		t.Fatal(e)
	}
	next := str(obj(current)["invitation_id"])
	if id == "" || id == next {
		t.Fatal("invitation ID not rotated")
	}
	for _, tc := range [][2]string{{"lan", id}, {"relay", next}, {"lan", ""}} {
		if _, e := run(tc[0], "cancel", tc[1]); e == nil {
			t.Fatal("stale or missing invitation selector accepted")
		}
	}
	if view, e := run("lan", "poll", ""); e != nil || view["invitation_id"] != next || view["status"] != "waiting" {
		t.Fatal("current invitation lost")
	}
	if view, e := run("lan", "cancel", next); e != nil || view["status"] != "idle" {
		t.Fatal("matching invitation not cancelled")
	}
}
