// Package availabilitytest turns on deferred integrations for adapter tests.
package availabilitytest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

// Enable edits config.json the way a local operator would.
func Enable(t testing.TB, root string) {
	t.Helper()
	err := config.Update(root, func(s *config.Settings) { s.OfferDeferred = true })
	if errors.Is(err, os.ErrNotExist) {
		raw := `{"listen":"127.0.0.1:9792","engine_port":8123,"broker_port":1883,"offer_deferred_integrations":true}`
		err = os.WriteFile(filepath.Join(root, "config.json"), []byte(raw), 0600)
	}
	if err != nil {
		t.Fatal(err)
	}
}
