// Package availabilitytest turns on deferred integrations for adapter tests.
package availabilitytest

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/availability/internal/fixture"
	"github.com/neuron-future/seenzus-gateway/internal/config"
)

var roots sync.Map

func init() {
	if testing.Testing() {
		fixture.SyntheticRoot = func(root string) bool { _, ok := roots.Load(root); return ok }
	}
}

// Enable scopes synthetic OAuth flows to the lifetime of this test root.
func Enable(t testing.TB, root string) {
	t.Helper()
	roots.Store(root, true)
	t.Cleanup(func() { roots.Delete(root) })
	_, err := config.Load(root)
	if errors.Is(err, os.ErrNotExist) {
		raw := `{"listen":"127.0.0.1:9792","engine_port":8123,"broker_port":1883}`
		err = os.WriteFile(filepath.Join(root, "config.json"), []byte(raw), 0600)
	}
	if err != nil {
		t.Fatal(err)
	}
}
