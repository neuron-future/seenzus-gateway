"""Only fixture bytes and temporary directories. No system startup APIs."""
import json
from pathlib import Path
import plistlib
import tempfile
import unittest
from unittest.mock import patch
from zipfile import ZipFile

import build_desktop as desktop


class DesktopPackage(unittest.TestCase):
    def test_engine_pin(self):
        prefix = desktop.REPOSITORY + "@sha256:"
        custom = prefix + "a" * 64
        self.assertEqual(desktop.engine_image("0.3.4", None), prefix +
                         "9a6ace7c0d58927a37b0f7992b10b589129174c69c5b016186c4a736dd554fbe")
        self.assertEqual(desktop.engine_image("0.4.0", custom), custom)
        for ref in [None, "", desktop.REPOSITORY + ":latest", custom[:-1], custom.upper(),
                    custom.replace("neuron-future", "other"), custom + "\n", custom + " -H=windowsgui"]:
            with self.assertRaises(ValueError):
                desktop.engine_image("0.4.0", ref)

    def test_independent_pin_readback(self):
        ref = desktop.engine_image("0.3.4", None)
        pin = ref.encode() + b"\0"
        raw = b"manifest"
        gateway = b"console" + pin
        desktop.check_programs(pin + gateway + raw, gateway, raw, ref)
        for gui, inner in [(b"", gateway), (pin, b"console"), (pin[:-1], gateway)]:
            with self.assertRaises(ValueError):
                desktop.check_programs(gui + inner + raw, inner, raw, ref)

    def test_build_injects_both_programs(self):
        ref = desktop.REPOSITORY + "@sha256:" + "b" * 64
        pin = ref.encode() + b"\0"

        def compile_fixture(args, **kwargs):
            flags = args[args.index("-ldflags") + 1].split()
            self.assertIn("github.com/neuron-future/seenzus-gateway/internal/engine.ReleaseEngine=" + ref, flags)
            output = args[args.index("-o") + 1]
            if output.name == "gateway.bin":
                output.write_bytes(b"console" + pin)
            else:
                output.write_bytes(bytes.fromhex("cffaedfe0c000001") + pin +
                                   (output.parent / "gateway.bin").read_bytes() +
                                   (output.parent / "package.json").read_bytes())

        with tempfile.TemporaryDirectory() as tmp, patch.object(desktop.policy, "check_embedded"), \
                patch.object(desktop.subprocess, "run", side_effect=compile_fixture) as build:
            with self.assertRaises(ValueError):
                desktop.compile_package(Path(tmp), "darwin-arm64", None, "0.4.0", "latest")
            build.assert_not_called()
            data = desktop.compile_package(Path(tmp), "darwin-arm64", None, "0.4.0", ref)
            self.assertEqual(build.call_count, 2)
            self.assertEqual(data.count(pin), 2)

    def test_runtime(self):
        blob = b"runtime"
        target = "windows-amd64"
        ref = desktop.engine_image("0.3.4", None)

        def parse(raw, sidecar=None):
            return desktop.runtime_spec(raw, sidecar, target, ref)

        raw = dict(backend="wsl2", size=len(blob), sha256=desktop.policy.sha(blob),
                   sources=["https://cn.example.invalid/runtime", "https://backup.example.invalid/runtime"])
        self.assertIsNone(parse(None))
        self.assertEqual(parse(raw), dict(raw, offline=False))
        local = dict(raw, sources=[])
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "runtime.bin"
            path.write_bytes(blob)
            self.assertEqual(parse(local, path), dict(local, offline=True))
            path.write_bytes(b"changed")
            with self.assertRaises(ValueError):
                parse(local, path)
        for bad, sidecar in [(raw, path), (local, None), (dict(raw, size=True), None),
                             (dict(raw, sha256="bad"), None), (dict(raw, command="anything"), None),
                             (dict(raw, backend="docker"), None), (dict(raw, backend="lima-vz"), None),
                             (dict(raw, size=0), None)]:
            with self.assertRaises(ValueError):
                parse(bad, sidecar)
        for url in ["http://untrusted.invalid", "file:///some/path", "https://host.invalid/../a",
                    "https://example.invalid/?query", "https://example.invalid/%20", "https://a@host.invalid",
                    "https://example.invalid/a,b", "https://example.invalid/a -X x=y"]:
            with self.assertRaises(ValueError):
                parse(dict(raw, sources=[url]))

    def test_native_manifest(self):
        ref = desktop.engine_image("0.3.4", None)
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "runtimes.json"
            payload = Path(tmp) / "runtime.tar"
            records = {t: dict(sha256=desktop.policy.sha(t.encode()), bytes=len(t),
                               sources=[f"https://example.invalid/{t}/runtime.tar"]) for t in desktop.policy.TARGETS}
            path.write_bytes(json.dumps(records).encode())
            expected = desktop.file_sha(path)
            for target, backend in desktop.BACKENDS.items():
                spec = desktop.manifest_spec(path, expected, target, ref, None)
                self.assertEqual(spec["backend"], backend)
                self.assertEqual(desktop.runtime_entry(spec), records[target])
                payload.write_bytes(target.encode())
                offline = desktop.manifest_spec(path, expected, target, ref, payload)
                self.assertEqual(offline, dict(spec, sources=[], offline=True))
                payload.write_bytes(b"tampered")
                with self.assertRaises(ValueError):
                    desktop.manifest_spec(path, expected, target, ref, payload)
            for digest in (None, "0" * 64):
                with self.assertRaises(ValueError):
                    desktop.manifest_spec(path, digest, target, ref, None)
            path.write_bytes(desktop.platform_runtimes.metadata(target, records[target]))
            self.assertEqual(desktop.manifest_spec(path, desktop.file_sha(path), target, ref, None), spec)
            with self.assertRaises(ValueError):
                desktop.manifest_spec(path, desktop.file_sha(path), "windows-amd64", ref, None)

    def test_no_silent_downgrade(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "runtime.json"
            path.write_text("null", encoding="utf-8")
            args = ["build_desktop.py", "--target", "windows-amd64", "--out", tmp, "--runtime", str(path)]
            with patch("sys.argv", args), self.assertRaisesRegex(ValueError, "engine-image"):
                desktop.main()
            args.extend(["--engine-image", desktop.engine_image("0.3.4", None)])
            with patch("sys.argv", args), self.assertRaisesRegex(ValueError, "runtime record"):
                desktop.main()

    def test_native_link_and_readback(self):
        target = "darwin-arm64"
        ref = desktop.engine_image("0.3.4", None)
        spec = dict(backend="lima-vz", sha256="b" * 64, size=10240,
                    sources=["https://a.invalid/1", "https://b.invalid/2"], offline=False)
        entry = desktop.runtime_entry(spec)
        values = [ref, entry["sha256"], str(entry["bytes"]), ",".join(entry["sources"])]
        pins = b"".join(v.encode() + b"\0" for v in values)

        def fake_build(args, **kwargs):
            flags = args[args.index("-ldflags") + 1]
            self.assertIn(desktop.platform_runtimes.flags(entry), flags)
            output = args[args.index("-o") + 1]
            if output.name == "gateway.bin":
                output.write_bytes(b"console" + pins)
            else:
                output.write_bytes(bytes.fromhex("cffaedfe0c000001") + pins +
                                   (output.parent / "gateway.bin").read_bytes() +
                                   (output.parent / "package.json").read_bytes())

        with tempfile.TemporaryDirectory() as tmp, patch.object(desktop.policy, "check_embedded"), \
                patch.object(desktop.subprocess, "run", side_effect=fake_build) as build:
            data = desktop.compile_package(Path(tmp), target, spec, "0.3.4", ref)
            self.assertEqual(build.call_count, 2)
            gateway = (Path(tmp) / "gateway.bin").read_bytes()
            raw = (Path(tmp) / "package.json").read_bytes()
            for value in values:
                with self.assertRaises(ValueError):
                    desktop.check_programs(data.replace(value.encode(), b"wrong", 1), gateway, raw, ref, entry)
                inner = gateway.replace(value.encode(), b"wrong")
                with self.assertRaises(ValueError):
                    desktop.check_programs(data.replace(gateway, inner), inner, raw, ref, entry)

    def test_archives(self):
        with tempfile.TemporaryDirectory() as tmp:
            for target in desktop.TARGETS:
                mac = target.startswith("darwin")
                exe = desktop.MAC if mac else desktop.WIN
                payload = Path(tmp) / "runtime.bin"
                payload.write_bytes(b"payload")
                path = desktop.package(Path(tmp), target, "0.4.0", b"gui", payload, desktop.file_sha(payload))
                desktop.verify(path)
                with ZipFile(path) as archive:
                    self.assertEqual(archive.read(exe), b"gui")
                    self.assertEqual(archive.getinfo(exe).external_attr >> 16, 0o100755)
                    sidecar = desktop.APP + "Resources/runtime.bin" if mac else "runtime.bin"
                    self.assertEqual(archive.read(sidecar), b"payload")
                    for line in archive.read("SHA256SUMS.txt").decode().splitlines():
                        digest, name = line.split("  ", 1)
                        self.assertEqual(digest, desktop.policy.sha(archive.read(name)))
                    if mac:
                        info = plistlib.loads(archive.read(desktop.APP + "Info.plist"))
                        self.assertEqual(info["CFBundleExecutable"], Path(exe).name)
                        self.assertEqual(info["CFBundlePackageType"], "APPL")
                        self.assertEqual(info["CFBundleVersion"], "0.4.0")
                with self.assertRaises(FileExistsError):
                    desktop.package(Path(tmp), target, "0.4.0", b"overwrite", None)
                with path.open("ab") as output:
                    output.write(b"tampered")
                with self.assertRaises(ValueError):
                    desktop.verify(path)


if __name__ == "__main__":
    unittest.main()
