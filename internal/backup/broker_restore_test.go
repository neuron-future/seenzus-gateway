package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

func TestBrokerRestoreRequiresWithdrawal(t *testing.T) {
	root := t.TempDir()
	deploy := filepath.Join(root, "deploy")
	sample(t, root, "config.json", "snapshot fixture")
	sample(t, root, "mosquitto/passwords", "synthetic old verifier")
	c := engine.New(root, deploy, 8123, 1883)
	approved := engine.BrokerEndpoint{Interface: "fixture", Address: "192.168.40.5", Port: 1883}
	if err := c.SaveBrokerSelection(approved); err != nil {
		t.Fatal(err)
	}
	var seen engine.BrokerEndpoint
	stops := 0
	m := New(root, deploy, func(context.Context) error { stops++; return nil }, func(context.Context) error {
		var err error
		seen, err = c.BrokerSelection()
		return err
	})
	result, err := m.Do(t.Context(), "create", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Ignore the restart used to create the snapshot.
	stops, seen = 0, engine.BrokerEndpoint{}
	sample(t, root, "mosquitto/passwords", "synthetic current verifier")
	restore := func() error {
		_, err := m.Do(t.Context(), "restore", map[string]any{"id": result.(Info).ID, "yes": true})
		return err
	}
	for _, scope := range []engine.BrokerEndpoint{approved, {Pending: true}, {Interface: "another", Address: "192.168.30.4", Port: 1883}} {
		if err = c.SaveBrokerSelection(scope); err != nil {
			t.Fatal(err)
		}
		var fault *config.Fault
		if !errors.As(restore(), &fault) || fault.Code != "broker_withdrawal_required" || stops != 0 {
			t.Fatal("restored old credentials under a current LAN scope")
		}
		wantFile(t, root, "mosquitto/passwords", "synthetic current verifier")
		if got, e := c.BrokerSelection(); e != nil || got != scope || seen != (engine.BrokerEndpoint{}) {
			t.Fatal("changed live configuration or restarted")
		}
	}
	// Transfer only the authenticated synthetic backup store to a clean host.
	other := t.TempDir()
	if err := os.CopyFS(filepath.Join(other, "backups"), os.DirFS(filepath.Join(root, "backups"))); err != nil {
		t.Fatal(err)
	}
	peer := New(other, filepath.Join(other, "deploy"), func(context.Context) error { return nil }, func(context.Context) error {
		scope, err := engine.ReadBrokerSelection(other)
		if err != nil || scope != (engine.BrokerEndpoint{}) {
			t.Fatal("imported LAN approval")
		}
		return nil
	})
	if _, err = peer.Do(t.Context(), "restore", map[string]any{"id": result.(Info).ID, "yes": true}); err != nil {
		t.Fatal(err)
	}
	wantFile(t, other, "mosquitto/passwords", "synthetic old verifier")
	if err = c.SaveBrokerSelection(engine.BrokerEndpoint{}); err != nil {
		t.Fatal(err)
	}
	if err = restore(); err != nil {
		t.Fatal(err)
	}
	wantFile(t, root, "mosquitto/passwords", "synthetic old verifier")
	if seen != (engine.BrokerEndpoint{}) {
		t.Fatal("restored LAN selection")
	}
}
