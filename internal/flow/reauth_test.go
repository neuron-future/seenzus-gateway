package flow

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func TestSuccessiveReauthRequestsOwnTheirPendingFlows(t *testing.T) {
	const entry = "same-account"
	var mu sync.Mutex
	pending := "first-login"
	posts := map[string]int{}
	newPending := func(id string) { mu.Lock(); pending = id; mu.Unlock() }
	ws := websocket.Upgrader{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/api/websocket" {
			c, e := ws.Upgrade(w, r, nil)
			if e != nil {
				return
			}
			defer c.Close()
			var cmd map[string]any
			if c.WriteJSON(map[string]string{"type": "auth_required"}) != nil || c.ReadJSON(&cmd) != nil || cmd["access_token"] != "fixture" {
				return
			}
			if c.WriteJSON(map[string]string{"type": "auth_ok"}) != nil || c.ReadJSON(&cmd) != nil {
				return
			}
			rows := []map[string]any{}
			switch cmd["type"] {
			case "config_entries/get":
				rows = append(rows, map[string]any{"entry_id": entry, "domain": "fixture", "state": "loaded"})
			case "config_entries/flow/progress":
				if pending != "" {
					rows = append(rows, map[string]any{"flow_id": pending, "handler": "fixture", "context": map[string]string{"source": "reauth", "entry_id": entry}})
				}
			default:
				t.Error("unexpected websocket command")
			}
			c.WriteJSON(map[string]any{"id": cmd["id"], "type": "result", "success": true, "result": rows})
			return
		}
		id := strings.TrimPrefix(r.URL.Path, path+"/")
		if pending == "" || id != pending {
			http.NotFound(w, r)
			return
		}
		result := map[string]any{"flow_id": id, "type": "form", "step_id": "login"}
		if r.Method == "POST" {
			posts[id]++
			pending = ""
			result["type"] = "abort"
			result["reason"] = "reauth_successful"
			if id == "denied-login" {
				result["reason"] = "user_cancelled"
			}
		}
		json.NewEncoder(w).Encode(result)
	}))
	defer api.Close()
	root := t.TempDir()
	if err := config.WritePrivate(root, "engine.json", map[string]string{"token": "fixture"}); err != nil {
		t.Fatal(err)
	}
	// The earlier schema has only an account key and no request provenance.
	old := sessions{"reauth/" + entry: {FlowID: "prior", Domain: "fixture", EntryID: entry, Completed: true}}
	if err := config.WritePrivate(root, "flows.json", old); err != nil {
		t.Fatal(err)
	}
	port := api.Listener.Addr().(*net.TCPAddr).Port
	c := engine.New(root, "", port, 0)
	call := func(ctx context.Context, key, id string, send bool, want string) map[string]any {
		t.Helper()
		a := map[string]any{"id": entry}
		if key != "" {
			a["request_id"] = key
		}
		if id != "" {
			a["flow_id"] = id
		}
		if send {
			a["data"] = map[string]any{"answer": "synthetic"}
			a["step"] = "login"
		}
		out, err := Run(ctx, c, "reauth", a)
		var fault *config.Fault
		if want == "" && err != nil || want != "" && (!errors.As(err, &fault) || fault.Code != want) {
			t.Fatalf("request %s: unexpected result %v, want %s", key, err, want)
		}
		return obj(out)
	}
	ctx := t.Context()
	if v := call(ctx, "A", "", false, "flow_input_required"); v["flow_id"] != "first-login" {
		t.Fatal("previous completed record masked first form")
	}
	call(ctx, "A", "", false, "flow_input_required")
	call(ctx, "B", "", false, "reauth_busy")
	call(ctx, "B", "first-login", true, "invalid_flow_arguments")
	call(ctx, "", "", false, "reauth_busy")
	if v := call(ctx, "A", "first-login", true, ""); v["state"] != "loaded" {
		t.Fatal("first request did not finish")
	}
	c = engine.New(root, "", port, 0)
	call(ctx, "A", "", true, "")
	call(ctx, "B", "", false, "reauth_not_pending")
	newPending("second-login")
	if v := call(ctx, "B", "", false, "flow_input_required"); v["flow_id"] != "second-login" {
		t.Fatal("same account did not receive second form")
	}
	call(ctx, "A", "", true, "")
	call(ctx, "A", "second-login", true, "invalid_flow_arguments")
	call(ctx, "B", "second-login", true, "")
	call(ctx, "B", "", true, "")
	// Unkeyed M1 operations still claim, explicitly resume, and finish a fresh
	// upstream flow despite both keyed completion records and the legacy record.
	newPending("legacy-login")
	if v := call(ctx, "", "", false, "flow_input_required"); v["flow_id"] != "legacy-login" {
		t.Fatal("unkeyed caller lost new pending flow")
	}
	call(ctx, "", "legacy-login", true, "")
	call(ctx, "", "legacy-login", true, "")
	newPending("browser-login")
	first := BrowserReauth(ctx, entry, "browser-A")
	call(first, "browser-A", "", false, "flow_input_required")
	call(ctx, "regular", "", false, "reauth_busy")
	// The manager has ended A before issuing B. A late replay cannot submit
	// through the relinquished owner, even with its old upstream flow ID.
	second := BrowserReauth(ctx, entry, "browser-B")
	call(second, "browser-B", "", false, "flow_input_required")
	call(first, "browser-A", "browser-login", true, "flow_expired")
	call(second, "browser-B", "browser-login", true, "")
	newPending("denied-login")
	call(ctx, "denied", "", true, "flow_aborted")
	newPending("future-login")
	call(ctx, "denied", "", true, "flow_expired")
	call(ctx, "new-request", "", true, "")
	mu.Lock()
	defer mu.Unlock()
	for _, id := range []string{"first-login", "second-login", "legacy-login", "browser-login", "denied-login", "future-login"} {
		if posts[id] != 1 {
			t.Fatalf("%s received %d submissions", id, posts[id])
		}
	}
}
