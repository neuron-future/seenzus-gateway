package seenzus

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestPantherSetup(t *testing.T) {
	const claim = "ab23456789abcdefab23456789abcdefab23456789abcdefab23456789abcdef"
	const id = "wps_abcdefghijklmnopqrstuvwx"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in object
		if r.Method != "POST" || r.URL.Path != prefixV2+"session" || json.NewDecoder(r.Body).Decode(&in) != nil ||
			in["claimHash"] != claim || in["flow"] != "device" || in["redirectUri"] != nil || in["environment"] != "panther-test" {
			t.Error("wrong device request")
			http.Error(w, "bad request", 400)
			return
		}
		reply := deviceReply("http://"+r.Host, id)
		reply["environment"] = "panther-test"
		reply["interval"] = 60
		json.NewEncoder(w).Encode(reply)
	}))
	defer server.Close()
	environments["panther-test"] = server.URL + "/api/seenzus"
	t.Cleanup(func() { delete(environments, "panther-test") })
	c := testPairConnector(t)
	s := &setupWindow{c: c}
	got, err := s.provision(t.Context(), "panther-test", claim, func() error {
		if _, e := c.Do(t.Context(), "bind", object{"mode": "lan"}); e == nil {
			t.Error("concurrent pairing")
		}
		if _, e := c.Do(t.Context(), "status", nil); e != nil {
			t.Error("status blocked")
		}
		return nil
	})
	if err != nil || got != id || !s.active() {
		t.Fatal("missing device flow", err)
	}
	if (&setupWindow{c: c}).active() {
		t.Fatal("existing invitation ignored")
	}
	c.ClosePairing()
	if s.active() {
		t.Fatal("window survived cancellation")
	}
}

func TestPantherRefusesBoundOrCancelled(t *testing.T) {
	c := testPairConnector(t)
	s := &setupWindow{c: c}
	try := func(ctx context.Context) {
		t.Helper()
		if _, err := s.provision(ctx, "cn", strings.Repeat("a", 64), func() error { t.Fatal("network touched"); return nil }); err == nil {
			t.Fatal("accepted")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	try(ctx)
	if err := config.WritePrivate(c.root, bindingFile, Binding{Broker: "mqtts://gateway.invalid:8883", BridgeID: "bridge-fixture", TopicRoot: "seenzus/v2"}); err != nil {
		t.Fatal(err)
	}
	if b, err := c.load(); err != nil || b.Broker == "" {
		t.Fatal("fixture invalid")
	}
	if s.active() {
		t.Fatal("bound")
	}
	try(t.Context())
}
