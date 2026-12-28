package authsession

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/catalog"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

func remoteFixture(t *testing.T, connect func(object) (any, error)) *Manager {
	t.Helper()
	return remoteFixtureForDomain(t, "midea", connect)
}

func remoteFixtureForDomain(t *testing.T, domain string, connect func(object) (any, error)) *Manager {
	t.Helper()
	m := New(t.TempDir(), 1, func(_ context.Context, group, action string, args object) (any, error) {
		switch group + "/" + action {
		case "device/list":
			return []object{}, nil
		case "integration/search":
			return []object{{"domain": domain, "source": "builtin"}}, nil
		case "integration/connect":
			return connect(args)
		}
		t.Error("unexpected call")
		return nil, invalid()
	})
	t.Cleanup(m.Close)
	return m
}

func remoteCall(t *testing.T, m *Manager, action string, v, data object, want bool) object {
	t.Helper()
	body := object{"owner": "fixture"}
	if action == "start" {
		body["domain"] = "midea"
	}
	if v != nil {
		body["sessionId"] = v["sessionId"]
		body["revision"] = float64(v["revision"].(int))
		body["stepId"] = v["stepId"]
		body["data"] = data
	}
	m.backgroundGate.Lock()
	defer m.backgroundGate.Unlock()
	result, err := m.RemoteAuth(t.Context(), t.Context(), action, "fixture", body)
	if (err == nil) != want {
		t.Fatalf("unexpected %s result %v", action, err)
	}
	return result
}

func awaitRemote(t *testing.T, m *Manager, kind string) object {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		v := remoteCall(t, m, "status", nil, nil, true)
		got := mapAt(v["step"])["kind"]
		if got == kind {
			return v
		}
		if got != "waiting" {
			t.Fatalf("expected %s got %v", kind, got)
		}
		select {
		case <-m.Changes():
		case <-deadline:
			t.Fatal("no change notification")
		}
	}
}

func TestRemoteMidea(t *testing.T) {
	t.Run("liveSchema", testRemoteLiveSchema)
	rows := []object{
		{"name": "server", "type": "select", "options": []any{[]any{"cn/private", "Mainland"}, []any{"us", "US"}}, "required": true, "default": "cn/private"},
		{"name": "account", "type": "string", "required": true},
		{"name": "password", "selector": object{"text": object{"type": "password"}}, "required": true, "default": "fixture-secret"},
		{"name": "device", "type": "selector", "selector": object{"select": object{"options": []any{object{"value": 42, "label": "Fan"}}}}, "required": true},
		{"name": "enabled", "type": "boolean", "default": true},
		{"name": "retry.count:1", "type": "integer", "default": 3},
		{"name": "devices", "type": "multi_select", "options": []any{"private/id", "private/id2"}, "required": true},
	}
	phase := 0
	m := remoteFixture(t, func(a object) (any, error) {
		phase++
		switch phase {
		case 1:
			return object{"type": "menu", "flow_id": "fixture", "step_id": "user", "menu_options": []string{"search", "manually", "list"}}, nil
		case 2:
			if a["step"] != "user" || mapAt(a["data"])["next_step_id"] != "manually" {
				t.Error("menu lost")
			}
			return object{"type": "form", "flow_id": "fixture", "step_id": "login", "fields": rows}, nil
		case 3, 4:
			want := object{"server": "cn/private", "account": "fixture-user", "password": "fixture-secret", "device": float64(42), "enabled": false, "retry.count:1": float64(4), "devices": []any{"private/id2", "private/id"}}
			if phase == 3 {
				want["account"] = "0"
			}
			if a["step"] != "login" || !reflect.DeepEqual(a["data"], want) {
				t.Error("form did not restore exact values")
			}
			if phase == 3 {
				rows[5]["default"] = 4
				return object{"type": "form", "flow_id": "fixture", "step_id": "login", "fields": rows, "errors": object{"base": "fixture-secret"}}, nil
			}
			return object{"state": "loaded", "entry_id": "fixture"}, nil
		}
		t.Error("unexpected phase")
		return nil, invalid()
	})
	remoteCall(t, m, "start", nil, nil, true)
	menu := awaitRemote(t, m, "menu")
	for _, bad := range []object{{"next_step_id": "other"}, {"next_step_id": "list", "extra": true}, {"next_step_id": true}} {
		remoteCall(t, m, "submit", menu, bad, false)
	}
	remoteCall(t, m, "submit", menu, object{"next_step_id": "manually"}, true)
	form := awaitRemote(t, m, "form")
	fields := mapAt(form["step"])["fields"].([]object)
	for i, typ := range []string{"select", "text", "password", "select", "checkbox", "number", "multiselect"} {
		if fields[i]["type"] != typ {
			t.Fatal("unexpected type", i)
		}
	}
	if fields[0]["default"] != "choice-0" || fields[2]["secret"] != true || fields[4]["default"] != true {
		t.Fatal("incorrect defaults or masking")
	}
	values := object{"server": "choice-0", "account": "fixture-user", "password": "fixture-secret", "device": "choice-0", "enabled": false, "retry.count:1": float64(4), "devices": []any{"choice-1", "choice-0"}}
	for _, bad := range []object{
		{"extra": true}, {"account": nil}, {"account": ""}, {"password": strings.Repeat("😀", 513)}, {"device": 42}, {"server": "cn/private"}, {"enabled": "true"}, {"retry.count:1": math.NaN()}, {"retry.count:1": math.Inf(1)}, {"retry.count:1": 1.5}, {"devices": []any{}}, {"devices": []any{"choice-1", "choice-1"}}, {"devices": []any{"choice-2"}}, {"devices": "choice-0"},
	} {
		b := maps.Clone(values)
		maps.Copy(b, bad)
		remoteCall(t, m, "submit", form, object{"values": b}, false)
	}
	remoteCall(t, m, "submit", form, object{"values": object{}}, false)
	remoteCall(t, m, "submit", form, object{"values": values, "extra": true}, false)
	values["account"] = "0"
	remoteCall(t, m, "submit", form, object{"values": values}, true)
	retry := awaitRemote(t, m, "form")
	if mapAt(retry["step"])["error"] == nil {
		t.Fatal("missing retry hint")
	}
	if mapAt(retry["step"])["fields"].([]object)[0]["options"].([]object)[0]["id"] != "choice-0" {
		t.Fatal("generated option lost on retry")
	}
	values["account"] = "fixture-user"
	remoteCall(t, m, "submit", form, object{"values": values}, false)
	remoteCall(t, m, "submit", retry, object{"values": values}, true)
	done := awaitRemote(t, m, "done")
	for _, v := range []object{form, retry, done} {
		raw, err := json.Marshal(v)
		if err != nil || strings.Contains(string(raw), "private") || strings.Contains(string(raw), "fixture-user") || strings.Contains(string(raw), "fixture-secret") {
			t.Fatal("snapshot leaked input")
		}
	}
	for _, f := range mapAt(retry["step"])["fields"].([]object) {
		if _, ok := f["default"]; ok {
			t.Fatal("replayed default")
		}
	}
}

