"""Test the engine recipe without installing the upstream application."""
import json
from pathlib import Path
import sys
import unittest

ROOT = Path(__file__).resolve().parents[1]


class OfflineRequirements(unittest.TestCase):
    def extract(self, requirements):
        from types import ModuleType
        from unittest.mock import patch
        bootstrap = ModuleType("homeassistant.bootstrap")
        bootstrap.DEFAULT_INTEGRATIONS = bootstrap.CORE_INTEGRATIONS = set()
        bootstrap.LOGGING_AND_HTTP_DEPS_INTEGRATIONS = set()
        script = ROOT / "engine/extract_base_reqs.py"
        code = compile(script.read_bytes(), str(script), "exec")
        output = []

        def read(path, **kwargs):
            domain = path.parent.name
            deps = ["auth", "http"] if domain == "onboarding" else []
            return json.dumps(dict(requirements=requirements.get(domain, []), dependencies=deps))

        with (patch.dict(sys.modules, {"homeassistant": ModuleType("homeassistant"),
                                      "homeassistant.bootstrap": bootstrap}),
              patch.object(Path, "exists", return_value=True),
              patch.object(Path, "read_text", read),
              patch.object(Path, "write_text", lambda path, data, **kw: output.extend(data.splitlines()))):
            exec(code, {})
        return output

    def test_offline_integrations(self):
        constrained = {"google_translate": ["gTTS==2.5.4"], "radio_browser": ["radios==2.0.1"],
                       "met": ["PyMetno==0.14.0"], "zeroconf": ["zeroconf==0.154.0"]}
        # SSDP gets its version directly from the component manifest.
        manifests = {**constrained, "ssdp": ["async-upnp-client==0.0.0"]}
        output = self.extract(manifests)
        pins = (ROOT / "engine/constraints-2026.12.2.txt").read_text().splitlines()
        for name in ("aiofiles", "pycryptodome"):
            self.assertIn(name, output)
            self.assertEqual(sum(line.startswith(name + "==") for line in pins), 1)
        self.assertNotIn("lupa", output)
        for requirement, in manifests.values():
            self.assertEqual(output.count(requirement), 1)
        for requirement, in constrained.values():
            self.assertEqual(pins.count(requirement), 1)
        for requirement in ("click==8.1.8", "xmltodict==0.14.2"):
            self.assertEqual(pins.count(requirement), 1)
        for missing in manifests:
            with self.subTest(missing=missing), self.assertRaises(ValueError):
                self.extract({**manifests, missing: []})


if __name__ == "__main__":
    unittest.main()
