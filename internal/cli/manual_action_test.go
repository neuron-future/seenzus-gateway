package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/control"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

func TestDeviceCallReportsManualAction(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if r.URL.Path != "/v1/device/call" || json.NewDecoder(r.Body).Decode(&body) != nil || body["service"] != "lock.unlock" || body["id"] != "lock.front" || body["dry_run"] != true {
			t.Errorf("unexpected CLI request %s %v", r.URL.Path, body)
		}
		w.Header().Set("X-seenzus-gateway-Exit", "3")
		w.WriteHeader(http.StatusConflict)
		reply, _ := control.Failure(3, pool.ManualCode, pool.ManualMessage)
		json.NewEncoder(w).Encode(reply)
	}))
	defer server.Close()
	v, err := parse(strings.Fields("device call lock.front lock.unlock --dry-run --json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	reply, exit := (endpoint{url: server.URL, token: "test"}).request(t.Context(), v.cmd, v.args, false)
	if exit != 3 || reply.Error == nil || reply.Error.Code != pool.ManualCode || reply.Error.Message != pool.ManualMessage {
		t.Fatalf("CLI lost refusal: %d %+v", exit, reply)
	}
}
