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
	return readOrigins("/")
}

// Resolve each component relative to its pinned parent. NO_XDEV also
// rejects bind mounts on the same filesystem. Never retry with openat.
func openOriginChild(parent int, name string, flags uint64) (int, error) {
	return unix.Openat2(parent, name, &unix.OpenHow{
		Flags:   flags | unix.O_CLOEXEC | unix.O_NONBLOCK | unix.O_NOCTTY,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
}

func readOrigins(root string) map[string]string {
	anchor, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil
	}
	defer unix.Close(anchor)
	parent, err := openOriginChild(anchor, "etc", unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return nil
	}
	defer unix.Close(parent)
	var st unix.Stat_t
	if unix.Fstat(parent, &st) != nil || st.Uid != 0 || st.Mode&0022 != 0 {
		return nil
	}
	fd, err := openOriginChild(parent, originsFile, unix.O_RDONLY)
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
