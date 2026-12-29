package daemon

import (
	"encoding/json"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/connector/seenzus"
	"github.com/neuron-future/seenzus-gateway/internal/control"
)

func TestForceUnbindAuthorization(t *testing.T) {
	s, auth := entryFixture(t)
	s.connector = seenzus.New(s.root, nil)
	if _, err := s.connector.Do(t.Context(), "bind", map[string]any{
		"manual": true, "broker": "mqtt://127.0.0.1:1", "bridge_id": "fixture",
	}); err != nil {
		t.Fatal(err)
	}
	check := func(bound bool) {
		t.Helper()
		state, err := s.connector.Do(t.Context(), "status", nil)
		if err != nil || state.(map[string]any)["bound"] != bound || state.(map[string]any)["pending_cleanup"] != false {
			t.Fatal("unexpected binding change")
		}
	}
	unconfirmed := entryReq(localOrigin, "/v1/connector/unbind", map[string]any{"bridge_id": "fixture"}, false)
	unconfirmed.Header.Set("Authorization", "Bearer "+auth.Admin)
	if w := entryResponse(s, unconfirmed); w.Code != 409 || !strings.Contains(w.Body.String(), "confirmation_required") {
		t.Fatal("legacy unbind without confirmation", w.Body)
	}
	check(true)
	for _, tc := range []struct {
		credential, body string
		readOnly         bool
		want             int
	}{
		{"", `{"force":true}`, false, 401},
		{auth.Read, `{"force":true}`, false, 403},
		{auth.Admin, `{"force":true}`, true, 403},
		{auth.Admin, `{"force":"true"}`, false, 400},
		{auth.Admin, `{"force":null}`, false, 400},
		{auth.Admin, `{"force":true,"other":true}`, false, 400},
		{auth.Admin, `{"force":true,"kind":"other"}`, false, 400},
		{auth.Admin, `{"bridge_id":null}`, false, 400},
		{auth.Admin, `{"binding_id":"bad","dry_run":true}`, false, 400},
		{auth.Admin, `{"binding_id":null}`, false, 400},
		{auth.Admin, `{"bridge_id":"fixture","binding_id":"` + strings.Repeat("0", 64) + `","force":true}`, false, 409},
		{auth.Admin, `{"bridge_id":"bad/id","dry_run":true}`, false, 400},
		{auth.Read, `{"bridge_id":"old","force":true}`, false, 403},
		{auth.Admin, `{"bridge_id":"old"}`, false, 409},
		{auth.Admin, `{"bridge_id":"old","force":true}`, false, 409},
		{auth.Admin, `{"force":true,"dry_run":true}`, false, 200},
	} {
		r := httptest.NewRequest("POST", "/v1/connector/unbind", strings.NewReader(tc.body))
		if tc.credential != "" {
			r.Header.Set("Authorization", "Bearer "+tc.credential)
		}
		if tc.readOnly {
			r.Header.Set("X-seenzus-gateway-Read-Only", "1")
		}
		w := entryResponse(s, r)
		if w.Code != tc.want || tc.want == 200 && !strings.Contains(w.Body.String(), `"local_only":true`) {
			t.Fatalf("unexpected response %d, want %d", w.Code, tc.want)
		}
		if tc.want == 409 && !strings.Contains(w.Body.String(), `"code":"binding_changed"`) {
			t.Fatal("wrong binding conflict code")
		}
		check(true)
	}
	status, err := s.connector.Do(seenzus.WithLocalBindingID(t.Context()), "status", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		credential, bridge string
		readOnly           bool
		want               int
	}{{"", "fixture", false, 401}, {auth.Read, "fixture", false, 403}, {auth.Admin, "fixture", true, 403}, {auth.Admin, "old", false, 409}, {auth.Admin, "fixture", false, 200}} {
		r := entryReq(localOrigin, "/api/web/command", map[string]any{
			"group": "connector", "action": "unbind", "args": map[string]any{"kind": "seenzus", "yes": true, "force": true, "bridge_id": tc.bridge, "binding_id": status.(map[string]any)["binding_id"]},
		}, true)
		if tc.credential != "" {
			login := entryResponse(s, entryReq(localOrigin, "/api/web/login", map[string]string{"token": tc.credential}, true))
			r.Header.Set("X-seenzus-gateway-Session-Proof", entryData(t, login)["proof"])
			r.AddCookie(login.Result().Cookies()[0])
		}
		if tc.readOnly {
			r.Header.Set("X-seenzus-gateway-Read-Only", "1")
		}
		if got := entryResponse(s, r).Code; got != tc.want {
			t.Fatalf("web returned %d, want %d", got, tc.want)
		}
		check(tc.want != 200)
	}
}