// Run the production context through flow.Run, including its live GET before
// each POST. Both the menu and the form change under the same step ID.
func testRemoteLiveSchema(t *testing.T) {
	requests := []string{"POST", "GET", "GET", "POST", "GET", "GET", "POST"}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1))
		if n > len(requests) || r.Method != requests[n-1] {
			t.Error("unexpected engine request", n, r.Method)
			http.Error(w, "unexpected", 400)
			return
		}
		page := object{"flow_id": "fixture", "step_id": "user"}
		if n <= 3 {
			page["type"] = "menu"
			choices := []string{"manually", "search"}
			if n > 1 {
				choices = append(choices, "list")
			}
			page["menu_options"] = choices
		} else {
			page["type"] = "form"
			page["data_schema"] = []object{{"name": "account", "type": "string", "required": n >= 5}}
			if n == 7 {
				page["errors"] = object{"base": "sensitive error from upstream"}
			}
		}
		if err := json.NewEncoder(w).Encode(page); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	m := remoteFixture(t, func(object) (any, error) { t.Error("unexpected mock"); return nil, invalid() })
	if err := config.WritePrivate(m.root, "engine.json", object{"token": "test-only"}); err != nil {
		t.Fatal(err)
	}
	c := engine.New(m.root, "", server.Listener.Addr().(*net.TCPAddr).Port, 0)
	original := m.call
	m.call = func(ctx context.Context, g, a string, args object) (any, error) {
		if g == "integration" && a == "connect" {
			return flow.Run(ctx, c, a, args)
		}
		return original(ctx, g, a, args)
	}
	remoteCall(t, m, "start", nil, nil, true)
	for _, n := range []int32{1, 2} {
		v := awaitRemote(t, m, "menu")
		if calls.Load() != n {
			t.Fatal("stale menu reached POST")
		}
		remoteCall(t, m, "submit", v, object{"next_step_id": "manually"}, true)
	}
	for _, n := range []int32{4, 5} {
		v := awaitRemote(t, m, "form")
		if calls.Load() != n {
			t.Fatal("stale form reached POST")
		}
		remoteCall(t, m, "submit", v, object{"values": object{"account": "Orchid"}}, true)
	}
	retry := mapAt(awaitRemote(t, m, "form")["step"])
	if calls.Load() != 7 || retry["error"] != "Check the values and try again." {
		t.Fatal("filtered error did not produce the safe hint")
	}
}

func TestRemoteRejectSchema(t *testing.T) {
	for _, rows := range [][]object{
		{}, make([]object, 17),
		{{"name": "host", "selector": object{"device": object{}}}},
		{{"name": "password", "type": "string", "fields": []object{}}},
		{{"name": "__proto__", "type": "text"}},
		{{"name": "a", "type": "string"}, {"name": "a", "type": "string"}},
		{{"name": "a", "type": "string"}, {"name": "bad name", "type": "string"}},
		{{"name": "server", "type": "select", "options": []any{"valid", object{"value": object{}}}}},
		{{"name": "device", "type": "select", "options": make([]any, 257)}},
		{{"name": "device", "selector": object{"select": object{"custom_value": true, "options": []any{"v"}}}}},
		{{"name": "username", "selector": object{"text": object{}, "boolean": object{}}}},
	} {
		m := remoteFixture(t, func(object) (any, error) {
			return object{"type": "form", "step_id": "user", "flow_id": "fixture", "fields": rows}, nil
		})
		remoteCall(t, m, "start", nil, nil, true)
		if mapAt(awaitRemote(t, m, "failed")["step"])["code"] != "unsupported_step" {
			t.Fatal("invalid schema accepted")
		}
	}
	for _, opts := range [][]Option{nil, make([]Option, 65), {{Value: "bad id", Label: "bad"}}, {{Value: "id", Label: " "}}, {{Value: "id", Label: strings.Repeat("😀", 61)}}, {{Value: "id", Label: "one"}, {Value: "id", Label: "two"}}} {
		if (&session{}).remoteMenu(View{MenuOptions: opts}) != nil {
			t.Fatal("invalid menu")
		}
	}
}

func TestRemoteSecretDefaults(t *testing.T) {
	for _, name := range []string{"password", "api_key", "secret", "pin", "access_key", "client_secret", "token", "passphrase", "code", "otp", "passcode", "pairingCode", "pinCode", "authCode", "accessToken", "apiKey", "pairingOTP", "accessKey"} {
		f, ok := remoteField(object{"name": name, "type": "number", "default": float64(1234)})
		f.Label = name
		s := &session{remote: &remoteSession{}, schemaExact: true, view: View{Stage: "form", Fields: []Field{f}}}
		field := s.remoteStep()["fields"].([]object)[0]
		if !ok || field["secret"] != true || field["default"] != nil {
			t.Fatal("unmasked credential", name)
		}
	}
}

func TestRemoteFailureCodes(t *testing.T) {
	for reason, want := range map[string]string{"invalid_auth": "invalid_auth", "cannot_connect": "cannot_connect", "device_not_found": "device_not_found", "already_configured": "already_configured", "fixture-secret": "engine_abort", "entry_timeout": "timeout", "flow_expired": "expired", "deadline": "timeout"} {
		m := remoteFixture(t, func(object) (any, error) {
			switch reason {
			case "entry_timeout", "flow_expired":
				return nil, config.NewError(4, reason, "fixture-secret")
			case "deadline":
				return nil, context.DeadlineExceeded
			}
			return object{"type": "abort", "reason": reason}, config.NewError(1, "flow_aborted", "fixture-secret")
		})
		remoteCall(t, m, "start", nil, nil, true)
		step := mapAt(awaitRemote(t, m, "failed")["step"])
		detail := stringAt(step, "detail")
		if step["code"] != want || detail == "" || !fits(detail, 240) || strings.Contains(detail, "fixture-secret") {
			t.Fatal("unsafe failure", reason)
		}
	}
}

func TestRemoteExpiry(t *testing.T) {
	synctest.Test(t, testRemoteExpiry)
}

func testRemoteExpiry(t *testing.T) {
	m := remoteFixture(t, func(object) (any, error) {
		return object{"type": "menu", "step_id": "user", "flow_id": "fixture", "menu_options": []string{"search"}}, nil
	})
	remoteCall(t, m, "start", nil, nil, true)
	v := awaitRemote(t, m, "menu")
	s := m.remoteFor(t.Context(), "fixture")
	time.Sleep(time.Until(s.limit))
	synctest.Wait()
	select {
	case <-s.ctx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("timer did not fire")
	}
	if mapAt(awaitRemote(t, m, "failed")["step"])["code"] != "expired" {
		t.Fatal("no expiry receipt")
	}
	remoteCall(t, m, "submit", v, object{"next_step_id": "search"}, false)
	remoteCall(t, m, "start", nil, nil, true)
	if awaitRemote(t, m, "menu")["sessionId"] == v["sessionId"] {
		t.Fatal("expired session reused")
	}
}

type remoteGate chan struct{}

func (g remoteGate) Lock()   { g <- struct{}{} }
func (g remoteGate) Unlock() { <-g }

func TestRemoteExpiryWhileGateBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := remoteFixture(t, func(object) (any, error) {
			return object{"type": "menu", "step_id": "user", "flow_id": "fixture", "menu_options": []string{"search"}}, nil
		})
		m.backgroundGate = make(remoteGate, 1)
		remoteCall(t, m, "start", nil, nil, true)
		awaitRemote(t, m, "menu")
		s := m.remoteFor(t.Context(), "fixture")
		m.backgroundGate.Lock()
		defer m.backgroundGate.Unlock()
		select {
		case <-m.Changes():
		default:
		}
		time.Sleep(time.Until(s.limit))
		synctest.Wait()
		select {
		case <-m.Changes():
		default:
			t.Fatal("TTL notification waited for gate")
		}
		status := func() object {
			v, err := m.RemoteAuth(t.Context(), t.Context(), "status", "fixture", object{"owner": "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			return v
		}
		time.Sleep(59 * time.Second)
		if mapAt(status()["step"])["code"] != "expired" {
			t.Fatal("receipt ended early")
		}
		time.Sleep(time.Second)
		if status() != nil {
			t.Fatal("receipt visible after one minute")
		}
	})
}

