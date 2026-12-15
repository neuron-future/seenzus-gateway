//go:build !windows

package agentcfg

import "os"

func openEditor(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDWR, 0)
}
