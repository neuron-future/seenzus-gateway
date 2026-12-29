//go:build !windows

package engine

import (
	"context"
	"errors"
	"os"
	"syscall"
)

func WSLPath() (string, error)                         { return "", errors.ErrUnsupported }
func checkWSL(string, string) error                    { return errors.ErrUnsupported }
func installWSL(context.Context, string, string) error { return errors.ErrUnsupported }
func bridgeAuthorized() bool {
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
