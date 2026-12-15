package installer

import (
	"os"

	"golang.org/x/sys/unix"
)

// A bind mount can expose another directory on the same device. Its
// mount ID is distinct even when st_dev and the filesystem type match.
func mountID(dir *os.Root, path string) (uint64, error) {
	parent, err := dir.Open(".")
	if err != nil {
		return 0, err
	}
	defer parent.Close()
	var st unix.Statx_t
	err = unix.Statx(int(parent.Fd()), path, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT, unix.STATX_MNT_ID, &st)
	if err != nil || st.Mask&unix.STATX_MNT_ID == 0 {
		return 0, errBoundary
	}
	return st.Mnt_id, nil
}