func TestWebBindingIDRequiresLocalAdmin(t *testing.T) {
	s, auth := entryFixture(t)
	s.connector = seenzus.New(s.root, nil)
	if _, err := s.connector.Do(t.Context(), "bind", map[string]any{
		"manual": true, "broker": "mqtt://127.0.0.1:1", "bridge_id": "fixture",
	}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"admin", "read", "header", "readonly", "forwarded", "public", "callback"} {
		t.Run(kind, func(t *testing.T) {
			token := auth.Admin
			if kind == "read" {
				token = auth.Read
			}
			s.readOnly = kind == "readonly"
			s.publicURL, s.callbackURL = "", ""
			if kind == "public" {
				s.publicURL = "https://example.invalid"
			}
			if kind == "callback" {
				s.callbackURL = "https://example.invalid"
			}
			web := webReader(t, s, token)
			for _, group := range []string{"gateway", "connector"} {
				args := map[string]any{}
				if group == "gateway" {
					args["section"] = "connectors"
				}
				r := web("command", map[string]any{"group": group, "action": "status", "args": args})
				if kind == "header" {
					r.Header.Set("X-seenzus-gateway-Read-Only", "1")
				}
				if kind == "forwarded" {
					r.Header.Set("Forwarded", "for=127.0.0.1")
				}
				w := entryResponse(s, r)
				var reply struct{ Data map[string]any }
				if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
					t.Fatalf("%s status failed: %d", group, w.Code)
				}
				v := reply.Data
				if group == "gateway" {
					v = v["connector"].(map[string]any)
				}
				if v["bridge_id"] != "fixture" || v["bound"] != true || v["mqtt_diagnostics"] != nil {
					t.Fatal("unexpected connector status")
				}
				id, found := v["binding_id"]
				if found != (kind == "admin") || found && !control.ValidUnbindOption("binding_id", id) {
					t.Errorf("%s binding_id present = %t", group, found)
				}
			}
		})
	}
}

func TestWebUnbindReusedBridgeID(t *testing.T) {
	for _, origin := range []string{localOrigin, "http://127.0.0.2:9792"} {
		t.Run(origin, func(t *testing.T) { testWebUnbind(t, origin) })
	}
}

