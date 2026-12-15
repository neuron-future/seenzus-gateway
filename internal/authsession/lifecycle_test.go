package authsession

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

func TestAbortOwnedFlowAndImmediateRetry(t *testing.T) {
	root := t.TempDir()
	var pending atomic.Bool
	var deletes, sequence atomic.Int32
	var m *Manager
	var current atomic.Pointer[session]
	const path = "/api/config/config_entries/flow"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == path:
			if pending.Swap(true) {
				json.NewEncoder(w).Encode(object{"type": "abort", "reason": "already_in_progress"})
				return
			}
			json.NewEncoder(w).Encode(object{"type": "external", "flow_id": "owned" + strconv.Itoa(int(sequence.Add(1))), "url": "https://example.invalid/login"})
		case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, path+"/owned"):
			if !m.mu.TryLock() {
				t.Error("manager locked during abort")
			} else {
				m.mu.Unlock()
			}
			if s := current.Load(); !s.mu.TryLock() {
				t.Error("session locked during abort")
			} else {
				if s.flowID != "" {
					t.Error("retained flow")
				}
				s.mu.Unlock()
			}
			pending.Store(false)
			deletes.Add(1)
			w.WriteHeader(404)
		default:
			t.Error("unexpected request")
			w.WriteHeader(400)
		}
	}))
	defer api.Close()
	if err := config.WritePrivate(root, "engine.json", object{"token": "fixture"}); err != nil {
		t.Fatal(err)
	}
	port := api.Listener.Addr().(*net.TCPAddr).Port
	c := engine.New(root, "", port, 0)
	mode := ""
	m = New(root, port, func(ctx context.Context, g, a string, data object) (any, error) {
		if a != "connect" {
			return []object{}, nil
		}
		if data["flow_id"] != nil {
			if mode == "failed" {
				return nil, errors.New("private-upstream")
			}
			if mode == "completed" {
				return object{"state": "loaded", "entry_id": "linked"}, nil
			}
		}
		return flow.Run(ctx, c, a, data)
	})
	m.Engine = c
	defer m.Close()
	for i, action := range []string{"expired", "failed", "cancel", "completed", "close"} {
		mode = action
		p := start(t, m, Request{Kind: "integration", Domain: "demo"})
		s, _ := m.find(p.SessionID)
		current.Store(s)
		v := submit(t, m, p.SessionID, 1, "start", nil)
		if v.Stage != "oauth" {
			t.Fatalf("attempt %d locked out: %s", i, v.Stage)
		}
		switch action {
		case "expired":
			m.expire(s)
		case "failed", "completed":
			v = submit(t, m, p.SessionID, v.Revision, "refresh", nil)
			if v.Stage != action {
				t.Fatal(v.Stage)
			}
			if action == "completed" {
				pending.Store(false)
				m.expire(s)
				if deletes.Load() != 3 {
					t.Fatal("aborted completed flow")
				}
				continue
			}
		case "cancel":
			submit(t, m, p.SessionID, v.Revision, "cancel", nil)
		case "close":
			m.Close()
		}
		var saved map[string]object
		if err := config.ReadPrivate(root, "flows.json", &saved); err != nil || saved["connect/demo/"+p.SessionID]["abandoned"] != true || pending.Load() {
			t.Fatalf("%s not abandoned: %v", action, err)
		}
	}
	if deletes.Load() != 4 {
		t.Fatal(deletes.Load())
	}
}

func TestStartupCleanupOnlyOrphans(t *testing.T) {
	root := t.TempDir()
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "DELETE" || r.URL.Path != "/api/config/config_entries/flow/old" {
			t.Error("unowned delete")
		}
		calls.Add(1)
		w.WriteHeader(404)
	}))
	defer api.Close()
	state := map[string]object{
		"connect/demo/req":               {"domain": "demo", "flow_id": "old"},
		"connect/demo/":                  {"domain": "demo", "flow_id": "ordinary"},
		"connect/demo/done":              {"domain": "demo", "flow_id": "finished", "completed": true},
		"connect/mqtt/service-mosquitto": {"domain": "mqtt", "flow_id": "service"},
		"reauth/a/req":                   {"entry_id": "a", "flow_id": "aborted", "abandoned": true},
		"connect/demo/bad":               {"domain": "demo", "flow_id": "../entry"},
	}
	for name, data := range map[string]any{"flows.json": state, "engine.json": object{"token": "fixture"}, "flow-auth-old.json": object{}, "flow-form-old.json": object{}} {
		if err := config.WritePrivate(root, name, data); err != nil {
			t.Fatal(err)
		}
	}
	port := api.Listener.Addr().(*net.TCPAddr).Port
	m := New(root, port, nil)
	defer m.Close()
	m.Engine = engine.New(root, "", port, 0)
	if err := flow.Abort(t.Context(), m.Engine, flow.Target{Action: "connect", Domain: "demo", RequestID: "req", FlowID: "wrong"}); err != nil || calls.Load() != 0 {
		t.Fatal("mismatched owner")
	}
	m.CleanupOrphans(t.Context())
	m.CleanupOrphans(t.Context())
	if err := config.ReadPrivate(root, "flows.json", &state); err != nil || state["connect/demo/req"]["abandoned"] != true || calls.Load() != 1 {
		t.Fatal("orphan not cleaned", err)
	}
	for _, name := range []string{"flow-auth-old.json", "flow-form-old.json"} {
		var dst object
		if !errors.Is(config.ReadPrivate(root, name, &dst), os.ErrNotExist) {
			t.Fatal("prompt retained")
		}
	}
}

func TestSafeAbortReasons(t *testing.T) {
	for raw, want := range map[string]string{"already_in_progress": "already_in_progress", "already_configured": "already_configured", "oauth_aborted": "oauth_aborted", "": "flow_aborted", "https://private.invalid/unsafe": "upstream_error", "unsafe": "upstream_error"} {
		m := New(t.TempDir(), 1, func(ctx context.Context, g, a string, data object) (any, error) {
			if a != "connect" {
				return []object{}, nil
			}
			return object{"type": "abort", "reason": raw}, config.NewError(1, "flow_aborted", "private-upstream")
		})
		p := start(t, m, Request{Kind: "integration", Domain: "demo"})
		v := submit(t, m, p.SessionID, 1, "start", nil)
		got, err := m.Wait(t.Context(), "owner", p.SessionID, time.Second)
		if err != nil || got.Status != "failed" || v.Reason != want || got.Reason != want {
			t.Fatalf("unsafe reason %q", got.Reason)
		}
		assertHidden(t, []any{v, got}, "unsafe", "private-upstream", "private.invalid")
		m.Close()
	}
}