func TestRemoteSnapshotBudget(t *testing.T) {
	opts := make([]any, 256)
	for i := range opts {
		opts[i] = []any{fmt.Sprint(i), fmt.Sprintf("Mode %d", i)}
	}
	rows := make([]object, 16)
	for i := range rows {
		rows[i] = object{"name": fmt.Sprintf("mode_%d", i), "type": "select", "options": opts}
	}
	if len(remoteFields(rows)) != 16 {
		t.Fatal("not a valid large form")
	}
	m := remoteFixture(t, func(object) (any, error) {
		return object{"type": "form", "flow_id": "fixture", "step_id": "user", "fields": rows}, nil
	})
	remoteCall(t, m, "start", nil, nil, true)
	v := awaitRemote(t, m, "failed")
	raw, err := json.Marshal(v)
	if err != nil || len(raw) > 48<<10 || mapAt(v["step"])["code"] != "unsupported_step" {
		t.Fatal("oversized snapshot not rejected")
	}
}

func TestRemoteEcho(t *testing.T) {
	for _, name := range []string{"account", "password", "code"} {
		t.Run(name, func(t *testing.T) {
			var input any = "Orchid"
			typ := "string"
			if name == "code" {
				input, typ = float64(7138), "integer"
			}
			m := remoteFixture(t, func(a object) (any, error) {
				rows := []object{{"name": name, "type": typ}}
				if a["data"] != nil {
					rows = []object{{"type": "select", "name": "mode", "options": []any{[]any{"v", fmt.Sprint("Mode ", input)}}}}
				}
				return object{"type": "form", "step_id": "user", "flow_id": "fixture", "fields": rows}, nil
			})
			remoteCall(t, m, "start", nil, nil, true)
			data := object{name: input}
			kind := "credentials"
			if name != "password" {
				kind = "form"
				data = object{"values": data}
			}
			remoteCall(t, m, "submit", awaitRemote(t, m, kind), data, true)
			v := awaitRemote(t, m, "failed")
			if mapAt(v["step"])["code"] != "unsupported_step" {
				t.Fatal("echo not rejected")
			}
			s := m.remoteFor(t.Context(), "fixture")
			s.remote.inputsMu.Lock()
			defer s.remote.inputsMu.Unlock()
			if s.remote.inputs != nil {
				t.Fatal("terminal session retained input")
			}
		})
	}
}

func TestRemoteInputCleanupWhileGateBusy(t *testing.T) {
	for _, mode := range []string{"binding", "ttl"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				binding, revoke := access.WithBindingLifetime(t.Context())
				defer revoke()
				m := remoteFixture(t, func(object) (any, error) {
					return object{"type": "form", "step_id": "user", "flow_id": "fixture", "fields": []object{{"name": "password", "type": "string"}}}, nil
				})
				m.backgroundGate = make(remoteGate, 1)
				call := func(action string, body object) object {
					m.backgroundGate.Lock()
					defer m.backgroundGate.Unlock()
					body["owner"] = "fixture"
					v, err := m.RemoteAuth(t.Context(), binding, action, "fixture", body)
					if err != nil {
						t.Fatal(err)
					}
					return v
				}
				current := func() object {
					synctest.Wait()
					v := call("status", object{})
					if mapAt(v["step"])["kind"] != "credentials" {
						t.Fatal("expected credential form")
					}
					return v
				}
				call("start", object{"domain": "midea"})
				v := current()
				credentials := object{"password": "Orchid"}
				call("submit", object{"sessionId": v["sessionId"], "revision": float64(v["revision"].(int)), "stepId": v["stepId"], "data": credentials})
				current()
				s := m.remoteFor(binding, "fixture")
				r := s.remote
				m.backgroundGate.Lock()
				defer m.backgroundGate.Unlock()
				r.inputsMu.Lock()
				hasInput := len(r.inputs) == 1 && !r.inputsClosed
				r.inputsMu.Unlock()
				if !hasInput {
					t.Fatal("missing test input before revocation")
				}
				if mode == "binding" {
					revoke()
				} else {
					time.Sleep(time.Until(s.limit))
					synctest.Wait()
				}
				if r.remember(mapAt(v["step"]), credentials, nil) {
					t.Fatal("late input accepted")
				}
				r.inputsMu.Lock()
				defer r.inputsMu.Unlock()
				if r.inputs != nil || !r.inputsClosed {
					t.Fatal("input retained while gate held")
				}
			})
		})
	}
}

func TestRemoteNormalizedEcho(t *testing.T) {
	for _, tc := range []struct{ source, input, echo string }{
		{"option", " Orchid ", "Orchid"},
		{"option", "Orchid", "Mode ORCHID"},
		{"option", " Orchiſ ", "Mode ORCHIS"},
		{"option", "Kelvin", "Mode KELVIN"},
		{"option", "τέλος", "Mode ΤΈΛΟΣ"},
		{"option", "Straße", "Mode STRASSE"},
		{"option", "oﬃce", "Mode OFFICE"},
		{"option", "FFI", "Mode ﬃ"},
		{"option", "և", "Mode ԵՒ"},
		{"option", "ᾀ", "Mode ἈΙ"},
		{"option", "İzmir", "Mode i\u0307zmir"},
		{"option", "İzmir", "Mode IZMIR"},
		{"option", "Option 1", "Option 1"},
		{"title", " Orchid ", "Mode ORCHID"},
		{"description", "  Blue  \tOrchid ", "Mode BLUE ORCHID"},
		{"data.mode", " Orchid ", "Mode ORCHID"},
		{"menu", " Orchid ", "orchid"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			m := remoteFixture(t, func(a object) (any, error) {
				if a["data"] == nil {
					return object{"type": "form", "step_id": "user", "flow_id": "fixture", "fields": []object{{"name": "account", "type": "string"}}}, nil
				}
				if tc.source == "menu" {
					return object{"type": "menu", "flow_id": "fixture", "step_id": "next", "menu_options": []string{tc.echo}}, nil
				}
				label := "Cooling"
				if tc.source == "option" {
					label = tc.echo
				}
				return object{"type": "form", "flow_id": "fixture", "step_id": "next", "fields": []object{{"type": "select", "name": "mode", "options": []any{[]any{"v", label}}}}}, nil
			})
			m.Translations = func(context.Context, string, string) engine.ConfigText {
				return engine.ConfigText{Labels: map[string]string{"component.midea.config.step.next." + tc.source: tc.echo, "component.midea.config.step.next.menu_options.orchid": "Choose"}}
			}
			remoteCall(t, m, "start", nil, nil, true)
			remoteCall(t, m, "submit", awaitRemote(t, m, "form"), object{"values": object{"account": tc.input}}, true)
			if mapAt(awaitRemote(t, m, "failed")["step"])["code"] != "unsupported_step" {
				t.Fatal("transformed input escaped")
			}
		})
	}
}

func TestRemoteGeneratedText(t *testing.T) {
	r := &remoteSession{}
	for _, input := range []string{"Option 1", "选项 1", "Check the values", "choice-0", "step-1", "home-0"} {
		r.remember(object{"kind": "credentials"}, object{"password": input}, nil)
	}
	for _, lang := range []string{"zh", "en"} {
		s := &session{remote: r, req: Request{Language: lang}, schemaExact: true, view: View{Stage: "form", Error: "retry", Fields: []Field{{Name: "device", Label: "Unit", Type: "select", Options: []Option{{Value: "private/id", Label: "private/id"}}}}}}
		v := s.remoteStep()
		if v["kind"] != "form" || v["error"] == nil {
			t.Fatal("local fallback mistaken for echo")
		}
	}
}

