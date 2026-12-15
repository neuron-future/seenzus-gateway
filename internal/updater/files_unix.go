//go:build !windows

package updater

import (
	"golang.org/x/sys/unix"
	"os"
	"syscall"
)

func link(s os.FileInfo) bool { return s.Mode()&os.ModeSymlink != 0 }
func owner(s os.FileInfo) bool {
	attr := s.Sys().(*syscall.Stat_t)
	return (attr.Uid == uint32(os.Geteuid()) || attr.Uid == 0) && s.Mode().Perm()&0022 == 0
}
func safeDirectory(_ *os.Root, s os.FileInfo, private bool) bool {
	if private {
		return owner(s) && s.Mode().Perm()&0077 == 0
	}
	return owner(s) || s.Mode()&os.ModeSticky != 0 && s.Sys().(*syscall.Stat_t).Uid == 0
}
func safeFile(_ *os.File, s os.FileInfo) bool {
	return owner(s) && s.Sys().(*syscall.Stat_t).Nlink == 1
}
func writable(d *os.Root) bool { return unix.Access(d.Name(), unix.W_OK) == nil }
func syncDir(d *os.Root) error {
	f, e := d.Open(".")
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}

func serviceIdentity(root, exe string) bool { return false }

func replaceStopped(d *os.Root, src, dst string) error { return replace(d, src, dst) }
func runningImage(*install) bool                       { return false }
