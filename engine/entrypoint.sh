#!/bin/sh
set -eu
# uv explicitly chmods new Unix locks to 0666 even under umask 077.
# Run before importing anything from the persistent dependency tree.
python -IS - "${1-}" <<'PY'
import fcntl
import os
import re
import stat
import sys
import tomllib

os.umask(0o077)
migrate = sys.argv[1] == "--migrate-personal-uv-lock"
uid, gid = os.geteuid(), os.getegid()
with open("/etc/uv/uv.toml", "rb") as config:
    target = tomllib.load(config)["pip"]["target"]
if target != os.environ["PYTHONPATH"] or not re.fullmatch(r"/config/deps/ha-[0-9]+[.][0-9]+[.][0-9]+-py314", target):
    raise SystemExit("Unexpected HA dependency target")

directory = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
parent = os.open("/config", directory)
base = os.fstat(parent)
if base.st_mode & stat.S_ISGID and base.st_gid != gid:
    raise SystemExit("Unsafe inherited group on /config")

def mount_id(fd):
    with open(f"/proc/self/fdinfo/{fd}") as info:
        return next(line for line in info if line.startswith("mnt_id:"))

if migrate:
    if not uid or target != "/config/deps/ha-2026.12.2-py314":
        raise SystemExit("Offline migration requires the original non-root engine user and version")
    mount = mount_id(parent)
    if (base.st_uid, base.st_gid) != (uid, gid) or base.st_mode & 0o022:
        raise SystemExit("Unsafe personal config directory")
for name in target.split("/")[2:]:
    if not migrate:
        try:
            os.mkdir(name, 0o700, dir_fd=parent)
        except FileExistsError:
            pass
    parent = os.open(name, directory, dir_fd=parent)
    info = os.fstat(parent)
    if (info.st_uid != uid or info.st_mode & 0o022
            or (info.st_mode & stat.S_ISGID and info.st_gid != gid)
            or (migrate and (info.st_gid != gid or mount_id(parent) != mount))):
        raise SystemExit(f"Unsafe HA dependency directory: {name}")

flags = os.O_NOFOLLOW | os.O_NONBLOCK
if migrate:
    fd = os.open(".lock", flags | os.O_PATH, dir_fd=parent)
    old = os.fstat(fd)
    if (old.st_mode != stat.S_IFREG | 0o666 or old.st_uid != uid or old.st_gid != gid
            or old.st_size or old.st_nlink != 1 or mount_id(fd) != mount):
        raise SystemExit("Unexpected personal uv lock")
    fd = os.open(f"/proc/self/fd/{fd}", os.O_RDONLY)
    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    if os.fstat(fd) != old:
        raise SystemExit("Personal uv lock changed")
    os.fchmod(fd, 0o600)
    if not os.path.samestat(old, os.stat(".lock", dir_fd=parent, follow_symlinks=False)):
        raise SystemExit("Personal uv lock replaced")
else:
    try:
        fd = os.open(".lock", flags | os.O_CREAT | os.O_EXCL | os.O_RDWR, 0o600, dir_fd=parent)
    except FileExistsError:
        fd = os.open(".lock", flags | os.O_PATH, dir_fd=parent)
lock = os.fstat(fd)
if (lock.st_mode != stat.S_IFREG | 0o600 or lock.st_uid != os.geteuid()
        or lock.st_gid != os.getegid() or lock.st_size or lock.st_nlink != 1):
    raise SystemExit(f"Unsafe {target}/.lock; stop the engine and review the dependency tree offline")
PY
if [ "${1-}" = "--migrate-personal-uv-lock" ]; then
    exit 0
fi
if [ ! -e /config/configuration.yaml ]; then
    [ -z "${SEENZUS_LOOPBACK_PORT:-}" ] || exit 1
    (umask 077; cp /usr/local/share/seenzus-gateway/configuration.yaml /config/configuration.yaml)
fi
if [ -n "${SEENZUS_LOOPBACK_PORT:-}" ]; then
    # Host networking has no port publishing boundary. Validate on every
    # launch, including restarts. Do not resolve includes or print YAML.
    python -I - <<'PY'
import os
import yaml

def mapping(node):
    if not isinstance(node, yaml.MappingNode) or node.tag != "tag:yaml.org,2002:map":
        raise ValueError
    result = {}
    for key, value in node.value:
        if key.tag != "tag:yaml.org,2002:str" or key.value in result:
            raise ValueError
        result[key.value] = value
    return result

try:
    with open("/config/configuration.yaml", encoding="utf-8") as stream:
        root = mapping(yaml.compose(stream, Loader=yaml.SafeLoader))
    if any(k.startswith(("http ", "homeassistant ")) for k in root):
        raise ValueError
    if "homeassistant" in root and "packages" in mapping(root["homeassistant"]):
        raise ValueError
    http = mapping(root["http"])
    host, port = http["server_host"], http["server_port"]
    if (host.tag != "tag:yaml.org,2002:str" or host.value != "127.0.0.1"
            or port.tag != "tag:yaml.org,2002:int" or port.value != os.environ["SEENZUS_LOOPBACK_PORT"]):
        raise ValueError
except Exception:
    raise SystemExit("A direct loopback HTTP configuration is required for host networking") from None
PY
fi
exec "$@"
