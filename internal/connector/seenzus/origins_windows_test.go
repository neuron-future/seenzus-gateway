package seenzus

import (
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestOriginOfflineWithoutPolicy(t *testing.T) {
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "seenzus-gateway", "data")
	if len(machineOrigins(root)) != 0 {
		t.Fatal("unexpected Windows mapping")
	}
	checkUnmappedMachinePresence(t, root)
}
