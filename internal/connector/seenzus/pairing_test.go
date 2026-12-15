package seenzus

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

func TestPairingSessionStaysInSelectedEnvironment(t *testing.T) {
	requests := make(chan string, 8)
	var createState string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/integrations/ha/web-pairing/session", func(w http.ResponseWriter, r *http.Request) {
		var body object
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error("invalid request")
			return
		}
		if body["platform"] != "homeassistant" || body["bridgeName"] != "seenzus-gateway" || body["redirectUri"] != v2Namespace+"://callback" {
			t.Error("wrong create payload")
		}
		createState = str(body["state"])
		requests <- r.Method
		_ = json.NewEncoder(w).Encode(object{"code": "ok", "isSuccess": true, "data": object{"sessionId": "sess", "pairingPageUrl": "https://example.invalid/authorize"}})
	})
	mux.HandleFunc("/api/integrations/ha/web-pairing/session/sess", func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method
		_ = json.NewEncoder(w).Encode(object{"sessionId": "sess", "bound": false})
	})
	mux.HandleFunc("/api/integrations/ha/web-pairing/callback/exchange", func(w http.ResponseWriter, r *http.Request) {
		var body object
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["code"] != "one-time" || body["state"] != createState || body["sessionId"] != "sess" {
			t.Error("bad exchange")
		}
		requests <- r.Method
		_ = json.NewEncoder(w).Encode(object{"sessionId": "sess", "sourceId": "source", "mqtt": object{"scheme": "wss", "host": "broker.example.invalid", "path": "/mqtt", "port": 443, "username": "fixture", "password": "private-fixture", "bridgeId": "Bridge"}})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	root := t.TempDir()
	c := New(root, pool.New(nil))
	ctx := context.Background()
	base := server.URL + "/api"
	_, err := c.pair(ctx, object{"api_base": base, "redirect_uri": v2Namespace + "://callback"})
	var f *config.Fault
	if !errors.As(err, &f) || f.Exit != 3 || <-requests != "POST" || createState == "" {
		t.Fatal("expected local authorization step")
	}
	if _, err = c.pair(ctx, object{"api_base": "https://other.invalid"}); err == nil {
		t.Fatal("second environment accepted")
	}
	if _, err = c.pair(ctx, object{"code": "one-time", "state": "wrong"}); err == nil {
		t.Fatal("invalid state accepted")
	}
	_, err = c.pair(ctx, nil)
	if !errors.As(err, &f) || f.Exit != 3 || <-requests != "GET" {
		t.Fatal("expected polling endpoint")
	}
	b, err := c.pair(ctx, object{"code": "one-time", "session_id": "sess", "state": createState})
	if err != nil || <-requests != "POST" || b.Broker != "wss://broker.example.invalid:443/mqtt" || b.BridgeID != "bridge" || b.SourceID != "source" {
		t.Fatal("wrong exchange binding")
	}
	public, _ := json.Marshal(c.status(b))
	if strings.Contains(string(public), "fixture") {
		t.Fatal("status contains sensitive input")
	}
}
