"""Regenerate the pinned search index from the local release image (metadata only)."""
import json
import os
from pathlib import Path
import shutil
import subprocess

docker = shutil.which("docker") or str(
    Path(os.environ["LOCALAPPDATA"]) / "Programs/DockerDesktop/resources/bin/docker.exe"
)
query = """
import json
import pathlib
import sysconfig
base = pathlib.Path(sysconfig.get_path("purelib")) / "homeassistant/components"
items = [json.loads(p.read_bytes()) for p in sorted(base.glob("*/manifest.json"))]
print(json.dumps([[m["domain"], m["name"]] for m in items], ensure_ascii=True))
"""
image = "seenzus-gateway-engine:2026.12.2"
items = json.loads(subprocess.check_output(
    [docker, "run", "--rm", "--network", "none", "--pull", "never",
     "--entrypoint", "python", image, "-c", query]
))
assert len(items) == 1600
dest = Path(__file__).with_name("builtins.json")
dest.write_text("[\n" + ",\n".join(json.dumps(pair, ensure_ascii=False) for pair in items) + "\n]\n",
                encoding="utf-8", newline="\n")
