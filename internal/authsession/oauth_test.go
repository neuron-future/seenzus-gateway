package authsession

import (
	"context"
	"html"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/adapter/xiaomi"
	"github.com/neuron-future/seenzus-gateway/internal/availability/availabilitytest"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestXiaomiOrdinaryOAuth(t *testing.T) {
	const auth = "https://example.invalid/authorize?redirect_uri=https%3A%2F%2Fexample.invalid%2Freturn&state=synthetic-provider-state"
	if xiaomi.ProgressURL("<a href=\""+html.EscapeString(auth)+"\">") != auth || xiaomi.FixedRedirect(auth) {
		t.Fatal("ordinary provider link misclassified")
	}
	root := t.TempDir()
	availabilitytest.Enable(t, root)
	n := 0
	m := New(root, 8123, guarded(t, func(ctx context.Context, g, a string, in object) (any, error) {
		switch g + "/" + a {
		case "device/list":
			return []object{}, nil
		case "integration/search":
			return []object{}, nil
		case "integration/connect":
			n++
			if n == 1 {
				if e := config.WritePrivate(root, "flow-auth-flow1.json", object{"url": auth}); e != nil {
					t.Fatal(e)
				}
				return object{"type": "external", "flow_id": "flow1"}, config.NewError(3, "flow_input_required", "complete sign-in")
			}
			return object{"entry_id": "bound", "state": "loaded"}, nil
		}
		t.Fatal("unexpected callback")
		return nil, nil
	}))
	defer m.Close()
	p := start(t, m, Request{Kind: "integration", Domain: "xiaomi_home"})
	v := submit(t, m, p.SessionID, 1, "start", nil)
	if v.Stage != "oauth" || v.AuthorizationURL != auth {
		t.Fatal("ordinary OAuth stopped before browser")
	}
	if m.sessions[p.SessionID].window != nil {
		t.Fatal("unexpected callback authority for ordinary OAuth")
	}
	poll, _ := m.Status("owner", p.SessionID)
	assertHidden(t, poll, "synthetic-provider-state", "example.invalid")
	if done := submit(t, m, p.SessionID, v.Revision, "refresh", nil); done.State != "completed" {
		t.Fatal("ordinary OAuth did not complete")
	}
	if xiaomi.ProgressURL("<a href=\"javascript:alert(1)\">") != "" || xiaomi.FixedRedirect(strings.Replace(auth, "example.invalid", "homeassistant.local", 1)) {
		t.Fatal("unsafe link or unrelated redirect classified as local")
	}
}
