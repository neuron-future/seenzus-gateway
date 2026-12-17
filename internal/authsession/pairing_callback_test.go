package authsession

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestPairingCallbackSingleUseAcrossAdministrators(t *testing.T) {
	root := t.TempDir()
	state, err := config.Random()
	if err != nil {
		t.Fatal(err)
	}
	var exchanges atomic.Int32
	m := New(root, 8123, guarded(t, func(_ context.Context, g, a string, data object) (any, error) {
		if g != "connector" || a != "bind" {
			t.Fatal("unexpected operation")
		}
		id := stringAt(data, "request_id")
		if data["redirect_uri"] == base+"/auth/"+id {
			err := config.WritePrivate(root, "seenzus-pairing-"+id+".json", object{"State": state, "AuthorizationURL": "https://example.invalid/authorize"})
			if err != nil {
				t.Fatal(err)
			}
			return nil, config.NewError(3, "authorization_required", "browser step")
		}
		if data["state"] != state {
			t.Fatal("unverified state reached the connector")
		}
		exchanges.Add(1)
		if data["code"] == "rejected-code" {
			return nil, errors.New("provider rejected the code")
		}
		return object{"bound": true, "password": "private-value"}, nil
	}))
	defer m.Close()
	callback := func(origin, id, code, returnedState string) (View, error) {
		return m.PairingCallback(context.Background(), origin, id, code, returnedState)
	}
	p := start(t, m, Request{Kind: "connector"})
	if _, e := callback(base, p.SessionID, "valid-code", state); e == nil {
		t.Fatal("non-pairing step accepted")
	}
	v := submit(t, m, p.SessionID, 1, "pair", object{"api_base": "http://127.0.0.1"})
	if v.Stage != "pairing" {
		t.Fatal("desktop did not start pairing")
	}
	if _, e := m.View("phone", p.SessionID); e == nil {
		t.Fatal("phone inherited the desktop claim")
	}
	if _, e := m.Submit(context.Background(), "phone", p.SessionID, Input{Action: "refresh", Revision: v.Revision}); e == nil {
		t.Fatal("phone accepted as interactive owner")
	}
	if _, e := callback("http://localhost:27123", p.SessionID, "valid-code", state); e == nil {
		t.Fatal("wrong origin accepted")
	}
	wrong := strings.Repeat("Z", 64)
	if _, e := callback(base, p.SessionID, "valid-code", wrong); e == nil {
		t.Fatal("wrong state accepted")
	}
	untouched, e := m.View("browser", p.SessionID)
	if e != nil || untouched.Revision != v.Revision || untouched.Stage != "pairing" || exchanges.Load() != 0 {
		t.Fatal("invalid callback consumed or changed the pairing")
	}
	var group sync.WaitGroup
	successes := atomic.Int32{}
	for i := 0; i < 8; i++ {
		group.Go(func() {
			reply, e := callback(base, p.SessionID, "valid-code", state)
			if e == nil {
				successes.Add(1)
				if reply.State != "completed" || reply.AuthorizationURL != "" || reply.License != nil {
					t.Error("non-terminal details escaped callback")
				}
			}
		})
	}
	group.Wait()
	if successes.Load() != 1 || exchanges.Load() != 1 {
		t.Fatal("callback was not single-use")
	}
	if _, e := m.View("phone", p.SessionID); e == nil {
		t.Fatal("callback transferred the desktop claim")
	}
	desktop, e := m.View("browser", p.SessionID)
	if e != nil || desktop.State != "completed" {
		t.Fatal("desktop could not observe completion")
	}
	public, e := m.Status("owner", p.SessionID)
	if e != nil || public.State != "completed" || public.FirstConnection {
		t.Fatal("agent did not observe completion")
	}
	assertHidden(t, public, state, "valid-code", "private-value", "example.invalid")
	if _, e := os.Stat(filepath.Join(root, "private", "seenzus-pairing-"+p.SessionID+".json")); !os.IsNotExist(e) {
		t.Fatal("completed callback left pairing material")
	}
	failed := start(t, m, Request{Kind: "connector"})
	submit(t, m, failed.SessionID, 1, "pair", object{"api_base": "http://127.0.0.1"})
	if _, e := callback(base, failed.SessionID, "rejected-code", state); e == nil {
		t.Fatal("upstream failure accepted")
	}
	if _, e := callback(base, failed.SessionID, "valid-code", state); e == nil {
		t.Fatal("consumed callback could be reused")
	}
	p, e = m.Status("owner", failed.SessionID)
	if e != nil || p.State != "failed" || exchanges.Load() != 2 {
		t.Fatal("failed exchange did not close its attempt")
	}
}
