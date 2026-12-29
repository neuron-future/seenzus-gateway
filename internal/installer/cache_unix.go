//go:build !windows

package installer

import (
	"os"
	"syscall"
)

const cacheFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

func safeCacheHandle(f *os.File, dir bool) bool {
	st, err := f.Stat()
	if err != nil || st.Mode().Perm()&0077 != 0 {
		return false
	}
	stat, ok := st.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid()) && (dir || stat.Nlink == 1)
}

func discardTemp(*os.Root, string)                               {}
func (a Artifact) replaceCache(root *os.Root, name string) error { return root.Rename(name, a.SHA256) }
