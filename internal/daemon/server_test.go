package daemon

import (
	"encoding/json"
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
	for _, tc := range []struct {
		credential, bridge string
		readOnly           bool
		want               int
	}{{"", "fixture", false, 401}, {auth.Read, "fixture", false, 403}, {auth.Admin, "fixture", true, 403}, {auth.Admin, "old", false, 409}, {auth.Admin, "fixture", false, 200}} {
		r := entryReq(localOrigin, "/api/web/command", map[string]any{
			"group": "connector", "action": "unbind", "args": map[string]any{"kind": "seenzus", "yes": true, "force": true, "bridge_id": tc.bridge},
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
