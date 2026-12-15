"""Trim wheel data in the builder, retaining every integration's Python files."""
from importlib import metadata
from pathlib import Path
import json
import os
import sysconfig
from packaging.requirements import Requirement

site = Path(sysconfig.get_path("purelib"))
components = site / "homeassistant" / "components"
languages = set(os.environ.get('SEENZUS_GATEWAY_LANGUAGES', 'en,zh-Hans').split(',')) | {'en','zh-Hans'}
for translation in components.glob("*/translations/*.json"):
    if translation.stem not in languages:
        translation.unlink()

requirement, = json.loads((components / "frontend/manifest.json").read_text())["requirements"]
req = Requirement(requirement)
pin, = req.specifier
assert req.name == "home-assistant-frontend" and pin.operator == "=="
assert not (site / "hass_frontend").exists()
package = site / "hass_frontend"
package.mkdir()
(package / "__init__.py").write_text("from pathlib import Path\n\n\ndef where() -> Path:\n    return Path(__file__).parent\n")
# HA registers these static routes during startup. No UI bundle is included.
for name in ["index.html", "authorize.html", "onboarding.html", "service_worker.js",
             "sw-modern.js", "sw-modern.js.map", "sw-legacy.js", "sw-legacy.js.map", "robots.txt"]:
    (package / name).touch()
for name in ["static", "frontend_latest", "frontend_es5"]:
    (package / name).mkdir()
info = site / f"home_assistant_frontend-{pin.version}.dist-info"
info.mkdir()
(info / "METADATA").write_text(f"Metadata-Version: 2.1\nName: {req.name}\nVersion: {pin.version}\nSummary: Local headless seenzus-gateway stub\n")
assert metadata.version(req.name) == pin.version
