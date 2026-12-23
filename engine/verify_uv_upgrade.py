"""Run as root in the isolated engine image with an empty tmpfs /config."""
import fcntl
import os
from pathlib import Path
import subprocess

entry = "/usr/local/bin/seenzus-gateway-engine-entry"
offline = "--migrate-personal-uv-lock"
base = Path("/config")
target = Path(os.environ["PYTHONPATH"])
lock = target / ".lock"


def run(user, action, ok):
    result = subprocess.run(["/bin/sh", entry, action], user=user, group=user,
                            extra_groups=[], umask=0o200)
    assert (result.returncode == 0) == ok, (user, action, result.returncode)


assert not any(base.iterdir())
os.chown(base, 0, 1234)
base.chmod(0o2700)
run(0, "true", False)
assert not any(base.iterdir())
os.chown(base, 0, 0)
base.chmod(0o700)
run(0, "true", True)
assert lock.stat().st_gid == 0 and lock.stat().st_mode & 0o777 == 0o600
lock.rename("/config/initial-lock")
(base / "configuration.yaml").rename(base / "initial-config")
os.chown(target, 0, 1000)
target.chmod(0o2700)
run(0, "true", False)
assert not lock.exists()
target.chmod(0o700)
run(0, "true", True)
assert lock.stat().st_gid == 0 and lock.stat().st_mode & 0o777 == 0o600
(base / "configuration.yaml").rename(base / "second-config")
lock.chmod(0o666)
run(0, offline, False)
assert lock.stat().st_mode & 0o777 == 0o666
for path in (base, target.parent, target, lock):
    os.chown(path, 1000, 1000)
base.chmod(0o700)
inode = lock.stat().st_ino
run(1000, "true", False)
with lock.open() as handle:
    fcntl.flock(handle, fcntl.LOCK_EX)
    run(1000, offline, False)
lock.write_bytes(b"x")
run(1000, offline, False)
assert lock.read_bytes() == b"x" and lock.stat().st_mode & 0o777 == 0o666
lock.write_bytes(b"")
run(1000, offline, True)
assert not (base / "configuration.yaml").exists()
run(1000, "true", True)
st = lock.stat()
assert (st.st_ino, st.st_uid, st.st_gid, st.st_mode & 0o777) == (inode, 1000, 1000, 0o600)
print("PASS personal offline upgrade, busy/data/root rejection, /config and target setgid, different directory gid and umask 0200")
