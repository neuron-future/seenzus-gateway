package flow

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/neuron-future/seenzus-gateway/internal/availability"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

// A gateway that connected the account before an upgrade keeps managing it
// with the switch off. Only new connections are refused.
func TestDeferredEntryStaysManageable(t *testing.T) {
	for _, domain := range []string{"xiaomi_home", "xiaomi_miio"} {
		t.Run(domain, func(t *testing.T) {
			removed, created, reauthorized := false, false, false
			up := websocket.Upgrader{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/api/websocket":
					ws, err := up.Upgrade(w, r, nil)
					if err != nil {
						return
					}
					defer ws.Close()
					var cmd map[string]any
					ws.WriteJSON(map[string]string{"type": "auth_required"})
					ws.ReadJSON(&cmd)
					ws.WriteJSON(map[string]string{"type": "auth_ok"})
					if ws.ReadJSON(&cmd) != nil {
						return
					}
					result := []map[string]any{}
					if cmd["type"] == "config_entries/get" {
						result = append(result, map[string]any{"entry_id": "existing", "domain": domain, "title": "Home", "state": "loaded"})
					} else if cmd["type"] == "config_entries/flow/progress" {
						result = append(result, map[string]any{"flow_id": "renew", "handler": domain, "context": map[string]string{"source": "reauth", "entry_id": "existing"}})
					}
					ws.WriteJSON(map[string]any{"type": "result", "id": 1, "success": true, "result": result})
				case r.Method == "DELETE" && r.URL.Path == "/api/config/config_entries/entry/existing":
					removed = true
					json.NewEncoder(w).Encode(map[string]bool{"require_restart": false})
				case r.Method == "POST" && r.URL.Path == path:
					created = true
					json.NewEncoder(w).Encode(map[string]any{"flow_id": "new", "type": "form", "step_id": "user", "data_schema": []any{}})
				case r.URL.Path == path+"/renew":
					reauthorized = true
					json.NewEncoder(w).Encode(map[string]any{"flow_id": "renew", "type": "form", "step_id": "reauth_confirm", "data_schema": []any{}})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			root := t.TempDir()
			if err := config.Init(root, config.Settings{Listen: "127.0.0.1:9792", EnginePort: 18123, BrokerPort: 1883}); err != nil {
				t.Fatal(err)
			}
			if err := config.WritePrivate(root, "engine.json", map[string]string{"token": "test-token"}); err != nil {
				t.Fatal(err)
			}
			c := engine.New(root, "", srv.Listener.Addr().(*net.TCPAddr).Port, 0)
			code := func(err error) string {
				var fault *config.Fault
				errors.As(err, &fault)
				if fault == nil {
					return ""
				}
				return fault.Code
			}
			rows, err := List(t.Context(), c)
			if err != nil || len(rows) != 1 || rows[0]["domain"] != domain {
				t.Fatal("existing entry not listed", rows, err)
			}
			if code(CheckTrialEntries(t.Context(), c)) != "integration_unavailable" {
				t.Fatal("trial allowed an existing Xiaomi account")
			}
			if _, err = Run(t.Context(), c, "reauth", map[string]any{"id": "existing"}); code(err) != "flow_input_required" || !reauthorized {
				t.Fatal("reauthorization refused", err)
			}
			want := availability.Code
			standard := availability.Check(root, domain) == nil
			if standard {
				want = "invalid_flow_arguments" // Run has no package verifier.
			}
			if _, err = Run(t.Context(), c, "connect", map[string]any{"domain": domain}); code(err) != want || created {
				t.Fatal("new connection accepted", err)
			}
			// A flow left over from the previous version names no domain.
			if err = config.WritePrivate(root, "flows.json", sessions{"connect/" + domain + "/": {FlowID: "old", Domain: domain}}); err != nil {
				t.Fatal(err)
			}
			if _, err = Run(t.Context(), c, "connect", map[string]any{"flow_id": "old"}); code(err) != want || created {
				t.Fatal("pending connection resumed", err)
			}
			settings, err := config.Load(root)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("SEENZUS_GATEWAY_XIAOMI_HOME_TRIAL", "noncommercial:"+settings.InstallID)
			verified := false
			verify := func(context.Context, string) error { verified = true; return nil }
			if standard {
				bad := errors.New("changed package")
				for _, args := range []map[string]any{{"domain": domain}, {"flow_id": "old"}, {"flow_id": "old", "dry_run": true}} {
					_, err = RunWithPackageCheck(t.Context(), c, "connect", args, func(context.Context, string) error { return bad })
					if !errors.Is(err, bad) || created {
						t.Fatal("unverified package reached engine", err)
					}
				}
				if _, err = RunWithPackageCheck(t.Context(), c, "connect", map[string]any{"flow_id": "old", "dry_run": true}, verify); err != nil || !verified || created {
					t.Fatal("verified saved preview", err)
				}
				verified = false
				if _, err = RunWithPackageCheck(t.Context(), c, "connect", map[string]any{"domain": domain, "request_id": "second"}, verify); code(err) != "flow_input_required" || !verified || !created {
					t.Fatal("verified new connection", err)
				}
			} else if _, err = RunWithPackageCheck(t.Context(), c, "connect", map[string]any{"flow_id": "old"}, verify); code(err) != availability.Code || created || verified != (availability.TrialRequested() && domain == availability.XiaomiHome) {
				t.Fatal("trial must check package and reject existing accounts", err, verified)
			}
			if _, err = Run(t.Context(), c, "remove", map[string]any{"id": "existing", "yes": true}); err != nil || !removed {
				t.Fatal("removal refused", err)
			}
		})
	}
}
