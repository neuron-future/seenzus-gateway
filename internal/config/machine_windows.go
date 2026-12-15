package config

import (
	"golang.org/x/sys/windows"
	"path/filepath"
	"strings"
)

func MachineGateway(root string) bool {
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	return err != nil || strings.EqualFold(filepath.Clean(root), filepath.Join(base, "seenzus-gateway", "data"))
}
