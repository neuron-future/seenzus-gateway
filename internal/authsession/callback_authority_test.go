package authsession

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/adapter/xiaomi"
	"github.com/neuron-future/seenzus-gateway/internal/availability/availabilitytest"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Exercise session-to-window wiring using the actual revocable token store.
// Only a local synthetic callback and isolated HTTP handler are created.
func TestAlreadyOpenedWindowChecksRevokedIssuerAtDelivery(t *testing.T) {
	root := t.TempDir()
	availabilitytest.Enable(t, root)
	store := access.New(root)
	agent, _, e := store.Issue("pair fixture", access.Admin, nil)
	if e != nil {
		t.Fatal(e)
	}
	var received atomic.Int32
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received.Add(1); w.WriteHeader(204) }))
	defer core.Close()
	redirect := "http://homeassistant.local:8123/api/webhook/local"
	uri := "https://account.xiaomi.com/oauth2/authorize?" + url.Values{"redirect_uri": {redirect}, "state": {"demo-revocation-state"}, "response_type": {"code"}}.Encode()
	m := New(root, core.Listener.Addr().(*net.TCPAddr).Port, func(ctx context.Context, g, a string, data object) (any, error) {
		if g == "device" || a == "search" {
			return []object{}, nil
		}
		if err := config.WritePrivate(root, "flow-auth-owned.json", object{"url": uri}); err != nil {
			t.Fatal(err)
		}
		return object{"type": "external", "flow_id": "owned"}, nil
	})
	defer m.Close()
	var relay *httptest.Server
	m.startRelay = func(w *xiaomi.Window) { relay = httptest.NewServer(w); t.Cleanup(relay.Close) }
	ctx := access.WithPairingAuthority(t.Context(), access.PairingAuthority{Owner: agent.ID, MCP: true, Commit: func(effect func() error) error { return store.WhileAdmin(agent.ID, effect) }})
	v, e := m.Create(ctx, agent.ID, base, Request{Kind: "integration", Domain: "xiaomi_home", Agent: true, Language: "zh-Hans"})
	if e != nil {
		t.Fatal(e)
	}
	page, e := m.View("browser", v.SessionID)
	if e != nil {
		t.Fatal(e)
	}
	page = submit(t, m, v.SessionID, page.Revision, "login", object{"cloud_server": "cn"})
	if page.Stage != "xiaomi" || relay == nil {
		t.Fatal("missing window")
	}
	if e = store.Revoke(agent.ID); e != nil {
		t.Fatal(e)
	}
	req, _ := http.NewRequest("GET", relay.URL+"/api/webhook/local?state=demo-revocation-state&code=fixture", nil)
	req.Host = "homeassistant.local:8123"
	res, e := relay.Client().Do(req)
	if e != nil {
		t.Fatal(e)
	}
	res.Body.Close()
	if res.StatusCode == 200 || received.Load() != 0 {
		t.Fatal("revoked issuer reached engine")
	}
}
