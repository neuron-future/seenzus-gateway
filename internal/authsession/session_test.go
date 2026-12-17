package authsession

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/control"
)

const base = "http://127.0.0.1:27123"

func TestEngineSelectSchemas(t *testing.T) {
	// Shapes returned by the release engine's probatio serializer for
	// cv.multi_select and probatio.In([4,5]).
	fs := fields([]object{
		{"name": "homes", "type": "multi_select", "options": object{"one": "First", "two": "Second"}},
		{"name": "protocol", "type": "select", "options": []any{[]any{float64(4), float64(4)}, []any{float64(5), float64(5)}}, "default": float64(5)},
	})
	if len(fs) != 2 || !fs[0].Multiple || fs[0].Options[0].Label != "First" || fs[1].Default != "5" {
		t.Fatal("engine option schema lost")
	}
	values := object{"homes": []any{"one", "two"}, "protocol": "5"}
	if !allowedFields(fs, values) || values["protocol"] != float64(5) {
		t.Fatal("option value types lost")
	}
	if allowedFields(fs, object{"homes": "one"}) || allowedFields(fs, object{"homes": []any{"foreign"}}) {
		t.Fatal("unoffered choice accepted")
	}
}

func guarded(t *testing.T, fn Call) Call {
	return func(ctx context.Context, g, a string, data map[string]any) (any, error) {
		t.Helper()
		cmd, ok := control.Lookup(g, a)
		if !ok || cmd.Validate(data) != nil {
			t.Fatalf("invalid public contract %s/%s", g, a)
		}
		return fn(ctx, g, a, data)
	}
}
func start(t *testing.T, m *Manager, request Request) Public {
	t.Helper()
	ctx := access.WithPairingAuthority(t.Context(), access.PairingAuthority{Owner: "fixture-operator", Commit: func(f func() error) error { return f() }})
	v, e := m.Create(ctx, "owner", base, request)
	if e != nil || v.Status != "action_required" {
		t.Fatalf("start: %v", e)
	}
	return v
}
func submit(t *testing.T, m *Manager, id string, rev int, action string, data object) View {
	t.Helper()
	v, e := m.Submit(context.Background(), "browser", id, Input{Action: action, Revision: rev, Data: data})
	if e != nil {
		t.Fatalf("submit %s: %v", action, e)
	}
	return v
}
func assertHidden(t *testing.T, x any, markers ...string) {
	t.Helper()
	b, e := json.Marshal(x)
	if e != nil {
		t.Fatal(e)
	}
	for _, m := range markers {
		if strings.Contains(string(b), m) {
			t.Fatal("private field reached response")
		}
	}
}
func TestSessionOwnershipRevisionsAndSecrets(t *testing.T) {
	root := t.TempDir()
	secret := strings.Repeat("test", 7)
	calls := 0
	fn := guarded(t, func(ctx context.Context, g, a string, in object) (any, error) {
		switch g + "/" + a {
		case "device/list":
			if in["integration"] == "created" {
				return []object{{"id": "new"}}, nil
			}
			return []object{}, nil
		case "integration/search":
			return []object{{"domain": "mqtt", "source": "builtin"}}, nil
		case "integration/connect":
			calls++
			switch calls {
			case 1:
				if in["request_id"] == nil {
					t.Fatal("missing per-session flow key")
				}
				schema := []object{{"name": "password", "type": "string", "default": secret}, {"name": "options", "type": "section", "schema": []object{{"name": "flag", "type": "boolean", "default": true}}}}
				if e := config.WritePrivate(root, "flow-form-flow1.json", object{"fields": schema}); e != nil {
					t.Fatal(e)
				}
				return object{"type": "form", "flow_id": "flow1", "step_id": "details", "schema_file": "path-ignored"}, config.NewError(3, "flow_input_required", secret)
			case 2:
				if in["flow_id"] != "flow1" || in["step"] != "details" || mapAt(in["data"])["password"] != secret {
					t.Fatal("flow ownership/step/credential not preserved")
				}
				if e := config.WritePrivate(root, "flow-auth-flow1.json", object{"url": "https://example.invalid/authorize?state=" + secret}); e != nil {
					t.Fatal(e)
				}
				return object{"type": "external", "flow_id": "flow1"}, config.NewError(3, "flow_input_required", secret)
			case 3:
				return object{"entry_id": "created", "state": "loaded", "title": secret, "token": secret}, nil
			}
		}
		t.Fatalf("unexpected call %s/%s", g, a)
		return nil, nil
	})
	m := New(root, 10, fn)
	defer m.Close()
	session := start(t, m, Request{Kind: "integration", Domain: "mqtt"})
	if _, e := m.Status("foreign", session.SessionID); e == nil {
		t.Fatal("poll crossed creator")
	}
	if _, e := m.View("browser", session.SessionID); e != nil {
		t.Fatal(e)
	}
	if _, e := m.View("foreign", session.SessionID); e == nil {
		t.Fatal("view crossed browser")
	}
	v := submit(t, m, session.SessionID, 1, "start", nil)
	if v.Stage != "form" || len(v.Fields) != 2 || v.Fields[0].Type != "password" || len(v.Fields[1].Fields) != 1 {
		t.Fatal("invalid human form")
	}
	assertHidden(t, v, secret)
	if _, e := m.Submit(context.Background(), "browser", session.SessionID, Input{"submit", 1, object{"password": secret}}); e == nil {
		t.Fatal("stale revision accepted")
	}
	if _, e := m.Submit(context.Background(), "browser", session.SessionID, Input{"submit", v.Revision, object{"flow_id": "foreign"}}); e == nil {
		t.Fatal("unadvertised field accepted")
	}
	v = submit(t, m, session.SessionID, v.Revision, "submit", object{"password": secret})
	if v.Stage != "oauth" || v.AuthorizationURL == "" {
		t.Fatal("missing browser-only external step")
	}
	pub, _ := m.Status("owner", session.SessionID)
	assertHidden(t, pub, secret, "example.invalid", "password")
	v = submit(t, m, session.SessionID, v.Revision, "refresh", nil)
	if v.State != "completed" || v.Summary == nil || v.Summary.EntryID != "created" || v.Summary.DeviceCount == nil || *v.Summary.DeviceCount != 1 {
		t.Fatal("wrong scoped completion")
	}
	pub, _ = m.Status("owner", session.SessionID)
	assertHidden(t, pub, secret, "title", "password", "authorization_url")
	if pub.Status != "completed" || !pub.FirstConnection {
		t.Fatal("terminal status not visible")
	}
	if _, e := os.Stat(filepath.Join(root, "private", "flow-auth-flow1.json")); !os.IsNotExist(e) {
		t.Fatal("temporary authorization material survived")
	}
}
func TestReauthInstallAndExpiry(t *testing.T) {
	root := t.TempDir()
	confirmed := false
	m := New(root, 100, guarded(t, func(ctx context.Context, g, a string, in object) (any, error) {
		switch g + "/" + a {
		case "device/list":
			return []object{}, nil
		case "integration/list":
			return []object{{"entry_id": "acct", "domain": "mqtt"}}, nil
		case "integration/reauth":
			if in["id"] != "acct" || in["domain"] != "mqtt" {
				t.Fatal("bad reauth target")
			}
			return object{"entry_id": "acct", "state": "loaded"}, nil
		case "integration/install":
			if in["dry_run"] == true {
				return object{"repository": "https://github.com/example/project", "commit": "pinned", "license": "Example", "license_text": "local fixture", "license_url": "https://example.invalid/LICENSE", "license_sha256": "digest", "notice": "Test only"}, nil
			}
			if in["approved_commit"] != "pinned" || in["ref"] != "pinned" || in["approved_license_sha256"] != "digest" || in["yes"] != true {
				t.Fatal("installation lost reviewed version")
			}
			confirmed = true
			return object{"installed": true}, nil
		}
		t.Fatalf("unexpected call: %s/%s", g, a)
		return nil, nil
	}))
	defer m.Close()
	s := start(t, m, Request{Kind: "reauth", EntryID: "acct"})
	if _, e := m.Create(context.Background(), "another", base, Request{Kind: "reauth", EntryID: "acct"}); e == nil {
		t.Fatal("simultaneous reauth permitted")
	}
	if got := submit(t, m, s.SessionID, 1, "start", nil); got.Stage != "completed" {
		t.Fatal("reauth failed")
	}
	if p, e := m.Status("owner", s.SessionID); e != nil || p.FirstConnection {
		t.Fatal("reauthorization counted as a new integration", e)
	}
	m.ttl = 120 * time.Millisecond
	a := start(t, m, Request{Kind: "integration", Operation: "install", Domain: "sample"})
	v := submit(t, m, a.SessionID, 1, "start", nil)
	if v.Stage != "license" || v.License.Text != "local fixture" || confirmed {
		t.Fatal("preview mutated installation")
	}
	v = submit(t, m, a.SessionID, v.Revision, "confirm", nil)
	if !confirmed || v.Stage != "completed" {
		t.Fatal("confirmed installation failed")
	}
	if p, e := m.Status("owner", a.SessionID); e != nil || p.FirstConnection {
		t.Fatal("installation alone counted as a connection", e)
	}
	pending := start(t, m, Request{Kind: "integration", Domain: "mqtt"})
	_, _ = m.View("browser", pending.SessionID)
	until := time.Now().Add(time.Second)
	for {
		p, e := m.Status("owner", pending.SessionID)
		if e != nil {
			t.Fatal(e)
		}
		if p.State == "expired" {
			if p.AuthURL != "" {
				t.Fatal("expired URL exposed")
			}
			break
		}
		if time.Now().After(until) {
			t.Fatal("expiry missing")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, e := m.Submit(context.Background(), "browser", pending.SessionID, Input{"start", 1, nil}); e == nil {
		t.Fatal("expired session accepted mutation")
	}
	if _, e := m.Status("another", pending.SessionID); e == nil {
		t.Fatal("expired state leaked cross-owner")
	}
}
func TestConnectorBrowserPairingIsolation(t *testing.T) {
	root := t.TempDir()
	m := New(root, 10, guarded(t, func(ctx context.Context, g, a string, data object) (any, error) {
		if g != "connector" || a != "bind" {
			t.Fatal("unexpected business operation")
		}
		id := stringAt(data, "request_id")
		if data["redirect_uri"] == base+"/auth/"+id {
			e := config.WritePrivate(root, "seenzus-pairing-"+id+".json", object{"AuthorizationURL": "https://example.invalid/?private=" + id})
			if e != nil {
				t.Fatal(e)
			}
			return nil, config.NewError(3, "authorization_required", "private")
		}
		if data["code"] != "synthetic" || data["state"] != id {
			t.Fatal("unbound exchange")
		}
		return object{"bound": true, "password": "private"}, nil
	}))
	defer m.Close()
	x := start(t, m, Request{Kind: "connector"})
	y := start(t, m, Request{Kind: "connector"})
	for _, s := range []Public{x, y} {
		v := submit(t, m, s.SessionID, 1, "pair", object{"api_base": "http://127.0.0.1"})
		if v.Stage != "pairing" || !strings.HasSuffix(v.AuthorizationURL, s.SessionID) {
			t.Fatal("pairing state not separated")
		}
		p, _ := m.Status("owner", s.SessionID)
		assertHidden(t, p, "private", "example.invalid")
	}
	v := submit(t, m, x.SessionID, 2, "exchange", object{"code": "synthetic", "state": x.SessionID})
	if v.Stage != "completed" {
		t.Fatal("pairing did not complete")
	}
	assertHidden(t, v, "password", "private")
	if _, e := os.Stat(filepath.Join(root, "private", "seenzus-pairing-"+y.SessionID+".json")); e != nil {
		t.Fatal("other session was removed")
	}
}

func TestCancelBrowserRevokesDevicePairing(t *testing.T) {
	root := t.TempDir()
	var window context.Context
	m := New(root, 10, guarded(t, func(ctx context.Context, g, a string, data object) (any, error) {
		if g != "connector" || a != "bind" {
			t.Fatal("unexpected operation")
		}
		window = access.PairingIssuer(ctx).Window
		id := stringAt(data, "request_id")
		if err := config.WritePrivate(root, "seenzus-pairing-"+id+".json", object{"AuthorizationURL": "https://example.invalid/pair?session_id=wps_fixture"}); err != nil {
			t.Fatal(err)
		}
		return nil, config.NewError(3, "authorization_required", "private")
	}))
	defer m.Close()
	s := start(t, m, Request{Kind: "connector"})
	v := submit(t, m, s.SessionID, 1, "pair", object{"api_base": "https://example.invalid/api/seenzus"})
	if v.Stage != "pairing" || window == nil || window.Err() != nil {
		t.Fatal("missing pairing window")
	}
	v = submit(t, m, s.SessionID, v.Revision, "cancel", nil)
	if window.Err() != context.Canceled || v.Error != "cancelled" {
		t.Fatal("browser cancel did not revoke the pairing window")
	}
	if status, err := m.Status("owner", s.SessionID); err != nil || status.Status != "failed" {
		t.Fatalf("cancelled result not readable: %v %s", err, status.Status)
	}
}
