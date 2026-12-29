package backup

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestOwnerRestoreTransaction(t *testing.T) {
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: "127.0.0.1:12000", EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	noOp := func(context.Context) error { return nil }
	m := New(root, filepath.Join(root, "deploy"), noOp, noOp)
	snapshot, err := m.Do(t.Context(), "create", nil)
	if err != nil {
		t.Fatal(err)
	}
	restore := func() error {
		_, err := m.Do(t.Context(), "restore", map[string]any{"id": snapshot.(Info).ID, "yes": true})
		return err
	}
	initial, _ := config.Load(root)
	if err := config.Update(root, func(c *config.Settings) { c.InstallID = "another-installation" }); err != nil {
		t.Fatal(err)
	}
	if _, err := config.IssueOwnerCode(root); err != nil {
		t.Fatal(err)
	}
	if restore() == nil {
		t.Fatal("live approval lost across restore")
	}
	path := filepath.Join(root, "local-owner.json")
	raw, err := os.ReadFile(path)
	var record map[string]any
	if err != nil || json.Unmarshal(raw, &record) != nil {
		t.Fatal("load approval")
	}
	record["Until"] = time.Now().Add(-time.Hour)
	expired, _ := json.Marshal(record)
	if err := os.WriteFile(path, expired, 0600); err != nil {
		t.Fatal(err)
	}

	// Pause the actual snapshot transaction in the pre-swap hook. The CLI
	// must not publish an approval against the outgoing installation ID.
	staged, resume := make(chan struct{}), make(chan struct{})
	m.PrepareRestore = func(string) error { close(staged); <-resume; return nil }
	done := make(chan error, 1)
	go func() { done <- restore() }()
	select {
	case <-staged:
	case err := <-done:
		t.Fatal("restore skipped staging", err)
	case <-time.After(10 * time.Second):
		t.Fatal("restore timeout")
	}
	approval := make(chan error, 1)
	go func() { _, err := config.IssueOwnerCode(root); approval <- err }()
	select {
	case <-approval:
		close(resume)
		<-done
		t.Fatal("CLI did not wait for restore")
	case <-time.After(100 * time.Millisecond):
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-approval; err == nil {
		t.Fatal("issued code for changed install")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("expired approval retained")
	}
	current, err := config.Load(root)
	if err != nil || current.InstallID != initial.InstallID {
		t.Fatal("identity not restored")
	}
	if claimed, pending, err := config.OwnerState(root); err != nil || claimed || pending {
		t.Fatal("owner unavailable after restore")
	}
	// Also recover from an expired record left by the previous implementation.
	if err := os.WriteFile(path, expired, 0600); err != nil {
		t.Fatal(err)
	}
	code, err := config.IssueOwnerCode(root)
	if err != nil {
		t.Fatal(err)
	}
	const password = "isolated restore test"
	if err := config.AuthenticateOwner(root, "owner", password, code, true); err != nil {
		t.Fatal(err)
	}
	m.PrepareRestore = func(staging string) error {
		return config.Update(staging, func(c *config.Settings) { c.InstallID = "different" })
	}
	if restore() == nil {
		t.Fatal("claimed installation replaced")
	}
	m.PrepareRestore = nil
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	if err := config.AuthenticateOwner(root, "owner", password, "", false); err != nil {
		t.Fatal("claim lost")
	}
}
