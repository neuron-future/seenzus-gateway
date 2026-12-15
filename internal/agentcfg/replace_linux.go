package agentcfg

import "golang.org/x/sys/unix"

func renameExclusive(fd int, staged, name string) error {
	return unix.Renameat2(fd, staged, fd, name, unix.RENAME_NOREPLACE)
}

func exchange(fd int, staged, name string) error {
	return unix.Renameat2(fd, staged, fd, name, unix.RENAME_EXCHANGE)
}
