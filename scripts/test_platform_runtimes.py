"""Offline release assembly. No signer, registry or real runtime is used."""
import copy
import hashlib
import json
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import Mock, patch
from zipfile import ZipFile

sys.path.insert(0, str(Path(__file__).resolve().parent))
import platform_runtimes
import release

IMAGE = "ghcr.io/neuron-future/seenzus-gateway-engine@sha256:" + "a" * 64
RECORDS = {name: {"bytes": 4096 + n, "sha256": str(n) * 64,
                  "sources": [f"https://example.invalid/{name}/runtime.tar",
                              f"https://mirror.invalid/{name}.tar"]}
           for n, name in enumerate(release.policy.TARGETS, 1)}


class PackageTest(unittest.TestCase):
    def test_release_to_archive(self):
        def fake_go(argv, *, env, **kwargs):
            target = env["GOOS"] + "-" + env["GOARCH"]
            flags = argv[argv.index("-ldflags") + 1]
            if records:
                entry = records[target]
                self.assertIn("engine.ReleaseEngine=" + IMAGE, flags)
                self.assertIn("engine.ReleaseRuntime=" + entry["sha256"], flags)
                self.assertIn("installer.ReleaseRuntimeSize=" + str(entry["bytes"]), flags)
                self.assertIn("installer.ReleaseRuntimeURL=" + ",".join(entry["sources"]), flags)
            else:
                self.assertNotIn("ReleaseRuntime", flags)
            Path(argv[argv.index("-o") + 1]).write_bytes(flags.encode())

        for records in (RECORDS, None):
            with TemporaryDirectory() as tmp, patch.object(release.subprocess, "run", fake_go), \
                    patch.object(release.policy, "inputs", return_value=[]), \
                    patch.object(release.engine_packages, "validate", return_value=b"fixture"):
                root = Path(tmp)
                release.build(root, "0.4.0", IMAGE, inventory=b"fixture", runtimes=records)
                doc = json.loads((root / "manifest.json").read_bytes())
                self.assertEqual(doc.get("runtimes"), records)
                for name, target in doc["targets"].items():
                    self.assertEqual("gateway-native-" in target["archive"], records is not None)
                    with ZipFile(root / target["archive"]) as archive:
                        self.assertEqual("runtime-manifest.json" in archive.namelist(), records is not None)
                        inner = "seenzus-gateway" + (".exe" if name.startswith("windows") else "")
                        self.assertEqual(archive.read(inner), (root / target["binary"]).read_bytes())

    def test_linked_install(self):
        entry = {"sha256": hashlib.sha256(b"fixture").hexdigest(), "bytes": 7,
                 "sources": ["https://example.invalid/runtime.tar", "https://mirror.invalid/runtime.tar"]}
        flags = ("-X github.com/neuron-future/seenzus-gateway/internal/engine.ReleaseEngine=" + IMAGE
                 + platform_runtimes.flags(entry))
        subprocess.run(["go", "test", "-count=1", "-v", "-run", "^TestR1LinkedPackage$",
                        "-ldflags", flags, "./internal/installer"], cwd=release.policy.ROOT, check=True)

    def test_protected_release_wiring(self):
        workflow = release.policy.read(".github/workflows/release.yml")
        self.assertIn('native_args=(--runtime-manifest "$manifest" --runtime-manifest-sha256 "$RUNTIME_MANIFEST_SHA256")', workflow)
        self.assertIn('scripts/release.py "${native_args[@]}" --tag', workflow)
        self.assertIn('vars.SEENZUS_GATEWAY_RUNTIME_MANIFEST_SHA256', workflow)
        self.assertIn("path: output/m3/native/", workflow)
        with TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            manifest = root / "runtime.json"
            manifest.write_bytes(json.dumps(RECORDS).encode())
            packages = root / "inventory"
            packages.write_bytes(b"fixture")
            pin = "a" * 64
            argv = ["release.py", "--tag", "v0.4.0", "--output", str(root),
                    "--engine-image", IMAGE, "--engine-packages", str(packages),
                    "--ota-sign-stdin", "--ota-channel", "stable", "--proof-dir", str(root / "proof"),
                    "--ota-base-url", "https://neuron-future.github.io/seenzus-gateway-releases/ota",
                    "--runtime-manifest", str(manifest), "--runtime-manifest-sha256",
                    hashlib.sha256(manifest.read_bytes()).hexdigest()]
            calls = []

            def build(folder, *args, **kwargs):
                calls.append(kwargs.get("runtimes"))
                for target in RECORDS:
                    (folder / release.policy.binary(target)).write_bytes(pin.encode() + b"\0")
                (folder / "SHA256SUMS.txt").write_bytes(b"test checksums")

            signer = Mock()
            signer.sign.return_value = b"fixture"
            with (patch.object(sys, "argv", argv), patch.object(sys, "stdin"),
                  patch.object(release.policy, "OUTPUT", root), patch.object(release.policy, "check"),
                  patch.object(release.policy, "version", return_value="0.4.0"),
                  patch.object(release.policy, "check_artifacts"), patch.object(release, "build", build),
                  patch.object(release.ota_release, "signer", return_value=signer),
                  patch.object(release.ota_release, "expected_pin", return_value=pin.encode()),
                  patch.object(release.ota_release, "public_hex", return_value=pin),
                  patch.object(release.distribution, "sign") as original,
                  patch.object(release.distribution, "validate_local"),
                  patch.object(release, "publish_local"),
                  patch("cryptography.hazmat.primitives.asymmetric.ed25519.Ed25519PublicKey") as verifier):
                expected = argv[-1]
                argv[-1] = "0" * 64
                with self.assertRaisesRegex(ValueError, "Unapproved"):
                    release.main()
                self.assertEqual(calls, [])
                argv[-1] = expected
                release.main()
                self.assertEqual(calls, [RECORDS, None])
                original.assert_called_once()
                message = platform_runtimes.attestation(root / "native" / "release", "v0.4.0")
                signer.sign.assert_called_once_with(message)
                verifier.from_public_bytes.return_value.verify.assert_called_once_with(b"fixture", message)

    def test_bad_input(self):
        check = platform_runtimes.validate
        with self.assertRaises(ValueError):
            check(RECORDS, RECORDS, None)
        with self.assertRaises(ValueError):
            check({}, RECORDS, IMAGE)
        for field, value in [("bytes", True), ("bytes", 0), ("bytes", (32 << 30) + 1),
                             ("sha256", "bad"), ("sources", ["http://example.invalid/a"]),
                             ("sources", ["https://example.invalid/a -X x=y"]),
                             ("sources", ["https://example.invalid/../x"]),
                             ("sources", ["https://example.invalid/x?y"])]:
            records = copy.deepcopy(RECORDS)
            records["windows-amd64"][field] = value
            with self.assertRaises(ValueError):
                check(records, RECORDS, IMAGE)
        with TemporaryDirectory() as tmp:
            path = Path(tmp) / "fixture.json"
            path.write_bytes(b'{"a":1,"a":2}')
            with self.assertRaises(ValueError):
                platform_runtimes.load(path)


if __name__ == "__main__":
    unittest.main(testRunner=unittest.TextTestRunner(stream=sys.stdout, verbosity=2))
