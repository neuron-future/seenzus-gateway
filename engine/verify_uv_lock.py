"""Run inside the local engine image as root with --network none and empty /config."""
import os
from pathlib import Path
import stat
import subprocess
import sys
import zipfile

entry = "/usr/local/bin/seenzus-gateway-engine-entry"
target = Path("/config/deps/ha-2026.12.2-py314")
lock = target / ".lock"


def verify():
    info = lock.lstat()
    assert info.st_mode == stat.S_IFREG | 0o600
    assert info.st_uid == info.st_gid == info.st_size == 0 and info.st_nlink == 1
    assert list(Path("/config").rglob("*.lock")) == [lock]
    return info.st_ino


if len(sys.argv) == 2:
    assert os.getuid() == 0 and not any(Path("/config").iterdir())
    os.umask(int(sys.argv[1], 8))
    os.environ["UV_OFFLINE"] = "true"
    subprocess.run(["uv", "--version"], check=True)
    for step in ("cold", "restart"):
        subprocess.run(["/bin/sh", entry, sys.executable, __file__, step, sys.argv[1]], check=True)
        if step == "cold":
            inode = verify()
        assert verify() == inode
    print("PASS", sys.argv[1], lock, inode)
else:
    from homeassistant.util.package import install_package

    inode = verify()
    wheel = Path("/tmp/lockfixture-1.0-py3-none-any.whl")
    dist = "lockfixture-1.0.dist-info/"
    with zipfile.ZipFile(wheel, "w") as z:
        z.writestr("lockfixture.py", "")
        z.writestr(dist + "WHEEL", "Wheel-Version: 1.0\nRoot-Is-Purelib: true\nTag: py3-none-any\n")
        z.writestr(dist + "METADATA", "Metadata-Version: 2.1\nName: lockfixture\nVersion: 1.0\n")
        z.writestr(dist + "RECORD", "".join(i + ",,\n" for i in z.namelist() + [dist + "RECORD"]))
    assert install_package(str(wheel))
    assert (target / "lockfixture.py").is_file() and verify() == inode
    assert not install_package("missing-offline-lockfixture==1.0")
    assert verify() == inode
