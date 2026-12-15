package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// Process supervision applies even when the installer adopted existing data.
// The independent data ownership stamp is only for the purge policy.
func managedStartup(root string) bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	b, err := os.ReadFile(exe + ".install.json")
	var r struct {
		Binary, Data string
		Deactivated  bool
	}
	return err == nil && json.Unmarshal(b, &r) == nil && !r.Deactivated && r.Binary == exe && r.Data == filepath.Clean(root)
}
