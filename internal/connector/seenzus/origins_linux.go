package seenzus

import (
	"io"
	"os"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"golang.org/x/sys/unix"
)

const originsFile = "seenzus-gateway-origins.conf"
const trustFile = "seenzus-gateway-trusted-environments.conf"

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
	data, err := readMachinePolicy(root, originsFile)
	if err != nil {
		return nil
	}
	return parseOrigins(string(data))
}

func machineTrust(root string) map[string]bool {
	if !config.MachineGateway(root) {
		return nil
	}
	return readMachineTrust("/")
}

// Only an absent file permits the environment alone to authorize a label.
// An unreadable or invalid policy is an explicit empty allowlist.
func readMachineTrust(root string) map[string]bool {
	data, err := readMachinePolicy(root, trustFile)
	if err == unix.ENOENT {
		return nil
	}
	if err != nil {
		return map[string]bool{}
	}
	list := strings.TrimSuffix(string(data), "\n")
	allowed := make(map[string]bool)
	for label := range strings.SplitSeq(list, ",") {
		if !environmentLabel.MatchString(label) || label == "custom" || environments[label] != "" || allowed[label] {
			return map[string]bool{}
		}
		allowed[label] = true
	}
	return allowed
}

func readMachinePolicy(root, name string) ([]byte, error) {
	anchor, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, os.ErrPermission
	}
	defer unix.Close(anchor)
	parent, err := openOriginChild(anchor, "etc", unix.O_RDONLY|unix.O_DIRECTORY)
	if err != nil {
		return nil, os.ErrPermission
	}
	defer unix.Close(parent)
	var st unix.Stat_t
	if unix.Fstat(parent, &st) != nil || st.Uid != 0 || st.Mode&0022 != 0 {
		return nil, os.ErrPermission
	}
	fd, err := openOriginChild(parent, name, unix.O_RDONLY)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	const limit = 16 << 10
	if unix.Fstat(fd, &st) != nil || st.Uid != 0 || st.Mode != unix.S_IFREG|0600 || st.Nlink != 1 || st.Size > limit {
		return nil, os.ErrPermission
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) != st.Size {
		return nil, os.ErrPermission
	}
	return data, nil
}
