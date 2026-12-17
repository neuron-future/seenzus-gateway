package daemon

import (
	"context"
	"errors"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/catalog"
)

type discoveryFixture struct {
	t         *testing.T
	response  any
	available bool
	ws, rest  int
}

func (f *discoveryFixture) WS(ctx context.Context, cmd string, fields map[string]any) (any, error) {
	f.ws++
	if _, ok := ctx.Deadline(); !ok || cmd != "seenzus_loader/discover" || len(fields) != 1 || fields["domain"] != "fixture_light" {
		f.t.Fatal("unexpected discovery request")
	}
	if f.response == nil {
		return nil, errors.New("old engine")
	}
	return f.response, nil
}

func (f *discoveryFixture) REST(_ context.Context, method, path string, body any) (any, error) {
	f.rest++
	if method != "GET" || path != "/api/config/config_entries/flow_handlers" || body != nil {
		f.t.Fatal("must never start a test flow during installation")
	}
	if f.available {
		return []any{"other", "fixture_light"}, nil
	}
	return []any{"other"}, nil
}

func TestDiscoverOrRestart(t *testing.T) {
	ready := map[string]any{"domain": "fixture_light", "ready": true}
	for _, tc := range []struct {
		name                                               string
		response                                           any
		missing, retry, noFlow, restartFails, stillMissing bool
		wantWS, wantREST, wantRestart                      int
	}{
		{name: "new", response: ready, wantWS: 1, wantREST: 1},
		{name: "old engine", wantWS: 1, wantREST: 1, wantRestart: 1},
		{name: "already loaded", response: map[string]any{"domain": "fixture_light", "ready": false}, wantWS: 1, wantREST: 1, wantRestart: 1},
		{name: "wrong domain", response: map[string]any{"domain": "other", "ready": true}, wantWS: 1, wantREST: 1, wantRestart: 1},
		{name: "not discovered", response: ready, missing: true, wantWS: 1, wantREST: 2, wantRestart: 1},
		{name: "pending", retry: true, wantREST: 1, wantRestart: 1},
		{name: "no config flow", noFlow: true, wantRestart: 1},
		{name: "restart failed", restartFails: true, wantWS: 1, wantRestart: 1},
		{name: "still unavailable", stillMissing: true, wantWS: 1, wantREST: 1, wantRestart: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &discoveryFixture{t: t, response: tc.response, available: !tc.missing}
			a := catalog.Activation{Domain: "fixture_light", ConfigFlow: !tc.noFlow, FirstInstall: !tc.retry}
			restarts := 0
			err := activatePublished(t.Context(), a, f, func(ctx context.Context) error {
				restarts++
				if tc.restartFails {
					return errors.New("restart failed")
				}
				f.available = !tc.stillMissing
				return nil
			})
			if (err != nil) != (tc.restartFails || tc.stillMissing) || f.ws != tc.wantWS || f.rest != tc.wantREST || restarts != tc.wantRestart {
				t.Fatalf("WS %d REST %d restart %d: %v", f.ws, f.rest, restarts, err)
			}
		})
	}
}

func TestVerifyBeforeDiscoveryAndRestart(t *testing.T) {
	for _, tc := range []struct {
		name       string
		first      bool
		failAt, ws int
	}{
		{"changed while waiting for lock", true, 1, 0},
		{"changed during probe", true, 2, 1},
		{"changed before pending restart", false, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &discoveryFixture{t: t}
			changed := errors.New("changed")
			checks := 0
			a := catalog.Activation{Domain: "fixture_light", FirstInstall: tc.first, ConfigFlow: true, Verify: func(context.Context) error {
				checks++
				if checks == tc.failAt {
					return changed
				}
				return nil
			}}
			err := activatePublished(t.Context(), a, f, func(context.Context) error { t.Fatal("restart after failed verification"); return nil })
			if !errors.Is(err, changed) || checks != tc.failAt || f.ws != tc.ws {
				t.Fatal("wrong verification boundary", err, checks, f.ws)
			}
		})
	}
}