func TestRemoteSensitiveCamelCase(t *testing.T) {
	m := remoteFixture(t, func(object) (any, error) {
		return object{"type": "form", "flow_id": "fixture", "step_id": "setup", "fields": []object{
			{"name": "pairingCode", "type": "integer", "default": 7138},
			{"name": "authCode", "type": "string", "default": "7138"},
			{"name": "count", "type": "integer", "default": 3},
		}}, nil
	})
	m.Translations = func(context.Context, string, string) engine.ConfigText {
		return engine.ConfigText{Labels: map[string]string{"component.midea.config.step.setup.title": "Settings"}}
	}
	remoteCall(t, m, "start", nil, nil, true)
	v := awaitRemote(t, m, "form")
	fields := mapAt(v["step"])["fields"].([]object)
	checkRemoteSnapshot(t, v, "7138")
	if fields[0]["secret"] != true || fields[1]["secret"] != true || fields[1]["type"] != "password" || fields[2]["secret"] != false || fields[2]["default"] == nil {
		t.Fatal("incorrect first snapshot masking")
	}
}

func TestRemoteSimpleFoldOrbits(t *testing.T) {
	for r := rune(0); r <= unicode.MaxRune; r++ {
		next := unicode.SimpleFold(r)
		if next != r && normalizedInput(string(r)) != normalizedInput(string(next)) {
			t.Fatalf("inconsistent orbit at %U -> %U", r, next)
		}
	}
}

func TestRemoteFullCaseFold(t *testing.T) {
	// Pin the independent Unicode 17 F data, sorted by code point.
	// A missing or changed expansion must not silently weaken this test.
	sum := sha256.New()
	for r := rune(0); r <= unicode.MaxRune; r++ {
		expansion, ok := fullCaseFold[r]
		if !ok {
			continue
		}
		fmt.Fprintf(sum, "%04X %s\n", r, expansion)
		want := normalizedInput(expansion)
		if normalizedInput(string(r)) != want || normalizedInput(strings.ToUpper(expansion)) != want || normalizedInput(want) != want {
			t.Fatalf("inconsistent full case folding at %U", r)
		}
	}
	if len(fullCaseFold) != 104 || fmt.Sprintf("%x", sum.Sum(nil)) != "33a0b0e9d9f51dc05ba82fd3963ef65e798d919e2f94434bbc98258d9a132578" {
		t.Fatal("unexpected full case folding data")
	}
	for input, upper := range map[string]string{
		"ﬀ": "FF", "ﬁ": "FI", "ﬂ": "FL", "ﬃ": "FFI", "ﬄ": "FFL", "ﬅ": "ST", "ﬆ": "ST",
		"ß": "SS", "ẞ": "SS", "İ": "I", "ı": "I", "i\u0307": "I", "ŉ": "ʼN", "ΰ": "Υ\u0308\u0301", "ᾀ": "ἈΙ", "և": "ԵՒ",
	} {
		if normalizedInput(input) != normalizedInput(upper) {
			t.Fatalf("full uppercase mismatch for %q", input)
		}
	}
}

func TestRemotePrivateMenu(t *testing.T) {
	for _, tc := range []struct{ step, key, heading, id, label string }{
		{"setup", "title", "PIN: 7138", "search", "7138"},
		{"setup", "description", "PIN: 7138", "7138", "Find"},
		{"enter_pin", "title", "Choose", "7138", "7138"},
		{"pairingCode", "title", "Choose", "search", "7138"},
		{"setup", "title", "Choose", "pin_7138", "Find"},
		{"setup", "title", "Choose", "pairingCode_7138", "Find"},
	} {
		t.Run(tc.step+"/"+tc.key, func(t *testing.T) {
			m := remoteFixture(t, func(object) (any, error) {
				return object{"type": "menu", "step_id": tc.step, "flow_id": "fixture", "menu_options": []string{tc.id}}, nil
			})
			m.Translations = func(context.Context, string, string) engine.ConfigText {
				prefix := "component.midea.config.step." + tc.step + "."
				return engine.ConfigText{Labels: map[string]string{prefix + tc.key: tc.heading, prefix + "menu_options." + tc.id: tc.label}}
			}
			remoteCall(t, m, "start", nil, nil, true)
			v := awaitRemote(t, m, "failed")
			checkRemoteSnapshot(t, v, "7138")
			if mapAt(v["step"])["code"] != "unsupported_step" {
				t.Fatal("private menu not suppressed")
			}
		})
	}
}

func TestRemoteSecretAliases(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(fmt.Sprintf("privateHeading=%t", private), func(t *testing.T) {
			rows := []object{
				{"name": "pin_7138", "type": "integer", "required": true, "default": 7138},
				{"name": "field-0", "type": "string", "required": true},
				{"name": "pairingCode_7138", "type": "string", "required": true},
			}
			want := object{"pin_7138": float64(8519), "field-0": "Orchid", "pairingCode_7138": "Example"}
			if private {
				for _, name := range []string{"entry_7138", "7138", "code_alpha"} {
					rows = append(rows, object{"name": name, "type": "string", "required": true})
					want[name] = "Sample"
				}
			}
			var submitted atomic.Bool
			m := remoteFixture(t, func(a object) (any, error) {
				if a["data"] == nil {
					return object{"type": "form", "step_id": "setup", "flow_id": "fixture", "fields": rows}, nil
				}
				if !reflect.DeepEqual(a["data"], want) || submitted.Swap(true) {
					t.Error("wrong engine mapping or repeated submission")
				}
				return object{"type": "form", "step_id": "next", "flow_id": "fixture", "fields": []object{{"name": "mode", "type": "select", "options": []any{[]any{"cool", "Mode 8519"}}}}}, nil
			})
			if private {
				m.Translations = func(context.Context, string, string) engine.ConfigText {
					return engine.ConfigText{Labels: map[string]string{"component.midea.config.step.setup.title": "PIN: 7138"}}
				}
			}
			remoteCall(t, m, "start", nil, nil, true)
			v := awaitRemote(t, m, "form")
			checkRemoteSnapshot(t, v, "7138", "code_alpha", "code alpha")
			values := object{}
			fields := mapAt(v["step"])["fields"].([]object)
			if len(fields) != len(rows) {
				t.Fatal("lost field")
			}
			for i, f := range fields {
				name := stringAt(f, "name")
				_, duplicate := values[name]
				_, engineKey := want[name]
				if !safeName(name) || duplicate {
					t.Fatal("invalid or duplicate wire key")
				}
				if !private && i == 1 {
					if name != "field-0" || f["secret"] != false {
						t.Fatal("alias displaced ordinary key")
					}
				} else if _, present := f["default"]; present || f["secret"] != true || engineKey || f["label"] != fmt.Sprintf("Field %d", i+1) {
					t.Fatal("secret key or label was not masked")
				}
				values[name] = want[stringAt(rows[i], "name")]
			}
			remoteCall(t, m, "submit", v, object{"values": want}, false)
			remoteCall(t, m, "submit", v, object{"values": values}, true)
			failed := awaitRemote(t, m, "failed")
			checkRemoteSnapshot(t, failed, "8519")
			if !submitted.Load() || mapAt(failed["step"])["code"] != "unsupported_step" {
				t.Fatal("aliased value not protected against echo")
			}
		})
	}
}

