package engine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

const probePython = "/opt/venv/bin/python"

// Only the guest's network namespace matters. Use the pinned image without
// mounts or privileges. SO_REUSEADDR matches asyncio after a previous stop.
const bindProbe = `import socket, sys
with socket.socket() as s:
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("127.0.0.1", int(sys.argv[1])))
    s.listen(1)
print("available")`

func (r *ociRuntime) checkBind(ctx context.Context, image string) error {
	check, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	got, err := r.podman(check, "run", "--rm", "--pull=never", "--network", "host",
		"--userns", "keep-id:uid=1000,gid=1000", "--user", "1000:1000",
		"--cap-drop=ALL", "--security-opt", "no-new-privileges", "--read-only",
		"--entrypoint", probePython, image, "-IS", "-c", bindProbe, strconv.Itoa(r.client.EnginePort))
	if err != nil || got != "available" {
		return errors.Join(config.NewError(4, "runtime_http_bind", "Cannot verify that the native engine can bind its loopback port. Check port conflicts and runtime permissions before starting."), err)
	}
	return nil
}

// The pinned entrypoint execs Core as PID 1. /proc/net is shared with
// the host: match listening socket inodes to PID 1, never to a bystander.
// Report every matching endpoint, including Core's recovery default.
// Keep the in-container deadline even if the Podman client disconnects.
const listenerProbe = `import os, sys, time
ports = {8123, int(sys.argv[1])}
deadline = time.monotonic() + 120
while time.monotonic() < deadline:
    sockets = set()
    for fd in os.listdir("/proc/1/fd"):
        try:
            sockets.add(os.readlink("/proc/1/fd/" + fd))
        except FileNotFoundError:
            continue
    listeners = []
    for path in ("/proc/net/tcp", "/proc/net/tcp6"):
        try:
            table = open(path)
        except FileNotFoundError:
            if path.endswith("6"):
                continue
            raise
        with table:
            next(table)
            for line in table:
                row = line.split()
                if row[3] == "0A" and int(row[1].split(":")[1], 16) in ports and "socket:[" + row[9] + "]" in sockets:
                    listeners.append(row[1])
    if listeners:
        print(" ".join(listeners))
        break
    time.sleep(0.25)`

func (r *ociRuntime) checkListener(ctx context.Context, id string) error {
	check, cancel := context.WithTimeout(ctx, 125*time.Second)
	defer cancel()
	got, err := r.podman(check, "exec", id, probePython, "-IS", "-c", listenerProbe, strconv.Itoa(r.client.EnginePort))
	// Linux procfs IPv4 is little-endian on both supported architectures.
	if err != nil || got != fmt.Sprintf("0100007F:%04X", r.client.EnginePort) {
		return errors.Join(config.NewError(4, "runtime_http_listener", "Engine container started but its exclusive loopback listener could not be verified. Check the HTTP configuration, recovery mode and port conflicts."), err)
	}
	return nil
}
