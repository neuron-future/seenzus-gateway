package installer

import (
	"os"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/updater"
	"golang.org/x/sys/windows"
)

// A missing Task executable can be recovered from a trusted release CLI.
func LocalUpdate(root, action string, args map[string]any) (any, bool, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, true, err
	}
	if config.ServiceInstallation(root, exe) {
		return nil, true, updater.ServiceUpdateError()
	}
	if action == "rollback" && args["yes"] == true && args["dry_run"] != true && updater.HasPending(root) && !windows.GetCurrentProcessToken().IsElevated() {
		p, e := prepare(Options{Mode: "task", Scope: "user"})
		if e == nil && strings.EqualFold(root, p.data) {
			ok, e := updater.OfflineRollback(p.data, p.binary)
			return map[string]any{"state": "rolled_back"}, ok, e
		}
	}
	return nil, false, nil
}
