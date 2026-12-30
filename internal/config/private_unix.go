//go:build !windows

package config

import (
	"os"
	"syscall"
)

func lanPathSafe(_ string, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Geteuid() {
		return false
	}
	return info.Mode() == os.ModeDir|0700 || info.Mode() == 0600 && st.Nlink == 1
}

func protect(path string) error { return os.Chmod(path, 0700) }