func TestRemoteRememberWireAndEngineKeys(t *testing.T) {
	s := &session{remote: &remoteSession{}, schemaExact: true, view: View{Stage: "form", Fields: []Field{
		{Name: "pin_7138", Type: "password", Required: true},
		{Name: "field-0", Type: "text", Required: true},
		{Name: "otherSecret", Type: "select", Options: []Option{{Value: "Camellia", Label: "One"}}, Required: true},
	}}}
	step := s.remoteStep()
	fields := step["fields"].([]object)
	wire := object{stringAt(fields[0], "name"): "Oﬃce", "field-0": "Orchid", stringAt(fields[2], "name"): "choice-0"}
	in, ok := s.remoteFormInput(step, object{"values": wire})
	if !ok || in.Data["otherSecret"] != "Camellia" {
		t.Fatal("failed to restore sensitive selection")
	}
	for _, values := range []object{wire, in.Data} {
		r := &remoteSession{}
		if !r.remember(step, values, s.view.Fields) || !r.echoesInput("OFFICE") || !r.echoesInput("ORCHID") {
			t.Fatal("missing private or free text input")
		}
		if !r.echoesInput("CAMELLIA") || r.echoesInput("choice-0") {
			t.Fatal("missing resolved engine value")
		}
	}
}

func TestRemoteFirstSnapshotLabels(t *testing.T) {
	for _, kind := range []string{"form", "menu"} {
		t.Run(kind, func(t *testing.T) {
			m := remoteFixture(t, func(object) (any, error) {
				v := object{"type": kind, "flow_id": "fixture", "step_id": "setup"}
				if kind == "form" {
					v["fields"] = []object{
						{"name": "pairingCode", "type": "integer", "default": 7138},
						{"name": "username", "type": "string"},
						{"name": "host", "type": "string"},
						{"name": "accessToken", "type": "string"},
						{"name": "value", "type": "integer", "default": 7138},
					}
				} else {
					v["menu_options"] = []string{"manually", "search"}
				}
				return v, nil
			})
			m.Translations = func(context.Context, string, string) engine.ConfigText {
				const prefix = "component.midea.config.step.setup."
				return engine.ConfigText{Labels: map[string]string{
					prefix + "data.pairingCode":      "PIN: 7138",
					prefix + "data.username":         "Username",
					prefix + "data.host":             "Host",
					prefix + "data.accessToken":      "Enter 7138",
					prefix + "data.value":            "Code: 7138",
					prefix + "menu_options.manually": "PIN: 7138",
					prefix + "menu_options.search":   "Search devices",
				}}
			}
			remoteCall(t, m, "start", nil, nil, true)
			v := awaitRemote(t, m, kind)
			checkRemoteSnapshot(t, v, "7138")
			step := mapAt(v["step"])
			if kind == "menu" {
				opts := step["options"].([]object)
				if !reflect.DeepEqual(opts, []object{{"id": "option-0", "name": "Option 1"}, {"id": "option-1", "name": "Option 2"}}) {
					t.Fatal("wrong menu labels")
				}
				return
			}
			fields := step["fields"].([]object)
			for _, i := range []int{0, 3, 4} {
				f := fields[i]
				if _, ok := f["default"]; ok || f["secret"] != true || stringAt(f, "label") == "" {
					t.Fatal("wrong masking", i)
				}
			}
			if fields[1]["label"] != "Username" || fields[2]["label"] != "Host" {
				t.Fatal("ordinary labels lost")
			}
		})
	}
}

// Exclude the independent random session ID, which could coincidentally
// contain the short numeric fixture.
func checkRemoteSnapshot(t *testing.T, v object, forbidden ...string) {
	t.Helper()
	id := stringAt(v, "sessionId")
	if b, err := hex.DecodeString(id); err != nil || len(b) != 32 || id != strings.ToLower(id) {
		t.Fatal("invalid generated session ID")
	}
	snapshot := maps.Clone(v)
	snapshot["sessionId"] = "fixture"
	assertHidden(t, snapshot, forbidden...)
}

func TestRemoteMenuProjection(t *testing.T) {
	const prefix = "component.midea.config.step.setup."
	for _, tc := range []struct {
		name, first, firstLabel, second, secondLabel, alternate string
		index                                                   int
	}{
		{"siblingID", "search", "PIN: 7138", "7138", "Manual", "", 1},
		{"siblingLabel", "search", "PIN: 7138", "other", "7138", "", 1},
		{"sameID", "7138", "PIN: 7138", "other", "Manual", "", 0},
		{"local", "local", "Local PIN setup", "other", "Manual", "", 0},
		{"alternate", "search", "7138", "other", "Manual", "Code: 7138", 1},
		{"filtered", "search", "7138", "other", "pairingCode {value}", "", 1},
		{"collision", "search", "PIN: 7138", "option-0", "Manual", "", 0},
		{"ordinary", "search", "Search devices", "other", "Manual", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := []string{tc.first, tc.second}
			m := remoteFixture(t, func(a object) (any, error) {
				if a["data"] == nil {
					return object{"type": "menu", "flow_id": "fixture", "step_id": "setup", "menu_options": ids}, nil
				}
				if a["step"] != "setup" || !reflect.DeepEqual(a["data"], object{"next_step_id": ids[tc.index]}) {
					t.Error("menu target not restored")
				}
				return object{"state": "loaded", "entry_id": "fixture"}, nil
			})
			m.Translations = func(context.Context, string, string) engine.ConfigText {
				return engine.ConfigText{Labels: map[string]string{
					prefix + "title": "Choose", prefix + "description": "Choose a method",
					prefix + "menu_options." + tc.first: tc.firstLabel, prefix + "menu_options." + tc.second: tc.secondLabel,
				}, Alternate: map[string]string{prefix + "menu_options." + tc.second: tc.alternate}}
			}
			remoteCall(t, m, "start", nil, nil, true)
			v := awaitRemote(t, m, "menu")
			checkRemoteSnapshot(t, v, "7138")
			opts := []object{{"id": "option-0", "name": "Option 1"}, {"id": "option-1", "name": "Option 2"}}
			want := object{"kind": "menu", "options": opts}
			switch tc.name {
			case "ordinary":
				want["title"], want["description"] = "Choose", "Choose a method"
				opts[0] = object{"id": "search", "name": "Search devices"}
				opts[1] = object{"id": "other", "name": "Manual"}
			case "collision":
				opts[0]["id"], opts[1]["id"] = "option-1", "option-2"
			}
			if !reflect.DeepEqual(v["step"], want) {
				t.Fatal("wrong menu projection")
			}
			if tc.name != "ordinary" {
				for _, id := range []string{tc.first, tc.second, "7138", "option-99"} {
					remoteCall(t, m, "submit", v, object{"next_step_id": id}, false)
				}
			}
			remoteCall(t, m, "submit", v, object{"next_step_id": opts[tc.index]["id"]}, true)
			awaitRemote(t, m, "done")
		})
	}
	s := &session{}
	if _, ok := s.remoteInput(object{"kind": "menu", "options": []object{{"id": "option-0"}}}, object{"next_step_id": "option-0"}); ok {
		t.Fatal("accepted menu with mismatched view")
	}
}

