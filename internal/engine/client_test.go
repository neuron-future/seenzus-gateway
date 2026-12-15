package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestRejectRedirectAndSensitiveEngineError(t *testing.T) {
	var forwarded atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { forwarded.Store(true) }))
	defer target.Close()
	start := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing local authorization")
		}
		w.Header().Set("Location", target.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
		w.Write([]byte("sensitive diagnostics"))
	}))
	defer start.Close()
	c := New(t.TempDir(), "", 0, 0)
	c.base = start.URL
	c.setToken("test-token")
	_, err := c.REST(t.Context(), "GET", "/api/", nil)
	if !StatusIs(err, 307) || err.Error() != "engine HTTP 307" || forwarded.Load() {
		t.Fatal("unexpected redirect handling")
	}
}

func TestWatchResubscribesBeforeReportingConnected(t *testing.T) {
	var count atomic.Int32
	up := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		if ws.WriteJSON(frame{Type: "auth_required"}) != nil {
			return
		}
		var auth map[string]any
		if ws.ReadJSON(&auth) != nil || auth["access_token"] != "test-token" {
			return
		}
		ws.WriteJSON(frame{Type: "auth_ok"})
		topics := []string{"state_changed", "device_registry_updated", "entity_registry_updated", "config_entries/subscribe", "config_entries/flow/subscribe"}
		for i, topic := range topics {
			var command map[string]any
			if ws.ReadJSON(&command) != nil {
				return
			}
			if command["type"] != topic && command["event_type"] != topic {
				t.Error("wrong subscription")
				return
			}
			if ws.WriteJSON(frame{ID: i + 1, Type: "result", Success: true}) != nil {
				return
			}
		}
		count.Add(1)
		ws.WriteJSON(frame{ID: 1, Type: "event", Event: map[string]any{"data": map[string]any{"entity_id": "sensor.sample"}}})
		ws.WriteJSON(frame{ID: 4, Type: "event", Event: []any{map[string]any{"type": "updated"}}})
	}))
	defer server.Close()
	c := New(t.TempDir(), "", 0, 0)
	c.base = server.URL
	c.setToken("test-token")
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var events []string
	c.Watch(ctx, func(kind string, data map[string]any) {
		if kind == "state_changed" && data["entity_id"] != "sensor.sample" {
			t.Fatal("missing state")
		}
		if kind == "config_entry_updated" && data["changes"] == nil {
			t.Fatal("missing configuration entry update")
		}
		events = append(events, kind)
		if kind == "disconnected" && count.Load() >= 2 {
			cancel()
		}
	})
	got, _ := json.Marshal(events)
	expected := `["connected","state_changed","config_entry_updated","disconnected","connected","state_changed","config_entry_updated","disconnected"]`
	if string(got) != expected {
		t.Fatalf("events %s", got)
	}
}
