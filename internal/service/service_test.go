package service

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/flow"
)

func TestLogsHideCredentials(t *testing.T) {
	entries := logSummary("2026-12-11T00:00:00Z client password=do-not-report connected\n2026-12-11T00:00:01Z UNKNOWN do-not-report")
	b, _ := json.Marshal(entries)
	if len(entries) != 2 || entries[0]["event"] != "client_connected" || strings.Contains(string(b), "do-not-report") {
		t.Fatal("unexpected filtered log events")
	}
}

func loopbackPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// An opt-in regression for gateway bootstrap and repeated companion lifecycle,
// including recovery with only the persisted management account remaining.
func TestContainerLifecycle(t *testing.T) {
	if os.Getenv("SEENZUS_GATEWAY_TEST_ENGINE") != "1" {
		t.Skip("set SEENZUS_GATEWAY_TEST_ENGINE=1 to use local Docker images")
	}
	deploy, err := filepath.Abs("../../deploy")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	c := engine.New(root, deploy, loopbackPort(t), loopbackPort(t))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	t.Cleanup(func() {
		ctx, done := context.WithTimeout(context.Background(), time.Minute)
		defer done()
		if err := c.Down(ctx); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	if err = c.Up(ctx); err != nil {
		t.Fatal("start:", err)
	}
	if err = c.Onboard(ctx); err != nil {
		t.Fatal("onboard:", err)
	}
	t.Log("engine onboarded")
	// Simulate an interruption between completing the owner account and
	// saving its long-lived access token.
	var local map[string]any
	if err = config.ReadPrivate(root, "engine.json", &local); err != nil {
		t.Fatal(err)
	}
	delete(local, "token")
	if err = config.WritePrivate(root, "engine.json", local); err != nil {
		t.Fatal(err)
	}
	c = engine.New(root, deploy, c.EnginePort, c.BrokerPort)
	if err = c.Onboard(ctx); err != nil {
		t.Fatal("recover owner:", err)
	}
	t.Log("existing owner recovered")
	view := c.WatchCompanions(ctx)
	defer view.Close()
	checkBroker := func(want bool) {
		t.Helper()
		rows, err := Run(ctx, c, "list", nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows.([]map[string]any) {
			if row["name"] == "mosquitto" && row["running"] == want && row["running_unknown"] == nil {
				return
			}
		}
		t.Fatalf("expected immediate Mosquitto running=%t", want)
	}
	a := map[string]any{"id": "mosquitto"}
	// A daemon can die with the upstream form expired and no entry created.
	pending := map[string]any{"connect/mqtt/service-mosquitto": map[string]any{"flow_id": "expired-form", "domain": "mqtt"}}
	if err = config.WritePrivate(root, "flows.json", pending); err != nil {
		t.Fatal(err)
	}
	var id any
	for index, action := range []string{"enable", "enable", "disable", "enable", "disable"} {
		v, err := Run(ctx, c, action, a)
		if err != nil {
			t.Fatalf("service %s: %v", action, err)
		}
		m := v.(map[string]any)
		if id == nil {
			id = m["entry_id"]
		}
		if m["entry_id"] != id || id == "" {
			t.Fatal("service entry ID changed")
		}
		checkBroker(action == "enable")
		t.Log(action, "checked")
		if index == 0 {
			// The engine committed the entry, but the final response and local
			// completion records were lost. No second entry may be created.
			if err = config.WritePrivate(root, "flows.json", pending); err != nil {
				t.Fatal(err)
			}
			if err = c.SaveServices(engine.ServiceStates{}); err != nil {
				t.Fatal(err)
			}
			recovered, e := Run(ctx, c, "enable", a)
			if e != nil {
				t.Fatal("lost response:", e)
			}
			if recovered.(map[string]any)["entry_id"] != id {
				t.Fatal("created duplicate after lost response")
			}
			t.Log("reconciled expired form and lost final response")
			checkPendingDisable(t, ctx, c, id.(string), pending)
			if _, e = c.Compose(ctx, nil, "stop", "seenzus-gateway-engine"); e != nil {
				t.Fatal(e)
			}
			active, e := c.RunningServices(ctx)
			if e != nil || len(active) != 1 || active[0] != "mosquitto" {
				t.Fatalf("companions-only topology %v %v", active, e)
			}
			if e = c.Down(ctx); e != nil {
				t.Fatal(e)
			}
			if e = c.StartOnly(ctx, active); e != nil {
				t.Fatal(e)
			}
			again, e := c.RunningServices(ctx)
			if e != nil || len(again) != 1 || again[0] != "mosquitto" {
				t.Fatal("failed to restore companions-only topology")
			}
			t.Log("restored companions-only topology")
		}
		if index == 0 || index == 2 {
			if err = c.Down(ctx); err != nil {
				t.Fatal("stop before restart:", err)
			}
			checkBroker(false)
			c = engine.New(root, deploy, c.EnginePort, c.BrokerPort)
			c.Companions = view
			if err = c.Up(ctx); err != nil {
				t.Fatal("restart:", err)
			}
			// Unlike enable/disable, detached up needs a fresh Docker observation.
			deadline := time.Now().Add(20 * time.Second)
			for {
				snapshot, stale := view.Snapshot()
				if _, known := snapshot["mosquitto"]; known && !stale {
					break
				}
				if time.Now().After(deadline) || ctx.Err() != nil {
					t.Fatal("no confirmed broker state after up")
				}
				time.Sleep(20 * time.Millisecond)
			}
			checkBroker(action == "enable")
			if err = c.Onboard(ctx); err != nil {
				t.Fatal("restart onboarding:", err)
			}
			running, e := c.ServiceRunning(ctx, "mosquitto")
			if e != nil || running != (action == "enable") {
				t.Fatal("broker state lost after restart")
			}
			states, e := c.Services()
			if e != nil || states["mosquitto"].EntryID != id || states["mosquitto"].Enabled != running {
				t.Fatal("durable service ownership lost")
			}
			t.Log("stack restart preserved", action)
		}
	}
}

// The first operator action after losing an enable response may be disable.
// Refuse unrelated entries and ambiguous local state before stopping anything.
func checkPendingDisable(t *testing.T, ctx context.Context, c *engine.Client, id string, pending map[string]any) {
	t.Helper()
	args := map[string]any{"id": "mosquitto"}
	if e := c.SaveServices(engine.ServiceStates{}); e != nil {
		t.Fatal(e)
	}
	key := "connect/mqtt/service-mosquitto"
	preexisting := map[string]any{key: map[string]any{"domain": "mqtt", "flow_id": "expired-form", "before": []string{id}}}
	if e := config.WritePrivate(c.Root, "flows.json", preexisting); e != nil {
		t.Fatal(e)
	}
	refuse := func() {
		t.Helper()
		_, e := Run(ctx, c, "disable", args)
		var fault *config.Fault
		if !errors.As(e, &fault) || fault.Code != "service_ownership_unconfirmed" {
			t.Fatalf("unverified entry was not refused: %v", e)
		}
		alive, e := c.ServiceRunning(ctx, "mosquitto")
		if e != nil || !alive {
			t.Fatal("unverified disable stopped the broker")
		}
		m, e := flow.Find(ctx, c, id)
		if e != nil || m["disabled_by"] != nil || m["state"] != "loaded" {
			t.Fatal("unverified disable changed the entry")
		}
	}
	refuse()
	if e := config.WritePrivate(c.Root, "flows.json", pending); e != nil {
		t.Fatal(e)
	}
	var auth brokerAuth
	if e := config.ReadPrivate(c.Root, "mqtt.json", &auth); e != nil {
		t.Fatal(e)
	}
	other := auth
	other.Username = "unrelated-test-account"
	if e := config.WritePrivate(c.Root, "mqtt.json", other); e != nil {
		t.Fatal(e)
	}
	refuse()
	if e := config.WritePrivate(c.Root, "mqtt.json", auth); e != nil {
		t.Fatal(e)
	}
	v, e := Run(ctx, c, "disable", args)
	if e != nil {
		t.Fatal("direct disable after interrupted activation:", e)
	}
	if v.(map[string]any)["entry_id"] != id {
		t.Fatal("direct disable lost ownership")
	}
	alive, e := c.ServiceRunning(ctx, "mosquitto")
	if e != nil || alive {
		t.Fatal("verified disable left broker running")
	}
	m, e := flow.Find(ctx, c, id)
	if e != nil || m["disabled_by"] != "user" || m["state"] == "loaded" {
		t.Fatal("verified disable left integration active")
	}
	states, e := c.Services()
	if e != nil || states["mosquitto"].Enabled || states["mosquitto"].EntryID != id {
		t.Fatal("verified disable did not persist resolved owner")
	}
	if _, e = Run(ctx, c, "enable", args); e != nil {
		t.Fatal("reuse resolved entry:", e)
	}
	t.Log("direct disable after a lost enable response preserved the same entry ID; foreign and preexisting entries stayed loaded with their broker running")
}
