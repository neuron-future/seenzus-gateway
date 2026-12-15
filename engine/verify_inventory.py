"""Runs in the tested image. Only package names, measurements and digests leave the container."""
import hashlib
from importlib import metadata, util
import json
from pathlib import Path
import shutil
import subprocess
import sysconfig
import time

site = Path(sysconfig.get_path("purelib"))
comp = site / "homeassistant/components"
def python_inventory(root):
    sources = sorted(root.rglob("*.py"))
    digest = hashlib.sha256()
    for source in sources:
        digest.update(source.relative_to(root).as_posix().encode() + b"\x00")
        digest.update(hashlib.sha256(source.read_bytes()).digest())
    return len(sources), digest.hexdigest()

components_count, components_hash = python_inventory(comp)
core_count, core_hash = python_inventory(comp.parent)
paths = [site, Path("/config/deps")]
frontends = {str(folder):sum(p.stat().st_size for p in folder.rglob("*") if p.is_file())
             for root in paths for folder in root.rglob("hass_frontend") if folder.is_dir()}
def du(path):
    return int(subprocess.check_output(["du","-sm",path]).split()[0])
start = time.perf_counter()
import numpy
elapsed = (time.perf_counter()-start)*1000
print(json.dumps({
    "manifests":len(list(comp.glob("*/manifest.json"))),"pyFiles":components_count,"pyDigest":components_hash,
    "corePyFiles":core_count,"corePyDigest":core_hash,
    "languages":sorted({p.stem for p in comp.glob("*/translations/*.json")}),
    "numpy":{"version":numpy.__version__,"path":numpy.__file__,"importMs":round(elapsed,2)},
    "authBootstrap":{name:spec.origin if (spec:=util.find_spec(module)) else None
                     for name,module in [("pyotp","pyotp"),("PyQRCode","pyqrcode")]},
    "venvPyc":len(list(Path("/opt/venv").rglob("*.pyc"))),"pip":util.find_spec("pip") is not None,
    "ffmpeg":shutil.which("ffmpeg"),"frontends":frontends,"frontendVersion":metadata.version("home-assistant-frontend"),
    "packages":{d.metadata["Name"].lower().replace("_","-"):d.version for d in metadata.distributions() if d.metadata["Name"]},
    "duMiB":{str(p):du(p) for p in [Path("/opt/venv"),Path("/usr"),Path("/opt/venv/bin"),site,comp,site/"homeassistant",
        site/"numpy",site/"numpy.libs",site/"grpc",site/"botocore",site/"cryptography",site/"sqlalchemy",
        site/"PIL",site/"hass_frontend",Path("/config/deps")] if p.exists()},
    "bundledCustomComponents":[str(p) for root in [site,Path("/usr/local/share")] for p in root.glob("**/custom_components/*/manifest.json")],
}))
