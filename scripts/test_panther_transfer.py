"""Exercise the offline transfer example without Docker, SSH or a board."""
import json
from pathlib import Path
import re
import tempfile
import unittest
from unittest.mock import patch

import build_panther_x2 as kit


class Transfer(unittest.TestCase):
    def test_offline_example(self):
        doc = (kit.ROOT / "docs/PANTHER_X2.md").read_text(encoding="utf-8")
        command, = [line for line in doc.splitlines() if "scp.exe" in line]
        sources = re.findall(r'"\$d/([^"]+)"', command)
        meta = dict(Id="sha256:" + "1" * 64, Os="linux", Architecture="arm64")
        with tempfile.TemporaryDirectory() as tmp:
            dest = Path(tmp).resolve() / "batch"
            with (patch.object(kit, "OUT", dest),
                  patch("sys.argv", ["build_panther_x2.py"]),
                  patch.object(kit, "run", return_value=json.dumps([meta])),
                  patch.object(kit, "compile_binary", side_effect=lambda p, v: p.write_bytes(b"bin") and b"bin"),
                  patch.object(kit.engine_packages, "extract", return_value=b"inventory"),
                  patch.object(kit, "export_engine", side_effect=lambda p, *_: (p / kit.ENGINE).write_bytes(b"engine"))):
                kit.main()
            received = {name: (dest / name).read_bytes() for name in sources}
            expected = received.pop(kit.SUMS)
            self.assertCountEqual(sources, [p.name for p in dest.iterdir()])

            def verify(files):
                return kit.checksums({n: kit.policy.sha(b) for n, b in files.items()}) == expected

            self.assertTrue(verify(received))
            for name in received:
                partial = received.copy()
                partial.pop(name)
                self.assertFalse(verify(partial))
                self.assertFalse(verify({**received, name: b"other batch"}))


if __name__ == "__main__":
    unittest.main()
