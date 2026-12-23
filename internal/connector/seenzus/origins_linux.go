package seenzus

import (
	"io"
	"os"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"golang.org/x/sys/unix"
)

const originsFile = "seenzus-gateway-origins.conf"

func machineOrigins(root string) map[string]string {
	if !config.MachineGateway(root) {
		return nil
	}
	return readOrigins("/etc")
}

func readOrigins(dir string) map[string]string {
	const flags = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	parent, err := unix.Open(dir, flags|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil
	}
	defer unix.Close(parent)
	var st unix.Stat_t
	if unix.Fstat(parent, &st) != nil || st.Uid != 0 || st.Mode&0022 != 0 {
		return nil
	}
	fd, err := unix.Openat(parent, originsFile, flags|unix.O_NOCTTY, 0)
	if err != nil {
		return nil
	}
	f := os.NewFile(uintptr(fd), originsFile)
	defer f.Close()
	const limit = 16 << 10
	if unix.Fstat(fd, &st) != nil || st.Uid != 0 || st.Mode != unix.S_IFREG|0600 || st.Nlink != 1 || st.Size > limit {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) != st.Size {
		return nil
	}
	return parseOrigins(string(data))
}