func TestRemoteAlternateLanguage(t *testing.T) {
	const prefix = "component.midea.config.step.setup."
	for _, key := range []string{"title", "description"} {
		t.Run(key, func(t *testing.T) {
			m := remoteFixture(t, func(object) (any, error) {
				return object{"type": "menu", "flow_id": "fixture", "step_id": "setup", "menu_options": []string{"7138"}}, nil
			})
			m.Translations = func(context.Context, string, string) engine.ConfigText {
				return engine.ConfigText{Labels: map[string]string{prefix + key: "Choose"}, Alternate: map[string]string{prefix + key: "Code: 7138"}}
			}
			remoteCall(t, m, "start", nil, nil, true)
			v := awaitRemote(t, m, "failed")
			checkRemoteSnapshot(t, v, "7138")
			if mapAt(v["step"])["code"] != "unsupported_step" {
				t.Fatal("private heading accepted")
			}
		})
	}
	m := remoteFixture(t, func(object) (any, error) {
		return object{"type": "form", "flow_id": "fixture", "step_id": "setup", "fields": []object{
			{"name": "entry", "type": "integer", "default": 7138},
			{"name": "extra", "type": "integer", "default": 7138},
			{"name": "mode", "type": "integer", "default": 2},
		}}, nil
	})
	m.Translations = func(context.Context, string, string) engine.ConfigText {
		return engine.ConfigText{Labels: map[string]string{prefix + "data.entry": "Entry", prefix + "data.extra": "Other"},
			Alternate: map[string]string{prefix + "data.entry": "Code: 7138", prefix + "data_description.extra": "pairingCode"}}
	}
	remoteCall(t, m, "start", nil, nil, true)
	v := awaitRemote(t, m, "form")
	checkRemoteSnapshot(t, v, "7138")
	fields := mapAt(v["step"])["fields"].([]object)
	for _, f := range fields[:2] {
		if _, has := f["default"]; has || f["secret"] != true {
			t.Fatal("private alternate text ignored")
		}
	}
	if fields[2]["secret"] != false || fields[2]["default"] == nil {
		t.Fatal("ordinary field masked")
	}
}

func TestRemoteSecretLabelEcho(t *testing.T) {
	for _, tc := range []struct{ name, input, key, translation, wantLabel string }{
		{"translated", "Host", "entry", "Host", ""},
		{"allowed", "Orchid", "entry", "Host", "Host"},
		{"generated", "Field 1", "entry", "", "Field 1"},
		{"fixedKey", "code", "code", "", "Code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := remoteFixture(t, func(a object) (any, error) {
				if a["data"] == nil {
					return object{"type": "form", "flow_id": "fixture", "step_id": "setup", "fields": []object{{"name": "pairingCode_private", "type": "string", "required": true}}}, nil
				}
				if !reflect.DeepEqual(a["data"], object{"pairingCode_private": tc.input}) {
					t.Error("wrong engine input")
				}
				return object{"type": "form", "flow_id": "fixture", "step_id": "next", "fields": []object{{"name": tc.key, "type": "password"}}}, nil
			})
			m.Translations = func(context.Context, string, string) engine.ConfigText {
				return engine.ConfigText{Labels: map[string]string{"component.midea.config.step.next.data." + tc.key: tc.translation}}
			}
			remoteCall(t, m, "start", nil, nil, true)
			v := awaitRemote(t, m, "form")
			f := mapAt(v["step"])["fields"].([]object)[0]
			if f["name"] != "field-0" || f["secret"] != true {
				t.Fatal("expected private alias")
			}
			remoteCall(t, m, "submit", v, object{"values": object{"field-0": tc.input}}, true)
			if tc.wantLabel == "" {
				failed := awaitRemote(t, m, "failed")
				checkRemoteSnapshot(t, failed, tc.input)
				if mapAt(failed["step"])["code"] != "unsupported_step" {
					t.Fatal("allowed a reflected translation")
				}
				return
			}
			next := mapAt(awaitRemote(t, m, "form")["step"])["fields"].([]object)[0]
			if next["name"] != "field-0" || next["secret"] != true || next["label"] != tc.wantLabel {
				t.Fatal("incorrect alias or fallback label")
			}
		})
	}
}

func TestRemoteTranslatedPrivatePresets(t *testing.T) {
	const p = "component.midea.config.step.user."
	for _, typ := range []string{"integer", "select"} {
		for _, preset := range []string{"default", "suggested_value", "description"} {
			for _, alt := range []bool{false, true} {
				for _, echo := range []string{"label", "option"} {
					t.Run(fmt.Sprintf("%s/%s/alternate=%t/%s", typ, preset, alt, echo), func(t *testing.T) {
						row := object{"name": "value", "type": typ, preset: 7319}
						if typ == "select" {
							row["options"] = []any{[]any{7319, "First"}, []any{8720, "Second"}}
						}
						if preset == "description" {
							row[preset] = object{"suggested_value": 7319}
						}
						labels := map[string]string{p + "description": "Login with your password"}
						other := map[string]string{}
						target := labels
						if alt {
							target = other
						}
						option := "Ordinary"
						if echo == "label" {
							target[p+"data_description.value"] = "PIN"
							labels[p+"data.mode"] = "Mode 7319"
						} else {
							target[p+"data.value"] = "PIN"
							option = "Mode 7319"
						}
						m := remoteFixture(t, func(object) (any, error) {
							return object{"type": "form", "flow_id": "fixture", "step_id": "user", "fields": []object{
								row, {"name": "mode", "type": "select", "options": []any{[]any{"one", option}}},
							}}, nil
						})
						m.Translations = func(context.Context, string, string) engine.ConfigText {
							return engine.ConfigText{Labels: labels, Alternate: other}
						}
						remoteCall(t, m, "start", nil, nil, true)
						v := awaitRemote(t, m, "failed")
						checkRemoteSnapshot(t, v, "7319")
						if mapAt(v["step"])["code"] != "unsupported_step" {
							t.Fatal("expected refusal before first form")
						}
					})
				}
			}
		}
	}
}

func TestRemoteCatalogCannotDeclassifyForm(t *testing.T) {
	const p = "component.example.config."
	for _, alt := range []bool{false, true} {
		res := map[string]string{
			p + "step.user.description": "登录并保存你的兰花用户名及密码",
			p + "error.one":             "兰花平台不可用",
			p + "error.two":             "兰花平台暂时无法登录",
		}
		s := &session{remote: &remoteSession{}, req: Request{Domain: "example"}, step: "user", translations: res,
			view: View{Fields: []Field{{Name: "entry", Type: "text", Label: "兰花"}, {Name: "mode", Type: "select", Options: []Option{{Value: "one", Label: "兰花"}}}}}}
		if alt {
			s.translations, s.otherLanguage = nil, res
		}
		step := s.remoteForm()
		assertHidden(t, step, "兰花")
		for _, f := range step["fields"].([]object) {
			if f["secret"] != true {
				t.Fatal("private form released")
			}
		}
	}
}

func TestDefaultMideaReleaseMatchesRemoteForm(t *testing.T) {
	root := t.TempDir()
	installEnumFixture(t, root, "")
	rows, err := catalog.New(root).Do(t.Context(), "search", object{"query": "美居"})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows.([]catalog.Integration) {
		if row.Domain == "midea_auto_cloud" && catalog.MatchesInstalledRelease(root, row.Domain, row.Repository, row.Version, row.ArchiveSHA256) {
			return
		}
	}
	t.Fatal("default catalog does not match reviewed release")
}

