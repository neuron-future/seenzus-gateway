package agentcfg

import "golang.org/x/sys/unix"

func renameExclusive(fd int, staged, name string) error {
	return unix.RenameatxNp(fd, staged, fd, name, unix.RENAME_EXCL)
}

func exchange(fd int, staged, name string) error {
	return unix.RenameatxNp(fd, staged, fd, name, unix.RENAME_SWAP)
}
