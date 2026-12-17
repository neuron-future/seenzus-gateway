//go:build !windows

package catalog

import (
	"fmt"
	"os"
	"syscall"
)

func fileIdentity(f *os.File) (string, uint64, error) {
	st, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	info, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return "", 0, changedTree
	}
	return fmt.Sprintf("%x:%x", info.Dev, info.Ino), uint64(info.Nlink), nil
}
