#!/bin/sh
set -eu
# uv explicitly chmods new Unix locks to 0666 even under umask 077.
# Run before importing anything from the persistent dependency tree.
python -IS - <<'PY'
import os
import re
import stat
import tomllib

with open("/etc/uv/uv.toml", "rb") as config:
    target = tomllib.load(config)["pip"]["target"]
if target != os.environ["PYTHONPATH"] or not re.fullmatch(r"/config/deps/ha-[0-9]+[.][0-9]+[.][0-9]+-py314", target):
    raise SystemExit("Unexpected HA dependency target")

directory = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
parent = os.open("/config", directory)
for name in target.split("/")[2:]:
    try:
        os.mkdir(name, 0o700, dir_fd=parent)
    except FileExistsError:
        pass
    parent = os.open(name, directory, dir_fd=parent)
    info = os.fstat(parent)
    if info.st_uid != os.geteuid() or info.st_mode & 0o022:
        raise SystemExit(f"Unsafe HA dependency directory: {name}")

flags = os.O_NOFOLLOW | os.O_NONBLOCK
try:
    fd = os.open(".lock", flags | os.O_CREAT | os.O_EXCL | os.O_RDWR, 0o600, dir_fd=parent)
except FileExistsError:
    fd = os.open(".lock", flags | os.O_PATH, dir_fd=parent)
lock = os.fstat(fd)
if (lock.st_mode != stat.S_IFREG | 0o600 or lock.st_uid != os.geteuid()
        or lock.st_gid != os.getegid() or lock.st_size or lock.st_nlink != 1):
    raise SystemExit(f"Unsafe {target}/.lock; stop the engine and review the dependency tree offline")
PY
if [ ! -e /config/configuration.yaml ]; then
    (umask 077; cp /usr/local/share/seenzus-gateway/configuration.yaml /config/configuration.yaml)
fi
exec "$@"
