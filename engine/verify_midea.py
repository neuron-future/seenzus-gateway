"""Offline import/form gate. Only the reviewed archive and declared lupa are supplied."""
import ast
import asyncio
import hashlib
from importlib import import_module
import json
from pathlib import Path
import sys
import tempfile
from zipfile import ZipFile

from verify_discovery import check

COMMIT = "116515622725f5ec67893a6ec40f70697c20f864"
DIGEST = "e0282277c274c085978ea46486904dcfa68ab815406164d2bf41f8e7d4accb05"
PREFIX = f"midea_auto_cloud-{COMMIT}/custom_components/midea_auto_cloud/"
EXTERNAL = {"homeassistant", "aiohttp", "requests", "ifaddr", "voluptuous",
            "Crypto", "aiofiles", "lupa"}


def publish(dest):
    archive = Path(sys.argv[1])
    with archive.open("rb") as stream:
        if hashlib.file_digest(stream, "sha256").hexdigest() != DIGEST:
            raise ValueError("Unexpected Midea archive")
        external = set()
        with ZipFile(stream) as bundle:
            for name in bundle.namelist():
                if name.endswith(".py"):
                    for node in ast.walk(ast.parse(bundle.read(name), filename=name)):
                        if isinstance(node, ast.Import):
                            external.update(alias.name.split(".")[0] for alias in node.names)
                        elif isinstance(node, ast.ImportFrom) and not node.level:
                            external.add(node.module.split(".")[0])
                if name.startswith(PREFIX) and not name.endswith("/"):
                    target = dest / name.removeprefix(PREFIX)
                    target.parent.mkdir(exist_ok=True, parents=True)
                    target.write_bytes(bundle.read(name))
    manifest = json.loads((dest / "manifest.json").read_text())
    assert manifest["requirements"] == ["lupa>=2.0"]
    external -= sys.stdlib_module_names
    assert external == EXTERNAL, external


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as tmp:
        asyncio.run(check(Path(tmp), publish))
    # Do not pre-import dependencies ahead of the real first user form.
    for module in sorted(EXTERNAL):
        import_module(module)
    print("PASS: reviewed Midea imports", sorted(EXTERNAL))
