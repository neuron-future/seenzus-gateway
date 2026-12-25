"""Attest the local external containerd used by the Docker containerd image store."""
import os
from pathlib import Path
import re
import socket
import stat
import struct
import tomllib

from .gpt import require

ADDRESS = "/run/containerd/containerd.sock"
DOCKER_SOCKET = Path("/run/docker.sock")
DOCKER = Path("/var/lib/docker")
ROOT = Path("/var/lib/containerd")
META = "io.containerd.metadata.v1.bolt/meta.db"
OVERLAY = "io.containerd.snapshotter.v1.overlayfs"
CONTENT = "io.containerd.content.v1.content"


def check_process(proc, protected):
    exe = Path("/usr/bin/containerd")
    protected(exe)
    require((proc / "exe").samefile(exe), "foreign containerd")
    args = (proc / "cmdline").read_bytes().rstrip(b"\0").split(b"\0")
    require(args in ([b"containerd"], [b"/usr/bin/containerd"]), "custom containerd arguments")
    config = Path("/etc/containerd/config.toml")
    if config.exists() or config.is_symlink():
        protected(config)
        conf = tomllib.loads(config.read_text())
        require(not conf or conf == {"disabled_plugins": ["cri"]}, "custom containerd config")
    db = ROOT / META
    protected(db)
    require(any(fd.samefile(db) for fd in (proc / "fd").iterdir()
                if os.readlink(fd) == str(db)), "containerd metadata root mismatch")


def exports(detail):
    result = {}
    for row in re.split(r"(?m)^Type:\s+", detail)[1:]:
        kind = row.splitlines()[0].strip()
        if kind not in ("io.containerd.snapshotter.v1", "io.containerd.content.v1"):
            continue
        plugin, = re.findall(r"(?m)^ID:\s+(\S+)", row)
        name = kind + "." + plugin
        if name in (OVERLAY, CONTENT):
            require(name not in result and "Error:" not in row, "unavailable storage plugin")
            root, = re.findall(r"(?m)^[ \t]+root[ \t]+(\S+)", row)
            result[name] = root
    return result


def docker_process(run, protected):
    pid = int(run("systemctl", "show", "--value", "-p", "MainPID", "docker.service"))
    require(pid > 1, "inactive Docker service")
    proc = Path("/proc") / str(pid)
    exe = Path("/usr/bin/dockerd")
    protected(exe)
    require((proc / "exe").samefile(exe), "foreign dockerd")
    st = DOCKER_SOCKET.lstat()
    require(stat.S_ISSOCK(st.st_mode) and st.st_uid == 0 and not st.st_mode & 0o002,
            "unsafe Docker socket")
    # With docker.socket activation SO_PEERCRED may identify PID 1. Check
    # the kernel credentials of the process actually writing the response.
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as sock:
        sock.settimeout(5)
        sock.setsockopt(socket.SOL_SOCKET, socket.SO_PASSCRED, 1)
        sock.connect(str(DOCKER_SOCKET))
        sock.sendall(b"HEAD /_ping HTTP/1.0\r\nHost: localhost\r\n\r\n")
        first, controls, flags, _ = sock.recvmsg(1, socket.CMSG_SPACE(12))
        peers = [struct.unpack("3i", data)[:2] for level, kind, data in controls
                 if level == socket.SOL_SOCKET and kind == socket.SCM_CREDENTIALS]
        require(first == b"H" and not flags & socket.MSG_CTRUNC and peers == [(pid, 0)],
                "Docker socket responder mismatch")
    return proc


def check_view(proc):
    for path in (DOCKER_SOCKET, Path(ADDRESS), DOCKER):
        require((proc / "root" / path.relative_to("/")).samefile(path), "different dockerd view")


def storage_root(run, protected):
    info = run("docker", "info", "--format",
               "{{.DockerRootDir}} {{.Driver}} {{.Containerd.Address}}").split()
    require(info == [DOCKER.as_posix(), "overlayfs", ADDRESS], "unexpected Docker storage")
    docker = docker_process(run, protected)
    check_view(docker)
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as sock:
        sock.settimeout(5)
        sock.connect(ADDRESS)
        pid, uid, _ = struct.unpack("3i", sock.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
        require(uid == 0 and pid > 0, "untrusted containerd endpoint")
        proc = Path("/proc") / str(pid)
        check_process(proc, protected)
        detail = run("ctr", "--address", ADDRESS, "plugins", "ls", "-d")
        require(exports(detail) == {name: (ROOT/name).as_posix() for name in (OVERLAY, CONTENT)},
                "containerd plugin roots")
        # Refuse split stores under the daemon root instead of charging the
        # default volume for writes to another mount or snapshotter.
        volume = protected(ROOT, True).st_dev
        for rel in (META, OVERLAY, OVERLAY+"/snapshots", CONTENT, CONTENT+"/blobs",
                    CONTENT+"/blobs/sha256", CONTENT+"/ingest", "tmpmounts"):
            path = ROOT / rel
            if path.exists() or path.is_symlink():
                require(protected(path, rel != META).st_dev == volume and
                        (proc / "root" / path.relative_to("/")).samefile(path),
                        "split containerd store")
        check_process(proc, protected)
        require(docker_process(run, protected) == docker, "Docker service changed")
        check_view(docker)
        return ROOT
