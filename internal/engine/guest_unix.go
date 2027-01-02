//go:build !windows

package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func runtimeLink(info os.FileInfo) bool { return info.Mode()&os.ModeSymlink != 0 }
func validPayloadMode(st os.FileInfo, executable bool) bool {
	mode := os.FileMode(0600)
	if executable {
		mode = 0700
	}
	return st.Mode().Perm() == mode && st.Mode()&(os.ModeSetuid|os.ModeSetgid) == 0
}
func runtimeCache() (string, error) {
	home, e := os.UserHomeDir()
	return filepath.Join(home, ".local", "bin", "seenzus-gateway.install.json.runtime"), e
}

func WSLPath() (string, error)                                       { return "", errors.ErrUnsupported }
func checkWSL(string, string) error                                  { return errors.ErrUnsupported }
func guardWSLProbe(string, string, func(uint64, uint64) error) error { return errors.ErrUnsupported }
func installWSL(context.Context, string, string) error               { return errors.ErrUnsupported }
func ownedLimaDir(st os.FileInfo) bool {
	stat, ok := st.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && st.Mode().Perm()&0077 == 0
}
func ownedLimaFile(st os.FileInfo) bool {
	stat, ok := st.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && stat.Nlink == 1 && st.Mode().Perm()&0022 == 0
}
func trustedSocket() bool {
	for _, path := range []string{"/var/run/seenzus", bridgeSocket} {
		st, err := os.Lstat(path)
		if err != nil || path == bridgeSocket && st.Mode()&os.ModeSocket == 0 || path != bridgeSocket && (!st.IsDir() || st.Mode().Perm()&0022 != 0) {
			return false
		}
		if stat, ok := st.Sys().(*syscall.Stat_t); !ok || stat.Uid != 0 {
			return false
		}
	}
	return true
}
