package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
)

// Process supervision applies even when the installer adopted existing data.
// The independent data ownership stamp is only for the purge policy.
func fatalStartup(root string, cfg config.Settings, updating bool) bool {
	if updating || config.ExternalEngine(root) {
		return true
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	return supervisedStartup(exe, root, cfg)
}

func supervisedStartup(exe, root string, cfg config.Settings) bool {
	b, err := config.ReadManagedFile(exe + ".install.json")
	var r struct {
		Binary, Data, Scope, Backend string
		Deactivated, Installing      bool
	}
	if err != nil || json.Unmarshal(b, &r) != nil || r.Deactivated || r.Binary != exe || r.Data != filepath.Clean(root) {
		return false
	}
	// Keep the authenticated control plane alive only for committed personal
	// installations. An installer's temporary receipt must still fail closed.
	if r.Installing || r.Scope != "user" || engine.IsDocker(cfg.Backend) || r.Backend != cfg.Backend || cfg.Generation == "" || cfg.InstallID == "" {
		return true
	}
	var state struct{ Identity, Phase, Active, Pending, Backend string }
	if config.ReadPrivate(exe+".install.json.runtime", "deployment.json", &state) != nil {
		return true
	}
	return state.Phase != "ready" || state.Identity != cfg.InstallID || state.Active == "" || state.Pending != "" || state.Backend != cfg.Backend
}
