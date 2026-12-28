"""Exercise the offline transfer example without Docker, SSH or a board."""
import json
from pathlib import Path
import re
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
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

    def test_build_flavor_rejects_wrong_pin_and_implicit_activation(self):
        ref = kit.oci.REPO+"@sha256:"+"a"*64
        with patch.dict(kit.os.environ, {"OTA_PUBLIC_KEY_HEX": "1"*64}), \
                patch.object(kit, "run", side_effect=AssertionError("unexpected build")):
            for trial, release in ((True, ref), (False, ref), (True, None)):
                with self.assertRaises(ValueError):
                    kit.compile_binary(None, "fixture", trial=trial, release=release)

    def test_trial_is_offline_and_separate(self):
        from test_appliance import engine
        inputs = engine()
        image = json.loads(inputs["platform_manifest"])["config"]["digest"]
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp).resolve()
            (base/kit.ENGINE).write_bytes(inputs["archive"].getvalue())
            (base/kit.engine_packages.NAME).write_bytes(inputs["packages"])
            (base/"platform.json").write_bytes(inputs["platform_manifest"])

            def build(path, version, *, trial):
                self.assertTrue(trial)
                path.write_bytes(b"internal")
                return path.read_bytes()
            args = ["kit", "--xiaomi-home-trial", "--trial-input", str(base), "--engine-ref", image]
            with patch.object(kit, "OUT", base/"public"), patch("sys.argv", args), \
                    patch.object(kit, "compile_binary", side_effect=build), \
                    patch.object(kit, "run", side_effect=AssertionError("unexpected Docker")):
                with patch("sys.argv", args[:-1]+["sha256:"+"0"*64]), self.assertRaises(ValueError):
                    kit.main()
                self.assertFalse((base/"public-internal-only").exists())
                kit.main()
                self.assertFalse((base/"public").exists())
                out = base/"public-internal-only"
                self.assertEqual((out/kit.BINARY).read_bytes(), b"internal")
                self.assertEqual((out/kit.ENGINE).read_bytes(), (base/kit.ENGINE).read_bytes())
                self.assertEqual(len(list(out.glob("*xiaomi-trial*.tar.gz"))), 1)
                with self.assertRaises(ValueError):
                    kit.main()

    def test_trial_image_checks_both_platforms_and_pins_before_build(self):
        from test_appliance import OTA, release_inputs
        pin, inputs = release_inputs()
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp).resolve()
            (base/"engine.oci.tar").write_bytes(inputs["archive"].getvalue())
            (base/kit.engine_packages.NAME).write_bytes(inputs["packages"])
            platform = base/"platform.json"
            platform.write_bytes(inputs["platform_manifest"])
            args = ["kit", "--xiaomi-home-trial", "--trial-input", str(base),
                    "--engine-ref", pin, "--appliance"]

            def build(path, version, *, trial, release):
                self.assertTrue(trial)
                self.assertEqual(release, pin)
                path.write_bytes(b"internal")
                return path.read_bytes()
            with patch.object(kit, "OUT", base/"kit"), patch("sys.argv", args), \
                    patch.dict(kit.os.environ, {"OTA_PUBLIC_KEY_HEX": OTA.hex()}), \
                    patch.object(kit, "compile_binary", side_effect=build) as compiler:
                platform.write_bytes(b"{}")
                with self.assertRaises(ValueError):
                    kit.main()
                compiler.assert_not_called()
                platform.write_bytes(inputs["platform_manifest"])
                kit.main()
                out = base/"kit-internal-appliance"
                self.assertFalse((base/"kit").exists())
                self.assertEqual((out/"seenzus-gateway").read_bytes(), b"internal")
                self.assertEqual((out/"platform.json").read_bytes(), inputs["platform_manifest"])
                self.assertEqual((out/"engine.oci.tar").read_bytes(), inputs["archive"].getvalue())
                self.assertFalse((out/kit.ENGINE).exists())

    def test_trial_rejects_incomplete_requests_before_docker(self):
        for flags in (["--xiaomi-home-trial"], ["--trial-input", "."], ["--appliance"],
                      ["--xiaomi-home-trial", "--trial-input", ".", "--skip-engine-export"]):
            with self.subTest(flags=flags), patch("sys.argv", ["kit", *flags]), \
                    patch.object(kit, "run", side_effect=AssertionError("Docker")):
                with self.assertRaises(ValueError):
                    kit.main()


if __name__ == "__main__":
    unittest.main()
