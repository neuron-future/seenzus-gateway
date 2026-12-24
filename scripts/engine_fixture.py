"""Small, in-memory copy of the single-layer engine contract for OCI tests."""
import io
from pathlib import Path
import tarfile

ENTRY = "usr/local/bin/seenzus-gateway-engine-entry"
SITE = "opt/venv/lib/python3.14/site-packages/"
DIST = SITE + "homeassistant-2026.12.2.dist-info/METADATA"
TARGET = "/config/deps/ha-2026.12.2-py314"
OLD_ENTRY = b'''#!/bin/sh
set -eu
mkdir -p "$PYTHONPATH"
if [ ! -e /config/configuration.yaml ]; then
    (umask 077; cp /usr/local/share/seenzus-gateway/configuration.yaml /config/configuration.yaml)
fi
exec "$@"
'''


def runtime():
    return dict(Env=["PYTHONPATH=" + TARGET, "UV_CONFIG_FILE=/etc/uv/uv.toml"],
                Entrypoint=["/bin/sh", "/" + ENTRY])


def files():
    return [(ENTRY, (Path(__file__).resolve().parents[1] / "engine/entrypoint.sh").read_bytes()),
            ("etc/uv/uv.toml", f'[pip]\ntarget = "{TARGET}"\n'.encode()),
            (DIST, b"Metadata-Version: 2.4\nName: homeassistant\nVersion: 2026.12.2\n\n")]


def add_files(tar, records, restricted=False):
    for name, data in records:
        item = tarfile.TarInfo(name)
        if name == ENTRY:
            item.mode = 0o600 if restricted else 0o755
        item.size = len(data)
        tar.addfile(item, io.BytesIO(data))


def invalid_identities():
    """Change one fact before either harness recomputes the descriptor chain."""
    for i, key in enumerate(("PYTHONPATH", "UV_CONFIG_FILE")):
        yield "missing-" + key, lambda r, f, i=i: r["Env"].pop(i)
        yield "duplicate-" + key, lambda r, f, i=i: r["Env"].append(r["Env"][i])
        yield "wrong-" + key, lambda r, f, i=i: r["Env"].__setitem__(i, r["Env"][i] + ".old")
    yield "missing-command", lambda r, f: r.pop("Entrypoint")
    yield "other-command", lambda r, f: r.update(Entrypoint=["/bin/sh", "/other"])
    for i, key in enumerate(("script", "uv", "package")):
        yield "missing-" + key, lambda r, f, i=i: f.pop(i)
        yield "duplicate-" + key, lambda r, f, i=i: f.append(("./" + f[i][0], f[i][1]))

    def replace(index, data):
        def change(runtime, records):
            records[index] = (records[index][0], data)
        return change

    yield "legacy", replace(0, OLD_ENTRY)
    yield "other-target", replace(1, files()[1][1].replace(b"12.2", b"12.1"))
    metadata = files()[2][1]
    yield "wrong-version", replace(2, metadata.replace(b"12.2", b"12.1"))
    yield "wrong-package", replace(2, metadata.replace(b"homeassistant", b"other"))
    yield "two-versions", replace(2, metadata.rstrip() + b"\nVersion: 2026.12.2\n")
    yield "second-dist", lambda r, f: f.append((DIST.replace("12.2", "12.1"), metadata))
    yield "case-dist", lambda r, f: f.append((DIST.replace("homeassistant", "HomeAssistant"), metadata))
