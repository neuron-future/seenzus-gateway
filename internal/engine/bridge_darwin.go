package engine

import (
	"context"
	"net"
	"os"
	"os/exec"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

func bridgeAuthorized() bool {
	if !trustedSocket() {
		return false
	}
	c, e := net.DialTimeout("unix", bridgeSocket, time.Second)
	if e != nil {
		return false
	}
	defer c.Close()
	raw, e := c.(*net.UnixConn).SyscallConn()
	if e != nil {
		return false
	}
	var pid int
	if err := raw.Control(func(fd uintptr) { pid, e = unix.GetsockoptInt(int(fd), 0, unix.LOCAL_PEERPID) }); err != nil || e != nil || pid <= 1 {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/ps", "-ww", "-p", strconv.Itoa(pid), "-o", "uid=,command=")
	cmd.Env = []string{"LC_ALL=C"}
	out, e := cmd.Output()
	return e == nil && bridgePeer(string(out), func(name string) bool {
		nic, err := net.InterfaceByName(name)
		return err == nil && nic.Flags&net.FlagUp != 0 && nic.Flags&net.FlagLoopback == 0 && nic.Flags&net.FlagMulticast != 0
	})
}

func publishHomeExclusive(stage, home string) error {
	return unix.RenamexNp(stage, home, unix.RENAME_EXCL)
}
func syncLimaDir(path string) error {
	d, e := os.Open(path)
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
