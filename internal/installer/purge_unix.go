//go:build !linux && !windows

package installer

import (
	"os"

	"golang.org/x/sys/unix"
)

func mountID(dir *os.Root, path string) (uint64, error) {
	parent, err := dir.Open(".")
	if err != nil {
		return 0, err
	}
	defer parent.Close()
	var st unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), path, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return 0, err
	}
	return uint64(st.Dev), nil
}
