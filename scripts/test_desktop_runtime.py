"""Offline assembly and signed hand-off. Only synthetic data and ephemeral keys."""
import io
import json
from pathlib import Path
import tarfile
import tempfile
import unittest
from unittest.mock import patch
from zipfile import ZipFile

from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
from cryptography.hazmat.primitives.serialization import Encoding, PublicFormat

import build_desktop as desktop
import desktop_runtime as bundle
from test_appliance import release_inputs


def tar(path, records):
    with tarfile.open(path, "w:") as archive:
        for name, data in records:
            if isinstance(data, tarfile.TarInfo):
                archive.addfile(data)
                continue
            item = tarfile.TarInfo(name)
            item.mtime = 123456
            item.size = len(data)
            item.mode = 0o4755 if name.endswith(("newuidmap", "newgidmap")) else 0o755
            archive.addfile(item, io.BytesIO(data))


def fixture(root, target):
    ref, inputs = release_inputs()
    archive = inputs["archive"].getvalue()
    (root / "engine.oci.tar").write_bytes(archive)
    (root / "notices.txt").write_bytes(b"fixture notices")
    inventory = inputs["packages"]
    (root / "engine-debian-packages.tsv").write_bytes(inventory)
    arch = target.split("-")[1]
    descriptor = inventory.split(("# linux/" + arch + "\tsha256:").encode())[1][:64].decode()
    with tarfile.open(fileobj=io.BytesIO(archive)) as engine:
        (root / "platform.json").write_bytes(engine.extractfile("blobs/sha256/" + descriptor).read())
    if target == bundle.MAC:
        (root / "base.img").write_bytes(b"prepared VZ fixture")
        records = [("bin/limactl", bytes.fromhex("cffaedfe0c000001")),
                   ("share/lima/lima-guestagent.Linux-aarch64.gz", b"guest")]
        path = root / "lima.tar"
    else:
        records = [("etc/passwd", b"gateway:x:1000:1000::/home/gateway:/bin/bash\n"),
                   ("etc/subuid", b"gateway:100000:65536\n"), ("etc/subgid", b"gateway:100000:65536\n"),
                   ("usr/bin/podman", b"\x7fELF\x02\x01" + bytes(12) + b"\x3e\x00")]
        records += [("usr/bin/" + name, b"fixture") for name in
                    ("mount", "newuidmap", "newgidmap", "find", "readlink", "sha256sum", "test", "cat")]
        path = root / "rootfs.tar"
    tar(path, records)
    return ref, path, records


def make_lock(root, target, ref):
    files = {name: bundle.file_sha(root / name) for name in bundle.COMMON | bundle.EXTRAS[target]}
    lock = root / "inputs.json"
    lock.write_bytes(json.dumps(dict(schema="desktop-inputs-v1", target=target, engine=ref, files=files)).encode())
    return lock, bundle.file_sha(lock)