func installEnumFixture(t *testing.T, root, variant string) {
	t.Helper()
	const repo = "https://github.com/sususweet/midea_auto_cloud"
	p := catalog.Plan{
		Integration: catalog.Integration{
			Domain: "midea_auto_cloud", Repository: repo,
			ArchiveSHA256: "e0282277c274c085978ea46486904dcfa68ab815406164d2bf41f8e7d4accb05",
		},
		Installed: true, Commit: "116515622725f5ec67893a6ec40f70697c20f864",
		Integrity: "catalog", DownloadSource: "github", LicenseText: "Fixture",
	}
	if variant == "repository" {
		p.Repository = "https://github.com/example/midea_auto_cloud"
	}
	if variant == "commit" {
		p.Commit = strings.Repeat("a", 40)
	}
	if variant == "archive" {
		p.ArchiveSHA256 = strings.Repeat("b", 64)
	}
	p.LicenseURL = p.Repository + "/blob/" + p.Commit + "/LICENSE"
	p.LicenseSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte(p.LicenseText)))
	dir := filepath.Join(root, "engine", "custom_components", p.Domain)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		".seenzus-gateway-install.json": b,
		".seenzus-gateway-license":      []byte(p.LicenseText),
		"manifest.json":                 []byte(`{"domain":"midea_auto_cloud","version":"0.4.24"}`),
	}
	if variant == "pending" {
		files[".seenzus-gateway-activation-pending"] = nil
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRemoteServerEnumIsFieldScoped(t *testing.T) {
	domain := "midea_auto_cloud"
	m := &Manager{root: t.TempDir()}
	installEnumFixture(t, m.root, "")
	for _, tc := range []struct {
		kind   string
		public bool
	}{
		{"schema", true}, {"cross-domain", false}, {"other-step", false}, {"changed", false},
		{"ordinary-form", false}, {"preset-echo", false},
		{"alternate", false}, {"space", false}, {"extra", false}, {"missing", false}, {"wrong-id", false},
		{"swap", false}, {"wrong-default", false}, {"absent", false}, {"commit", false}, {"archive", false},
		{"repository", false}, {"pending", false}, {"different-key", false}, {"string-id", false}, {"no-default", false}, {"reflected", false},
		{"private-translation", false}, {"pin", false}, {"no-credentials", false}, {"selector", false}, {"no-label", false},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			manager := m
			d, stepID := domain, "user"
			if tc.kind == "cross-domain" {
				d = "example"
			}
			if tc.kind == "other-step" {
				stepID = "other"
			}
			p := "component." + d + ".config.step." + stepID + "."
			first := []any{float64(1), "MSmartHome"}
			row := object{"name": "server", "type": "select", "options": []any{first, []any{float64(2), "美的美居"}}, "default": float64(2)}
			res := map[string]string{p + "description": "登录并保存你的兰花用户名及密码", p + "data.server": "兰花", p + "data.extra": "兰花"}
			alt := map[string]string{}
			rows := []object{row, {"name": "extra", "type": "string"}, {"name": "account", "type": "string"}, {"name": "password", "type": "string"}}
			opts := row["options"].([]any)
			switch tc.kind {
			case "ordinary-form":
				res = map[string]string{p + "data.server": "区域"}
			case "preset-echo":
				rows[3]["suggested_value"] = "服务器"
			case "absent", "repository", "commit", "archive", "pending":
				manager = &Manager{root: t.TempDir()}
				if tc.kind != "absent" {
					installEnumFixture(t, manager.root, tc.kind)
				}
			case "changed", "alternate":
				first[1] = "BlueOrchid"
				labels := res
				if tc.kind == "alternate" {
					labels = alt
				}
				labels[p+"data.password"] = "Password BlueOrchid"
			case "space":
				first[1] = " MSmartHome"
			case "extra":
				row["options"] = append(opts, []any{float64(3), "ExtraChoice"})
			case "missing":
				row["options"] = opts[1:]
			case "wrong-id":
				first[0] = float64(3)
			case "swap":
				opts[0], opts[1] = opts[1], opts[0]
			case "wrong-default":
				row["default"] = float64(1)
			case "different-key":
				row["name"] = "device_id"
			case "string-id":
				first[0] = "1"
			case "no-default":
				delete(row, "default")
			case "reflected":
				first[1] = "兰花"
			case "private-translation":
				alt[p+"data_description.server"] = "PIN"
			case "pin":
				alt[p+"title"] = "Login PIN: 7298"
			case "no-credentials":
				rows = rows[:2]
			case "selector":
				rows[0] = object{"name": "server", "default": float64(2), "selector": object{"select": object{"options": row["options"]}}}
			case "no-label":
				first[1] = nil
			}
			s := &session{remote: &remoteSession{}, req: Request{Domain: d, Language: "zh-Hans"}, step: stepID, translations: res, otherLanguage: alt,
				view: View{Fields: remoteFields(rows)}}
			manager.describeForm(s, &s.view, rows)
			step := s.remoteForm()
			if tc.kind == "preset-echo" {
				if step != nil {
					t.Fatal("reviewed caption echoed a private preset")
				}
				return
			}
			assertHidden(t, step, "兰花", "7298", "BlueOrchid", "ExtraChoice")
			fs := step["fields"].([]object)
			if tc.kind == "ordinary-form" {
				if fs[0]["label"] != "区域" || s.view.Fields[0].publicEnum != nil {
					t.Fatal("private caption applied to ordinary form")
				}
				return
			}
			if fs[1]["secret"] != true || fs[0]["secret"] != !tc.public {
				t.Fatal("wrong visibility")
			}
			if tc.public {
				val, ok := remoteValue(fs[0], s.view.Fields[0], "choice-1")
				data := object{"server": val}
				if !ok || !allowedFields(s.view.Fields[:1], data) || data["server"] != float64(2) {
					t.Fatal("lost typed value")
				}
				if fs[0]["name"] != "server" || fs[0]["label"] != "服务器" || fs[0]["default"] != "choice-1" {
					t.Fatal("lost schema enum")
				}
			} else {
				assertHidden(t, step, "服务器", "MSmartHome", "美的美居")
			}
		})
	}
}

func TestRemoteLoginProjection(t *testing.T) {
	for _, lang := range []string{"zh-Hans", "en"} {
		t.Run(lang, func(t *testing.T) {
			m := remoteFixtureForDomain(t, "midea_auto_cloud", func(object) (any, error) {
				return object{"type": "form", "flow_id": "fixture", "step_id": "user", "fields": []object{
					{"name": "account", "type": "string", "default": "hidden-user"},
					{"name": "password", "type": "string", "default": "hidden-pass"},
					{"name": "server", "type": "select", "default": 2, "options": []any{[]any{1, "MSmartHome"}, []any{2, "美的美居"}}},
				}}, nil
			})
			m.DefaultLanguage = lang
			const p = "component.midea_auto_cloud.config.step.user."
			en := map[string]string{p + "title": "Login", p + "description": "Login and save storage your Midea account", p + "data.account": "Account", p + "data.password": "Password"}
			zh := map[string]string{p + "title": "登录", p + "description": "登录并保存你的美的用户名及密码", p + "data.account": "用户名", p + "data.password": "密码",
				"component.midea_auto_cloud.config.error.account_invalid": "登录美的云服务器失败，是否已修改过密码",
				"component.midea_auto_cloud.config.error.login_failed":    "无法登录到选择的美的云服务器，请检查用户名或密码",
			}
			if lang == "en" {
				zh, en = en, zh
			}
			m.Translations = func(context.Context, string, string) engine.ConfigText {
				return engine.ConfigText{Labels: zh, Alternate: en}
			}
			installEnumFixture(t, m.root, "")
			if _, err := m.RemoteAuth(t.Context(), t.Context(), "start", "fixture", object{"owner": "fixture", "domain": "midea_auto_cloud"}); err != nil {
				t.Fatal(err)
			}
			v := awaitRemote(t, m, "form")
			checkRemoteSnapshot(t, v, "hidden-user", "hidden-pass", "字段 3", "Field 3")
			step := mapAt(v["step"])
			fs := step["fields"].([]object)
			if step["description"] != nil || fs[0]["label"] != zh[p+"data.account"] || fs[1]["label"] != zh[p+"data.password"] || fs[1]["type"] != "password" || fs[1]["secret"] != true {
				t.Fatal("credential protection")
			}
			f := fs[2]
			wantLabel := "server"
			if lang == "zh-Hans" {
				wantLabel = "服务器"
			}
			if f["name"] != "server" || f["label"] != wantLabel || f["secret"] != false || f["default"] != "choice-1" || !reflect.DeepEqual(f["options"], []object{{"id": "choice-0", "name": "MSmartHome"}, {"id": "choice-1", "name": "美的美居"}}) {
				t.Fatal("lost public enum", f)
			}
		})
	}
}

