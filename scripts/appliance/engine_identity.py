"""Shared identity checks for the single scratch layer produced by engine/Dockerfile."""
from email.parser import BytesHeaderParser
import hashlib
import tomllib

VERSION = "2026.12.2"
TARGET = f"/config/deps/ha-{VERSION}-py314"
ENTRY = "usr/local/bin/seenzus-gateway-engine-entry"
# Installed appliances have no source checkout. Update together with engine/entrypoint.sh.
ENTRY_SHA256 = "b334132a29b192f7f7f43216bccad9a42639e9bd683233e7ae44a90adf4969d6"
UV = "etc/uv/uv.toml"
SITE = "opt/venv/lib/python3.14/site-packages/"
DIST = f"homeassistant-{VERSION}.dist-info"
METADATA = SITE + DIST + "/METADATA"


def check_config(config):
    runtime = config.get("config")
    if not isinstance(runtime, dict) or runtime.get("Entrypoint") != ["/bin/sh", "/" + ENTRY]:
        raise ValueError("Unexpected engine entrypoint")
    env = runtime.get("Env")
    if not isinstance(env, list) or not all(isinstance(item, str) and "=" in item for item in env):
        raise ValueError("Missing or invalid engine environment")
    for key, value in (("PYTHONPATH", TARGET), ("UV_CONFIG_FILE", "/" + UV)):
        if [item for item in env if item.partition("=")[0] == key] != [key + "=" + value]:
            raise ValueError("Missing or ambiguous engine path: " + key)


def checked_members(archive):
    """Consume the whole iterator. Never unpack layer paths onto the host."""
    required = {ENTRY, UV, METADATA}
    seen = set()
    for member in archive:
        path = member.name.removeprefix("./")
        if path == "." and member.isdir():
            continue
        if any(part in ("", ".", "..") for part in path.split("/")):
            raise ValueError("Ambiguous engine file path")
        if path.startswith(SITE):
            package = path[len(SITE):].partition("/")[0]
            key = package.casefold()
            if key.startswith("homeassistant-") and key.endswith(".dist-info") and package != DIST:
                raise ValueError("Conflicting Home Assistant distribution")
        if path in required:
            if (path in seen or not member.isfile() or not 0 < member.size <= 4 << 20
                    or member.uid or member.gid or member.mode & 0o022):
                raise ValueError("Invalid or duplicate engine file: " + path)
            seen.add(path)
            data = archive.extractfile(member).read()
            if path == ENTRY:
                if member.mode != 0o755 or hashlib.sha256(data).hexdigest() != ENTRY_SHA256:
                    raise ValueError("Unexpected engine file mode or entrypoint content")
            elif path == UV:
                if tomllib.loads(data.decode()) != {"pip": {"target": TARGET}}:
                    raise ValueError("Unexpected uv target")
            else:
                headers = BytesHeaderParser().parsebytes(data)
                if (headers.defects or headers.get_all("Name") != ["homeassistant"]
                        or headers.get_all("Version") != [VERSION]):
                    raise ValueError("Unexpected Home Assistant metadata")
        yield path, member
    if seen != required:
        raise ValueError("Missing engine file")
