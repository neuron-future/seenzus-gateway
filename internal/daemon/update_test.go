package daemon

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/access"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestUpdateControlBoundary(t *testing.T) {
	s, auth := entryFixture(t)
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	call := func(path, token string, restrict bool, args map[string]any) *httptest.ResponseRecorder {
		r := entryReq(localOrigin, "/v1/"+path, args, false)
		r.Header.Set("Authorization", "Bearer "+token)
		if restrict {
			r.Header.Set("X-seenzus-gateway-Read-Only", "1")
		}
		return entryResponse(s, r)
	}
	for _, action := range []string{"apply", "rollback", "check", "config", "dismiss"} {
		path := "update/" + action
		// An invalid URL must never reach the updater, even if the caller is an administrator.
		args := map[string]any{"manifest_url": "https://example.invalid"}
		if call(path, auth.Read, false, args).Code != 403 || call(path, auth.Admin, true, args).Code != 403 || call(path, auth.Admin, false, args).Code != 400 {
			t.Fatalf("%s must authorize, then reject URL injection", path)
		}
		if _, err := s.clientCall(t.Context(), principal{"local-admin", access.Admin}, localOrigin, "mcp", "update", action, args); err == nil {
			t.Fatal("MCP write admitted", path)
		}
	}
	engineArgs := map[string]any{"engine": true, "engine_version": "2026.12.2"}
	if call("update/apply", auth.Admin, false, engineArgs).Code != 409 {
		t.Fatal("engine confirmation bypass or invalid contract")
	}
	engineArgs["engine_image"] = "arbitrary"
	if call("update/apply", auth.Admin, false, engineArgs).Code != 400 {
		t.Fatal("accepted image injection")
	}
	for _, action := range []string{"apply", "rollback"} {
		if w := call("update/"+action, auth.Admin, false, map[string]any{}); w.Code != 409 {
			t.Errorf("%s must require confirmation: HTTP %d", action, w.Code)
		}
	}
	for _, args := range []map[string]any{{"enabled": "false"}, {"channel": "nightly"}, {"check_interval_minutes": 15.1}, {"auto_apply": nil}} {
		if w := call("update/config", auth.Admin, false, args); w.Code != 400 {
			t.Errorf("accepted %v", args)
		}
	}
	if w := call("update/config", auth.Admin, false, map[string]any{"enabled": false, "channel": "beta", "check_interval_minutes": 15, "auto_download": false}); w.Code != 200 {
		t.Fatalf("admin config HTTP %d: %s", w.Code, w.Body.String())
	}
	cfg, err := config.Load(s.root)
	if err != nil || cfg.Update.Enabled || cfg.Update.Channel != "beta" || cfg.Update.AutoDownload || cfg.Update.CheckIntervalMinutes != 15 {
		t.Fatal("update policy not persisted", err)
	}
	if w := call("update/status", auth.Read, false, map[string]any{}); w.Code != 200 {
		t.Fatalf("reader status HTTP %d", w.Code)
	}
	var wire struct{ Data map[string]map[string]any }
	w := call("gateway/status", auth.Read, false, map[string]any{"section": "update"})
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &wire) != nil || len(wire.Data) != 1 || wire.Data["update"]["current_version"] != config.BuildVersion || wire.Data["update"]["channel"] != "beta" {
		t.Fatalf("unexpected gateway section: %s", w.Body.String())
	}
	if _, hasHash := wire.Data["update"]["staged_sha256"]; hasHash {
		t.Fatal("full status included in gateway summary")
	}
	s.readOnly = true
	if w := call("update/config", auth.Admin, false, map[string]any{"enabled": true}); w.Code != 403 {
		t.Fatal("read-only daemon allowed writes")
	}
}

func TestUpdateBrowserAndMCPProjection(t *testing.T) {
	s, auth := entryFixture(t)
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	for _, token := range []string{auth.Read, auth.Admin} {
		login := entryResponse(s, entryReq(localOrigin, "/api/web/login", map[string]string{"token": token}, true))
		proof := entryData(t, login)["proof"]
		for _, action := range []string{"status", "apply", "rollback", "check", "config", "dismiss"} {
			args := map[string]any{}
			if action == "apply" {
				args = map[string]any{"yes": true, "engine": true, "engine_version": "2026.12.2"}
			}
			if action == "check" {
				args["url"] = "https://example.invalid"
			}
			r := entryReq(localOrigin, "/api/web/command", map[string]any{"group": "update", "action": action, "args": args}, true)
			r.AddCookie(login.Result().Cookies()[0])
			r.Header.Set("X-seenzus-gateway-Session-Proof", proof)
			if token == auth.Admin {
				r.Header.Set("X-seenzus-gateway-Read-Only", "1")
			}
			want := 403
			if action == "status" {
				want = 200
			}
			if w := entryResponse(s, r); w.Code != want {
				t.Errorf("read-only browser %s HTTP %d, want %d", action, w.Code, want)
			}
		}
	}
	p := principal{"reader", access.ReadOnly}
	v, err := s.clientCall(t.Context(), p, localOrigin, "mcp", "gateway", "status", map[string]any{"section": "update"})
	if err != nil {
		t.Fatal(err)
	}
	summary := v.(map[string]any)["update"].(map[string]any)
	if summary["current_version"] != config.BuildVersion || summary["update_available"] != false {
		t.Fatal("bad update summary", summary)
	}
	for key := range summary {
		switch key {
		case "current_version", "latest_version", "state", "mode", "update_available":
		default:
			t.Errorf("MCP exposed %s", key)
		}
	}
	if _, err := s.clientCall(t.Context(), principal{"admin", access.Admin}, localOrigin, "mcp", "update", "config", map[string]any{"enabled": false}); err == nil {
		t.Fatal("MCP may not change update policy")
	}
}

func TestUpdatePublicHealth(t *testing.T) {
	s, _ := entryFixture(t)
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	path := localOrigin + "/api/v1/health"
	w := entryResponse(s, httptest.NewRequest("GET", path, nil))
	var health map[string]any
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &health) != nil || len(health) != 2 || health["ready"] != false || health["version"] != config.BuildVersion {
		t.Fatalf("unexpected health HTTP %d: %s", w.Code, w.Body.String())
	}
	s.startupReady.Store(true)
	w = entryResponse(s, httptest.NewRequest("GET", path, nil))
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &health) != nil || health["ready"] != true {
		t.Fatal("not ready after startup")
	}
	cross := httptest.NewRequest("GET", path, nil)
	cross.Header.Set("Origin", "https://example.invalid")
	if entryResponse(s, cross).Code != 403 || entryResponse(s, httptest.NewRequest("POST", path, nil)).Code != 405 {
		t.Fatal("unexpected health access")
	}
}