func TestRemoteLoginInstructions(t *testing.T) {
	for _, text := range []string{"Log in and save your username and password", "登录并保存你的用户名及密码"} {
		if !loginInstruction(text) {
			t.Fatal("rejected fixed instruction")
		}
	}
	for _, text := range []string{"Sign in with your Example account", "登录并保存你的示例用户名及密码"} {
		if loginInstruction(text) {
			t.Fatal("variable instruction released form")
		}
	}
}

func TestRemotePrivateLoginSiblings(t *testing.T) {
	const p = "component.example.config.step.user."
	for _, key := range []string{"title", "description"} {
		for _, source := range []string{"shown", "current", "alternate"} {
			for _, note := range []string{"Login with password Blue Orchid", "Login and save your Orchid account", "登录并保存你的兰花用户名及密码", "Login with {password}"} {
				s := &session{remote: &remoteSession{}, req: Request{Domain: "example"}, step: "user",
					translations: map[string]string{}, otherLanguage: map[string]string{},
					view: View{Fields: []Field{
						{Name: "entry", Type: "text", Label: "Blue Orchid"},
						{Name: "mode", Type: "select", Options: []Option{{Value: "one", Label: "Blue Orchid 兰花"}}, Default: "one"},
					}}}
				switch source {
				case "shown":
					if key == "title" {
						s.view.Title = note
					} else {
						s.view.Description = note
					}
				case "current":
					s.translations[p+key] = note
				case "alternate":
					s.otherLanguage[p+key] = note
				}
				step := s.remoteForm()
				if step == nil {
					t.Fatal("missing form")
				}
				assertHidden(t, step, "Orchid", "兰花")
				for _, f := range step["fields"].([]object) {
					if f["secret"] != true || f["default"] != nil {
						t.Fatalf("unmasked %s %s", source, key)
					}
				}
			}
		}
	}
}

func TestRemoteInitialPresetEcho(t *testing.T) {
	for _, key := range []string{"default", "suggested_value"} {
		for _, where := range []string{"label", "option", "translation"} {
			rows := []object{
				{"name": "password", "type": "string", key: "Blue Orchid"},
				{"name": "mode", "selector": object{"select": object{"translation_key": "mode", "options": []any{object{"value": "auto eco", "label": "Eco"}}}}},
			}
			s := &session{remote: &remoteSession{}, step: "user", req: Request{Domain: "example"}, translations: map[string]string{}, view: View{Description: "Login with your password", Fields: remoteFields(rows)}}
			if !s.rememberPresets(rows, s.view) {
				t.Fatal("guard rejected fixture")
			}
			switch where {
			case "label":
				s.view.Fields[1].Label = "Blue Orchid"
			case "option":
				s.view.Fields[1].Options[0].Label = "Blue Orchid"
			case "translation":
				s.translations["component.example.selector.mode.options.auto eco"] = "Blue Orchid"
			}
			if s.remoteForm() != nil {
				t.Fatalf("reflected %s through %s", key, where)
			}
		}
	}
}

func TestRemoteStringOptionTranslation(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{"auto eco", "Translated"}, {"节能 模式", "Translated"}, {"auto\neco", "Eco"}, {strings.Repeat("x", 513), "Eco"},
	} {
		s := &session{remote: &remoteSession{}, req: Request{Domain: "example"}, translations: map[string]string{
			"component.example.selector.mode.options." + tc.value: "Translated",
		}, view: View{Fields: remoteFields([]object{{"name": "mode", "selector": object{"select": object{
			"translation_key": "mode", "options": []any{object{"value": tc.value, "label": "Eco"}},
		}}}})}}
		f := s.remoteForm()["fields"].([]object)[0]
		if f["options"].([]object)[0]["name"] != tc.want {
			t.Fatalf("bad option for %q", tc.value)
		}
		if raw, ok := remoteValue(f, s.view.Fields[0], "choice-0"); !ok || raw != tc.value {
			t.Fatal("lost original value")
		}
	}
}

func TestRemoteSelectorCaptions(t *testing.T) {
	m := remoteFixture(t, func(object) (any, error) {
		return object{"type": "form", "flow_id": "fixture", "step_id": "user", "fields": []object{
			{"name": "some_mode", "selector": object{"select": object{"translation_key": "mode", "options": []any{object{"value": "first", "label": "One"}, object{"value": "second", "label": "Two"}, "third"}}}},
			{"name": "entity_id", "type": "select", "options": []any{"switch.hidden"}},
			{"name": "device_id", "type": "select", "options": []any{"internal-unit"}},
			{"name": "home_id", "type": "select", "options": []any{"internal-home"}},
			{"name": "entry", "selector": object{"text": object{"type": "password"}}, "default": "hidden-pass"},
			{"name": "other", "type": "select", "options": []any{"hidden-choice"}},
		}}, nil
	})
	const p = "component.midea."
	m.Translations = func(context.Context, string, string) engine.ConfigText {
		return engine.ConfigText{Labels: map[string]string{
			p + "config.step.user.description":    "Login with your password",
			p + "config.step.user.data.some_mode": "Mode",
			p + "selector.mode.options.first":     "Translated",
		}, Alternate: map[string]string{p + "selector.mode.options.third": "PIN: 7654", p + "config.step.user.data_description.other": "Password"}}
	}
	remoteCall(t, m, "start", nil, nil, true)
	v := awaitRemote(t, m, "form")
	checkRemoteSnapshot(t, v, "switch.hidden", "internal-unit", "internal-home", "hidden-pass", "hidden-choice", "7654", "third")
	fs := mapAt(v["step"])["fields"].([]object)
	os := fs[0]["options"].([]object)
	if fs[0]["label"] != "Mode" || os[0]["name"] != "Translated" || os[1]["name"] != "Two" || fs[4]["type"] != "password" || fs[5]["secret"] != true {
		t.Fatal("unsafe selector projection")
	}
}

func TestRemoteSelectorTranslationEcho(t *testing.T) {
	r := &remoteSession{}
	if !r.remember(object{"kind": "credentials"}, object{"password": "Orchid"}, nil) {
		t.Fatal("missing input guard")
	}
	s := &session{remote: r, req: Request{Domain: "example"}, translations: map[string]string{
		"component.example.selector.mode.options.first": "Mode Orchid",
	}, view: View{Fields: remoteFields([]object{
		{"name": "some_mode", "selector": object{"select": object{"translation_key": "mode", "options": []any{"first"}}}},
	})}}
	if s.remoteForm() != nil {
		t.Fatal("translated option reflected earlier input")
	}
}

func TestRemoteSensitiveHeading(t *testing.T) {
	for _, key := range []string{"title", "description"} {
		m := remoteFixture(t, func(object) (any, error) {
			return object{"type": "form", "step_id": "login", "flow_id": "fixture", "fields": []object{
				{"name": "code", "type": "integer", "default": 1234}, {"name": "value", "type": "integer", "default": 4567}, {"name": "entry", "type": "string"},
			}}, nil
		})
		m.Translations = func(context.Context, string, string) engine.ConfigText {
			return engine.ConfigText{Labels: map[string]string{"component.midea.config.step.login." + key: "PIN: 7138"}}
		}
		remoteCall(t, m, "start", nil, nil, true)
		v := awaitRemote(t, m, "form")
		checkRemoteSnapshot(t, v, "7138")
		if mapAt(v["step"])[key] != nil {
			t.Fatal("sensitive heading published")
		}
		for i, f := range mapAt(v["step"])["fields"].([]object) {
			if _, ok := f["default"]; ok || f["secret"] != true || i == 2 && f["type"] != "password" {
				t.Fatal("sensitive heading not applied")
			}
		}
	}
}