class RuntimeTests(unittest.TestCase):
    def test_repeatable_and_offline(self):
        for target in desktop.TARGETS:
            with self.subTest(target=target), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                ref, path, records = fixture(root, target)
                lock, expected = make_lock(root, target, ref)
                a, b = root / "a", root / "b"
                first = bundle.assemble(lock, expected, target, ref, a)
                self.assertEqual(first, bundle.assemble(lock, expected, target, ref, b))
                self.assertEqual(first, bundle.file_sha(a / "runtime-bundle.json"))
                wrong = json.loads(lock.read_bytes())["files"]
                wrong["engine.oci.tar"] = "0" * 64
                with self.assertRaisesRegex(ValueError, "Wrong embedded input"):
                    bundle.verify_payload(a / "runtime.bin", target, wrong)
                self.assertEqual((a / "runtime.bin").read_bytes(), (b / "runtime.bin").read_bytes())
                with self.assertRaises(FileExistsError):
                    bundle.assemble(lock, expected, target, ref, a)
                with tarfile.open(a / "runtime.bin", "r:") as runtime:
                    self.assertTrue(all(item.mtime == 0 for item in runtime))
                    prefix = "" if target == bundle.MAC else "usr/local/"
                    for name in bundle.COMMON:
                        self.assertEqual(runtime.extractfile(prefix + bundle.SHARE + name).read(),
                                         (root / name).read_bytes())
                    if target == bundle.MAC:
                        self.assertEqual(runtime.getmember("bin/limactl").mode, 0o755)
                        self.assertEqual(runtime.extractfile("base.img").read(), (root / "base.img").read_bytes())
                    else:
                        self.assertEqual(runtime.extractfile("etc/wsl.conf").read(), bundle.WSL)
                        self.assertTrue(runtime.getmember("mnt/seenzus-engine").isdir())
                        self.assertEqual(runtime.getmember("usr/bin/newuidmap").mode, 0o4755)
                tar(path, reversed(records))
                lock, expected = make_lock(root, target, ref)
                bundle.assemble(lock, expected, target, ref, root / "c")
                self.assertEqual(bundle.file_sha(a / "runtime.bin"), bundle.file_sha(root / "c/runtime.bin"))

    def test_input_gates(self):
        for target in desktop.TARGETS:
            with self.subTest(target=target), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                ref, path, records = fixture(root, target)
                lock, expected = make_lock(root, target, ref)
                for invalid in ("", "a"*64, expected.upper()):
                    with self.assertRaises(ValueError):
                        bundle.assemble(lock, invalid, target, ref, root / "reject")
                for name in bundle.COMMON | bundle.EXTRAS[target]:
                    p = root / name
                    old = p.read_bytes()
                    p.write_bytes(old + b"!")
                    with self.assertRaisesRegex(ValueError, "SHA-256"):
                        bundle.assemble(lock, expected, target, ref, root / "reject")
                    p.write_bytes(old)
                for pin in (ref.replace("@sha256:", ":1.2.3"), ref[:-1], ref.upper()):
                    with self.assertRaises(ValueError):
                        bundle.assemble(lock, expected, target, pin, root / "reject")
                (root / "platform.json").write_bytes(b"{}")
                lock, expected = make_lock(root, target, ref)
                with self.assertRaisesRegex(ValueError, "selected manifest"):
                    bundle.assemble(lock, expected, target, ref, root / "reject")
                self.assertFalse((root / "reject").exists())
                lock.write_bytes(b'{"target":1,"target":2}')
                with self.assertRaisesRegex(ValueError, "Duplicate"):
                    bundle.assemble(lock, bundle.file_sha(lock), target, ref, root / "reject")

    def test_unsafe_archives(self):
        for target in desktop.TARGETS:
            with tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                _, path, records = fixture(root, target)
                link = tarfile.TarInfo("share" if target == bundle.MAC else "usr")
                link.type, link.linkname = tarfile.SYMTYPE, "other"
                cases = [records + [(name, b"bad")] for name in ("/file", "../file", "bin//x", "bin\\x",
                                                                  records[0][0], bundle.SHARE+"notices.txt"
                                                                  if target == bundle.MAC else "mnt/seenzus-engine/x")]
                cases += [records + [(link.name, link)], records[1:], records[:-1]]
                if target == bundle.WIN:
                    cases += [records + [("etc/wsl.conf", b"enabled=true")],
                              [(name, b"bad" if name == "usr/bin/podman" else data) for name, data in records]]
                else:
                    cases += [records + [("bin/LIMACTL", b"duplicate")],
                              [("bin/limactl", b"amd64"), records[-1]]]
                for n, case in enumerate(cases):
                    tar(path, case)
                    paths = {p.name: p for p in root.iterdir()}
                    with self.subTest(target=target, n=n), self.assertRaises(ValueError):
                        bundle.write_tar(root / str(n), paths, target == bundle.MAC)

    def test_wsl_gateway_traversal(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            ref, path, records = fixture(root, bundle.WIN)
            for i, (name, uid, gid, mode) in enumerate((
                    ("usr/local/share", 0, 0, 0o700), ("usr", 1000, 0, 0o055),
                    ("usr/local", 0, 1000, 0o705), ("usr/local/share/seenzus-gateway", 0, 0, 0o750))):
                directory = tarfile.TarInfo(name)
                directory.type = tarfile.DIRTYPE
                directory.uid, directory.gid, directory.mode = uid, gid, mode
                tar(path, records + [(name, directory)])
                paths = {p.name: p for p in root.iterdir()}
                with self.subTest(name=name), self.assertRaisesRegex(ValueError, "traverse"):
                    bundle.write_tar(root / str(i), paths, False)

            directory.mode = 0o755
            tar(path, records + [(directory.name, directory)])
            lock, expected = make_lock(root, bundle.WIN, ref)
            bundle.assemble(lock, expected, bundle.WIN, ref, root / "out")
            payload = root / "out/runtime.bin"
            with tarfile.open(payload) as archive:
                item = archive.getmember(directory.name)
            item.mode = 0o700
            with payload.open("r+b") as stream:
                stream.seek(item.offset)
                stream.write(item.tobuf())
            with self.assertRaisesRegex(ValueError, "traverse"):
                bundle.verify_payload(payload, bundle.WIN, json.loads(lock.read_bytes())["files"])

    def test_wsl_supplementary_group_traversal(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            ref, path, records = fixture(root, bundle.WIN)
            directory = tarfile.TarInfo("usr/local/share")
            directory.type, directory.gid, directory.mode = tarfile.DIRTYPE, 27, 0o701
            records += [("etc/group", b"sudo:x:27:alice,gateway\n"), (directory.name, directory)]
            tar(path, records)
            paths = {p.name: p for p in root.iterdir()}
            with self.subTest(stage="assembly"), self.assertRaisesRegex(ValueError, "traverse"):
                bundle.write_tar(root / "reject", paths, False)
            directory.mode = 0o711
            tar(path, records)
            lock, expected = make_lock(root, bundle.WIN, ref)
            bundle.assemble(lock, expected, bundle.WIN, ref, root / "out")
            payload = root / "out/runtime.bin"
            with tarfile.open(payload) as archive:
                item = archive.getmember(directory.name)
            item.mode = 0o701
            with payload.open("r+b") as stream:
                stream.seek(item.offset)
                stream.write(item.tobuf())
            with self.assertRaisesRegex(ValueError, "traverse"):
                bundle.verify_payload(payload, bundle.WIN, json.loads(lock.read_bytes())["files"])
            directory.mode = 0o710
            tar(path, records)
            bundle.write_tar(root / "group-only", paths, False)
            directory.mode = 0o701
            tar(path, records[:-2] + [("etc/group", b"extra:x:27:gateway2\n"), records[-1]])
            bundle.write_tar(root / "other-only", paths, False)
            tar(path, records[:-2] + [("etc/group", b"extra:x:bad:gateway\n"), records[-1]])
            with self.assertRaisesRegex(ValueError, "Invalid guest group"):
                bundle.write_tar(root / "malformed", paths, False)

    def test_signature_binding_and_desktop(self):
        for target in desktop.TARGETS:
            with self.subTest(target=target), tempfile.TemporaryDirectory() as temp:
                root = Path(temp)
                ref, _, _ = fixture(root, target)
                lock, expected = make_lock(root, target, ref)
                out = root / "out"
                checksum = bundle.assemble(lock, expected, target, ref, out)
                manifest = out / "runtime-bundle.json"
                sidecar = out / "runtime.bin"
                key = Ed25519PrivateKey.generate()
                public = key.public_key().public_bytes(Encoding.Raw, PublicFormat.Raw).hex()
                sig = out / "test.sig"
                raw = manifest.read_bytes()
                for data in (raw, bundle.DOMAIN + raw + b"\n"):
                    sig.write_bytes(key.sign(data))
                    with self.assertRaisesRegex(ValueError, "signature"):
                        bundle.verify_bundle(manifest, checksum, sig, public, target, ref)
                sig.write_bytes(key.sign(bundle.DOMAIN + raw))
                for bad, attr in ((None, 1), ("c"*64, 1), (None, 2), (None, 3), ("b"*64, 3),
                                  ("linux-amd64", 4), (ref + "b", 5)):
                    args = [manifest, checksum, sig, public, target, ref]
                    args[attr] = bad
                    with self.assertRaises(ValueError):
                        bundle.verify_bundle(*args)
                args = ["build_desktop.py", "--target", target, "--engine-image", ref, "--out", temp,
                        "--runtime-bundle", str(manifest), "--runtime-manifest-sha256", checksum,
                        "--runtime-public-key", public, "--runtime-signature", str(sig), "--offline", str(sidecar)]
                # Exercise both Go link steps and the PE/Mach-O checks. Never launch the installer.
                with patch.object(desktop, "compile_package", wraps=desktop.compile_package) as compile_package:
                    for case in (args[:-2], args[:-4], args[:-6]):
                        with patch("sys.argv", case), self.assertRaises(ValueError):
                            desktop.main()
                    compile_package.assert_not_called()
                    with patch("sys.argv", args):
                        desktop.main()
                    archive, = root.glob("*.zip")
                    desktop.verify(archive)
                    with ZipFile(archive) as zip_file:
                        runtime = desktop.APP + "Resources/runtime.bin" if target == bundle.MAC else "runtime.bin"
                        self.assertEqual(zip_file.read(runtime), sidecar.read_bytes())
                        self.assertEqual(zip_file.read("RUNTIME_NOTICES.txt"), (root / "notices.txt").read_bytes())
                        self.assertIn(b"  RUNTIME_NOTICES.txt\n", zip_file.read("SHA256SUMS.txt"))
                    self.assertEqual(compile_package.call_args.args[-1], bundle.file_sha(root / "engine.oci.tar"))
                    sidecar.write_bytes(b"tampered")
                    with patch("sys.argv", args), self.assertRaisesRegex(ValueError, "offline"):
                        desktop.main()
                    self.assertEqual(compile_package.call_count, 1)


if __name__ == "__main__":
    unittest.main()
