import json
import pathlib
import sys
from packaging.requirements import Requirement
from packaging.utils import canonicalize_name
from homeassistant.bootstrap import (
    CORE_INTEGRATIONS,
    DEFAULT_INTEGRATIONS,
    LOGGING_AND_HTTP_DEPS_INTEGRATIONS,
)

base = pathlib.Path(sys.prefix) / "lib" / f"python{sys.version_info.major}.{sys.version_info.minor}" / "site-packages" / "homeassistant" / "components"
# Onboarding starts these integrations dynamically, outside its manifest
# dependency graph. Install their own requirements before going offline.
offline = {"google_translate": "gtts", "radio_browser": "radios", "met": "pymetno"}
offline.update({"zeroconf": "zeroconf", "ssdp": "async-upnp-client"})
seed = (
    DEFAULT_INTEGRATIONS
    | CORE_INTEGRATIONS
    | LOGGING_AND_HTTP_DEPS_INTEGRATIONS
    | {"http", "api", "websocket_api", "config", "onboarding", "recorder", "mqtt", "webhook"}
    | set(offline)
)

seen: set[str] = set()
queue = list(seed - {"sentry"})
reqs: set[str] = {"numpy", "zlib-ng"}
# The reviewed Midea integration declares only lupa. Keep that on demand,
# but supply its undeclared file I/O and Crypto imports in the base image.
reqs.update({"aiofiles", "pycryptodome"})

# Backup requests the Supervisor client at startup even without a Supervisor.
# Keep its version aligned with the matching upstream manifest.
supervisor = json.loads((base / "hassio/manifest.json").read_text())
reqs.update(r for r in supervisor["requirements"] if canonicalize_name(Requirement(r).name) == "aiohasupervisor")

while queue:
    domain = queue.pop(0)
    if domain in seen:
        continue
    seen.add(domain)
    manifest_file = base / domain / "manifest.json"
    if domain not in offline and not manifest_file.exists():
        continue
    manifest = json.loads(manifest_file.read_text(encoding="utf-8"))
    if domain in offline and offline[domain] not in {
        canonicalize_name(Requirement(r).name) for r in manifest.get("requirements", [])
    }:
        raise ValueError(f"Missing offline requirement for {domain}")
    reqs.update(r for r in manifest.get("requirements", [])
                if canonicalize_name(Requirement(r).name) != "home-assistant-frontend")
    queue.extend(manifest.get("dependencies", []))

out = pathlib.Path("/tmp/base-reqs.txt")
out.write_text("\n".join(sorted(reqs)) + "\n", encoding="utf-8")
print(f"Extracted {len(reqs)} base requirements across {len(seen)} domains")
