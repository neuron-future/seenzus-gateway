package daemon

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

func TestCatalogRemovalReadOnlyDaemon(t *testing.T) {
	root := t.TempDir()
	if err := config.Init(root, config.Settings{Listen: "127.0.0.1:1", EnginePort: 2, BrokerPort: 3}); err != nil {
		t.Fatal(err)
	}
	const name = "seenzus-binding.json"
	// The matching owner would prune this ready record and replace the file.
	if err := config.WritePrivate(root, name, map[string]any{
		"removals": []any{map[string]any{"device_ids": []string{"returned"}, "state": "ready_to_send"}},
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "private", name)
	read := func() (os.FileInfo, []byte) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return info, data
	}
	before, raw := read()
	s := &Server{root: root, readOnly: true}
	if err := s.reset(); err != nil {
		t.Fatal(err)
	}
	defer s.sessions.Close()
	if notify := s.pool.OnRegistry; notify != nil {
		notify(pool.DeviceOwners{"returned": "entry"})
	}
	after, current := read()
	if s.client.BeforeFlowWrite != nil || s.pool.OnRegistry != nil || !os.SameFile(before, after) ||
		!before.ModTime().Equal(after.ModTime()) || !bytes.Equal(raw, current) {
		t.Fatal("read-only registry can mutate the private queue")
	}
	writer := &Server{root: root}
	if err := writer.reset(); err != nil {
		t.Fatal(err)
	}
	defer writer.sessions.Close()
	if writer.client.BeforeFlowWrite == nil || writer.pool.OnRegistry == nil {
		t.Fatal("writable daemon lost removal hooks")
	}
}
