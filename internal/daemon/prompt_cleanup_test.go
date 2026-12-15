package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func TestResetDiscardsCrashedSessionPrompts(t *testing.T) {
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: "127.0.0.1:9792", EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	stale := []string{"seenzus-pairing-" + strings.Repeat("a", 64) + ".json", "flow-auth-abc_123.json", "flow-form-old-session.json"}
	durable := []string{"seenzus-binding.json", "seenzus-pairing.json", "flows.json", "flow-auth-invalid.ext.json"}
	for _, name := range append(stale, durable...) {
		if err := config.WritePrivate(root, name, map[string]string{"marker": "fixture"}); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{root: root}
	// Start from files only, as after termination without Manager.Close.
	for i := 0; i < 2; i++ {
		if err := s.reset(); err != nil {
			t.Fatal(err)
		}
	}
	defer s.sessions.Close()
	for _, name := range stale {
		if _, err := os.Lstat(filepath.Join(root, "private", name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("retained %s", name)
		}
	}
	for _, name := range durable {
		var row map[string]string
		if err := config.ReadPrivate(root, name, &row); err != nil || row["marker"] != "fixture" {
			t.Fatalf("changed %s", name)
		}
	}
}
