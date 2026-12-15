package flow

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func TestResumeFormsBackgroundRedirectAndCompletion(t *testing.T) {
	const secret = "fixture-private-value"
	var mu sync.Mutex
	phase := 0
	starts := 0
	reads := 0
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/api/websocket" {
			ws, e := up.Upgrade(w, r, nil)
			if e != nil {
				return
			}
			defer ws.Close()
			var cmd map[string]any
			ws.WriteJSON(map[string]string{"type": "auth_required"})
			if ws.ReadJSON(&cmd) != nil || cmd["access_token"] != "test-token" {
				return
			}
			ws.WriteJSON(map[string]string{"type": "auth_ok"})
			if ws.ReadJSON(&cmd) != nil {
				return
			}
			result := []map[string]any{}
			if cmd["type"] == "config_entries/get" {
				reads++
				state := "loaded"
				if reads == 1 {
					state = "setup_in_progress"
				}
				result = []map[string]any{{"state": state, "entry_id": "entry1", "domain": "fixture", "data": map[string]any{"token": secret}}}
			} else if cmd["type"] == "config_entries/flow/progress" {
				result = []map[string]any{{"flow_id": "f2", "handler": "fixture", "context": map[string]string{"source": "reauth", "entry_id": "entry1"}}}
			}
			ws.WriteJSON(map[string]any{"type": "result", "id": 1, "success": true, "result": result})
			return
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			w.WriteHeader(401)
			return
		}
		m := map[string]any{"flow_id": "f1"}
		if r.URL.Path == path && r.Method == "POST" {
			starts++
			m["type"] = "form"
			m["step_id"] = "user"
			m["data_schema"] = []map[string]any{{"name": "password", "type": "string", "default": secret}}
		} else if r.URL.Path == path+"/f2" {
			m["flow_id"] = "f2"
			m["type"] = "form"
			m["step_id"] = "login"
			if r.Method == "POST" {
				m["type"] = "abort"
				m["reason"] = "reauth_successful"
			}
		} else if r.URL.Path == path+"/f1" {
			if phase == 0 && r.Method == "POST" {
				var body map[string]string
				json.NewDecoder(r.Body).Decode(&body)
				if body["password"] != secret {
					w.WriteHeader(400)
					w.Write([]byte(secret))
					return
				}
				phase++
			} else if phase == 1 && r.Method == "POST" {
				phase++
			} else if phase >= 2 {
				phase++
			}
			switch phase {
			case 0:
				m["type"] = "form"
				m["step_id"] = "user"
				m["data_schema"] = []map[string]any{{"name": "password", "default": secret}}
			case 1:
				m["type"] = "menu"
				m["step_id"] = "choose"
				m["menu_options"] = []string{"web"}
			case 2:
				m["type"] = "progress"
			case 3:
				m["type"] = "progress_done"
			case 4:
				m["type"] = "external"
				m["url"] = "https://example.invalid/authorize?code=" + secret
			case 5:
				m["type"] = "external_done"
			default:
				m["type"] = "create_entry"
				m["result"] = map[string]any{"entry_id": "entry1", "token": secret}
			}
		} else {
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(m)
	}))
	defer srv.Close()
	root := t.TempDir()
	if err := config.WritePrivate(root, "engine.json", map[string]string{"token": "test-token"}); err != nil {
		t.Fatal(err)
	}
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	c := engine.New(root, "", port, 0)
	call := func(action string, args map[string]any, wantExit int) map[string]any {
		t.Helper()
		out, e := Run(context.Background(), c, action, args)
		var f *config.Fault
		if wantExit == 0 && e != nil || wantExit != 0 && (!errors.As(e, &f) || f.Exit != wantExit) {
			t.Fatalf("%s: want exit %d, got %v", action, wantExit, e)
		}
		b, _ := json.Marshal(out)
		if strings.Contains(string(b), secret) {
			t.Fatal("private input leaked in public result")
		}
		m, _ := out.(map[string]any)
		return m
	}
	first := call("connect", map[string]any{"domain": "fixture", "request_id": "first-account"}, 3)
	if first["type"] != "form" {
		t.Fatal("missing form")
	}
	formFile := first["schema_file"].(string)
	if b, e := os.ReadFile(formFile); e != nil || !strings.Contains(string(b), secret) {
		t.Fatal("full schema missing from private store")
	}
	c = engine.New(root, "", port, 0)
	call("connect", map[string]any{"flow_id": "f1", "step": "stale", "data": map[string]any{}}, 3)
	call("connect", map[string]any{"flow_id": "f1", "step": "user", "data": map[string]any{"password": "invalid"}}, 2)
	menu := call("connect", map[string]any{"flow_id": "f1", "step": "user", "data": map[string]any{"password": secret}}, 3)
	if menu["type"] != "menu" {
		t.Fatal("missing menu")
	}
	auth := call("connect", map[string]any{"flow_id": "f1", "step": "choose", "data": map[string]any{"next_step_id": "web"}}, 3)
	if auth["type"] != "external" {
		t.Fatal("missing external authorization")
	}
	authFile := auth["authorization_file"].(string)
	if b, e := os.ReadFile(authFile); e != nil || !strings.Contains(string(b), secret) {
		t.Fatal("external URL missing from private store")
	}
	ready := call("connect", map[string]any{"flow_id": "f1"}, 0)
	if ready["state"] != "loaded" || ready["entry_id"] != "entry1" {
		t.Fatal("reported success before loaded")
	}
	for _, p := range []string{authFile, formFile} {
		if _, e := os.Stat(p); !errors.Is(e, os.ErrNotExist) {
			t.Fatal("stale authorization material")
		}
	}
	call("connect", map[string]any{"domain": "fixture", "request_id": "first-account"}, 0)
	call("reauth", map[string]any{"id": "entry1", "step": "login", "data": map[string]any{"password": secret}}, 0)
	call("reauth", map[string]any{"id": "different"}, 3)
	call("connect", map[string]any{"domain": "fixture", "request_id": "second-account"}, 3)
	mu.Lock()
	defer mu.Unlock()
	if starts != 2 {
		t.Fatalf("expected two account flow creations, got %d", starts)
	}
}

func TestExpiredKeyRequiresNewRequestAndAbortIsSanitized(t *testing.T) {
	var starts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			w.WriteHeader(404)
			return
		}
		if starts.Add(1) == 1 {
			json.NewEncoder(w).Encode(map[string]any{"flow_id": "expired", "step_id": "login", "type": "form"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"flow_id": "stopped", "type": "abort", "reason": "bad input containing private text"})
	}))
	defer srv.Close()
	c := engine.New(t.TempDir(), "", srv.Listener.Addr().(*net.TCPAddr).Port, 0)
	if e := config.WritePrivate(c.Root, "engine.json", map[string]string{"token": "fixture"}); e != nil {
		t.Fatal(e)
	}
	args := map[string]any{"domain": "fixture", "request_id": "attempt"}
	var fault *config.Fault
	for _, code := range []string{"flow_input_required", "flow_expired", "flow_expired"} {
		_, e := Run(t.Context(), c, "connect", args)
		if !errors.As(e, &fault) || fault.Code != code {
			t.Fatalf("expected %s", code)
		}
	}
	args["request_id"] = "fresh"
	result, e := Run(t.Context(), c, "connect", args)
	m := obj(result)
	if !errors.As(e, &fault) || fault.Code != "flow_aborted" || str(m, "reason") != "" || starts.Load() != 2 {
		t.Fatal("unexpected abort or duplicate submission")
	}
}