func testWebUnbind(t *testing.T, origin string) {
	s, auth := entryFixture(t)
	s.connector = seenzus.New(s.root, nil)
	broker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close()
	go func() {
		if peer, err := broker.Accept(); err == nil {
			peer.Close() // leave the first retirement pending
		}
	}()
	const bridge = "fixture-reused"
	bind := func(topic string) {
		t.Helper()
		out, err := s.connector.Do(t.Context(), "bind", map[string]any{
			"manual": true, "broker": "mqtt://" + broker.Addr().String(), "bridge_id": bridge, "topic_root": topic,
		})
		if err != nil || out.(map[string]any)["binding_id"] != nil {
			t.Fatal("unexpected manual bind response")
		}
	}
	login := entryResponse(s, entryReq(origin, "/api/web/login", map[string]string{"token": auth.Admin}, true))
	proof := entryData(t, login)["proof"]
	cookie := login.Result().Cookies()[0]
	command := func(group, action string, args map[string]any, want int) map[string]any {
		t.Helper()
		r := entryReq(origin, "/api/web/command", map[string]any{"group": group, "action": action, "args": args}, true)
		r.Header.Set("X-seenzus-gateway-Session-Proof", proof)
		r.AddCookie(cookie)
		w := entryResponse(s, r)
		var reply struct {
			Data  map[string]any
			Error *control.Problem
		}
		if w.Code != want || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
			t.Fatalf("%s returned %d, want %d", action, w.Code, want)
		}
		if want == 409 && (reply.Error == nil || reply.Error.Code != "binding_changed") {
			t.Fatal("expected binding_changed")
		}
		return reply.Data
	}
	status := func(topic string, retiring bool) string {
		t.Helper()
		v := command("gateway", "status", map[string]any{"section": "connectors"}, 200)["connector"].(map[string]any)
		if v["bound"] != true || v["bridge_id"] != bridge || v["topic_root"] != topic || v["pending_cleanup"] != retiring ||
			v["mqtt_diagnostics"] != nil || !control.ValidUnbindOption("binding_id", v["binding_id"]) {
			t.Fatal("unexpected local dashboard status")
		}
		return v["binding_id"].(string)
	}
	unbind := func(id string, force bool, want int) {
		t.Helper()
		args := map[string]any{"kind": "seenzus", "yes": true, "bridge_id": bridge, "force": force}
		if id != "" {
			args["binding_id"] = id
		}
		command("connector", "unbind", args, want)
	}
	bind("old")
	old := status("old", false)
	unbind(old, false, 503)
	if status("old", true) != old {
		t.Fatal("retirement changed the identity")
	}
	unbind(old, true, 200)
	bind("new")
	current := status("new", false)
	if old == current {
		t.Fatal("manual replacement reused old identity")
	}
	unbind(old, false, 409)
	unbind(old, true, 409)
	unbind("", true, 409)
	if status("new", false) != current {
		t.Fatal("stale submission changed replacement")
	}
	unbind(current, true, 200)
}

func TestHTTPAuthorizationAndInput(t *testing.T) {
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: "127.0.0.1:9792", EnginePort: 8123, BrokerPort: 1883}); err != nil {
		t.Fatal(err)
	}
	var auth config.Auth
	if err := config.ReadPrivate(root, "daemon.json", &auth); err != nil {
		t.Fatal(err)
	}
	s := Server{root: root}
	for _, tc := range []struct {
		method, path, token, body string
		http                      int
	}{
		{"POST", "/v1/up", "", "{}", 401},
		{"POST", "/v1/up", auth.Read, `{"dry_run":true}`, 403},
		{"POST", "/v1/up", auth.Admin, `{"dry_run":true}`, 200},
		{"GET", "/v1/up", auth.Admin, "", 405},
		{"GET", "/v1/target/list", auth.Admin, "", 404},
		{"GET", "/v1/backup/list", auth.Read, "", 200},
		{"POST", "/v1/backup/restore", auth.Admin, "{}", 400},
		{"POST", "/v1/backup/list", auth.Admin, "{} {}", 400},
		{"POST", "/v1/backup/list", auth.Admin, "null", 400},
		{"POST", "/v1/backup/list?q=1", auth.Admin, "{}", 400},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.token != "" {
			r.Header.Set("Authorization", "Bearer "+tc.token)
		}
		w := httptest.NewRecorder()
		s.templates = filepath.Join(root, "deploy")
		s.ServeHTTP(w, r)
		if w.Code != tc.http {
			t.Errorf("%s %s got %d expected %d", tc.method, tc.path, w.Code, tc.http)
		}
		var res control.Envelope
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.OK != (tc.http == 200) {
			t.Fatal("invalid envelope")
		}
		if strings.Contains(w.Body.String(), auth.Admin) || strings.Contains(w.Body.String(), auth.Read) {
			t.Fatal("credential exposed")
		}
	}
}
