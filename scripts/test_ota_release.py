"""Exercise signing with synthetic artifacts and a fresh, memory-only key."""
import base64
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_compliance as policy
import ota_pages as pages
import ota_release as ota
import engine_packages
import engine_fixture as fixture
import engine_sources as sources


class EngineVersionContract(unittest.TestCase):
    def test_identity_contract(self):
        import engine_oci
        from appliance import engine_identity, panther
        self.assertEqual(engine_identity.VERSION, policy.ENGINE)
        self.assertEqual(panther.TARGET, "seenzus-gateway-engine:" + policy.ENGINE)
        with self.assertRaises(ValueError):
            engine_oci.decode(b'{"config":{"Env":[],"env":[]}}')

    def test_release_cli_opt_in(self):
        import release
        from unittest.mock import patch

        image = "ghcr.io/neuron-future/seenzus-gateway-engine@sha256:" + "a" * 64
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            packages = root / "packages"
            packages.write_bytes(inventory(image))
            def verify_input(folder, version):
                self.assertEqual(json.loads((folder / "manifest.json").read_bytes()), sign.call_args.args[1])

            for opt in ([], ["--include-engine-version"]):
                argv = ["release.py", "--output", str(root), "--engine-image", image,
                        "--engine-packages", str(packages), "--ota-sign-stdin",
                        "--ota-base-url", pages.BASE, *opt]
                with (patch.object(sys, "argv", argv), patch.object(sys, "stdin"),
                      patch.object(policy, "OUTPUT", root), patch.object(policy, "TARGETS", []),
                      patch.object(policy, "check"), patch.object(policy, "check_artifacts", verify_input),
                      patch.object(policy, "inputs", return_value=[]),
                      patch.object(release, "publish_local"), patch.object(ota, "signer"),
                      patch.dict(os.environ, {}, clear=True), patch.object(ota, "sign") as sign):
                    release.main()
                    doc = sign.call_args.args[1]
                    if opt:
                        self.assertEqual(doc["engine_version"], policy.ENGINE)
                    else:
                        self.assertNotIn("engine_version", doc)

    def test_optional_version(self):
        release = {"version": "1.0.0", "engine": policy.ENGINE, "targets": {},
                   "engine_image": "ghcr.io/neuron-future/seenzus-gateway-engine@sha256:" + "a" * 64}
        def encode():
            return json.loads(ota.encode(release, "https://example.org", "stable"))

        self.assertNotIn("engine_version", encode())
        release["engine_version"] = policy.ENGINE
        self.assertEqual(encode()["engine_version"], policy.ENGINE)
        for value in ("1.0.0", "latest", None, 1):
            release["engine_version"] = value
            with self.assertRaises(ValueError):
                encode()
        release["engine_version"] = policy.ENGINE
        del release["engine_image"]
        with self.assertRaises(ValueError):
            encode()


def inventory(image):
    return f"# index\t{image.split('@')[-1]}\n".encode() + b"".join(
        engine_packages.section(a, "sha256:" + "b" * 64, b"demo\t1\tdemo\t1\n")
        for a in engine_packages.ARCHES)


def embedded(key):
    return b"".join((policy.ROOT / n).read_bytes() for n in policy.LEGAL) + ota.public_hex(key).encode() + b"\0"


def synthetic_release(folder, key, digit="1", *, index=None):
    """Use the real archive/signing code with tiny, non-executable platform fixtures."""
    import release
    from unittest.mock import patch

    folder.mkdir(parents=True)
    image = "ghcr.io/neuron-future/seenzus-gateway-engine@sha256:" + (index or digit * 64)
    version = policy.version()
    run = subprocess.run

    def fixture(cmd, **kwargs):
        if cmd[:2] != ["go", "build"]:
            return run(cmd, **kwargs)
        flags = cmd[cmd.index("-ldflags") + 1].split()
        assert "github.com/neuron-future/seenzus-gateway/internal/engine.ReleaseEngine=" + image in flags
        platform, arch = kwargs["env"]["GOOS"], kwargs["env"]["GOARCH"]
        magic = {"linux": b"\x7fELF", "windows": b"MZ", "darwin": b"\xcf\xfa\xed\xfe"}[platform]
        machine = 62 if arch == "amd64" else 183
        data = magic.ljust(18, b"\0") + machine.to_bytes(2, "little")
        data += f"seenzus-gateway-v{version}-{platform}-{arch} GOOS={platform} GOARCH={arch}".encode()
        Path(cmd[cmd.index("-o") + 1]).write_bytes(data + embedded(key) + image.encode() + b"\0")

    with patch.object(subprocess, "run", fixture):
        release.build(folder, version, image, key=key, base=pages.BASE, inventory=inventory(image))


class RecoveryChecks(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.folder = Path(tmp.name) / "release"
        key = ota.signer(io.BytesIO(os.urandom(32)))
        self.pin = ota.public_hex(key).encode()
        self.tag = "v" + policy.version()
        synthetic_release(self.folder, key)
        self.files = pages.public_files(self.folder, self.tag, self.pin)
        self.public = {Path(p).name: b for p, b in self.files.items()
                       if p != ".nojekyll" and Path(p).name not in policy.LEGAL}

    def test_tag_blobs(self):
        repo = self.folder.parent / "pages"
        repo.mkdir()

        def git(*args):
            return subprocess.check_output(["git", "-c", "core.hooksPath=/dev/null",
                                            "-c", "user.name=Test", "-c", "user.email=test@example.org",
                                            "-c", "commit.gpgSign=false", *args], cwd=repo)

        git("init", "-q", "-b", "main")
        git("commit", "-qm", "initial", "--allow-empty")
        pages.stage(repo, self.files, self.pin)
        git("commit", "-qm", "signed")
        git("tag", "-a", self.tag, "-m", "test")
        before = git("ls-files", "-s")
        self.assertEqual(pages.verify_tag(repo, self.tag, self.pin), self.public)
        self.assertEqual(git("ls-files", "-s"), before)
        with self.assertRaisesRegex(ValueError, "key"):
            pages.verify_tag(repo, self.tag, b"f" * 64)
        for name in (policy.binary("linux-arm64"), ota.SIGNATURE):
            path = next(p for p in self.files if Path(p).name == name)
            pages.stage(repo, {**self.files, path: b"!" * len(self.files[path])}, self.pin)
            git("commit", "-qm", "tamper")
            git("tag", "-f", self.tag)
            with self.assertRaisesRegex(ValueError, "signature|binary mismatch"):
                pages.verify_tag(repo, self.tag, self.pin)

    def test_private_assets(self):
        import shutil
        pages.verify_private(self.folder, self.tag, self.public)
        for i, name in enumerate(["extra", "missing", *sorted(self.public), "SHA256SUMS.txt", "manifest.json"]):
            with self.subTest(name=name):
                folder = self.folder.parent / str(i) / "release"
                shutil.copytree(self.folder, folder)
                if name == "missing":
                    next(folder.glob("*.zip")).unlink()
                else:
                    with (folder / name).open("ab") as f:
                        f.write(b"!")
                with self.assertRaises(ValueError):
                    pages.verify_private(folder, self.tag, self.public)

    def test_ambiguous_or_missing_release(self):
        from unittest.mock import Mock
        api = pages.Releases("fixture")
        record = {"tag_name": self.tag, "id": 1, "draft": True}
        for response in ([[]], [[record], [dict(record, id=2, draft=False)]]):
            api.gh = Mock(return_value=json.dumps(response))
            with self.assertRaisesRegex(ValueError, "exactly one"):
                api.find(self.tag)

    def test_no_replacement_of_published_release(self):
        from unittest.mock import Mock, patch
        api = pages.Releases("fixture")
        api.gh = Mock(return_value=json.dumps([[{"id": 13, "tag_name": self.tag, "draft": False}]]))
        with patch.object(pages, "verify_tag", return_value=self.public), patch.object(
                pages, "git_bytes", side_effect=[b"abc", b"abc\trefs/heads/main\n"]):
            with self.assertRaisesRegex(ValueError, "published"):
                pages.prepare(api, None, self.tag, self.folder, self.pin)
        api.gh.assert_called_once_with("api", "--paginate", "--slurp", pages.API)


class DistributionChecks(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.meta = self.root / "metadata"
        self.spool = self.root / "spool"
        self.output = self.root / "release"
        self.tag = "v1.2.3"

    def test_engine_modes(self):
        for item in ("entry", "template", "parent"):
            with self.subTest(item=item), self.assertRaisesRegex(ValueError, "engine file"):
                self.make_oci(item)

    def test_old_entry_with_correct_permissions(self):
        with self.assertRaises(ValueError):
            self.make_oci("old")

    def test_export_identity(self):
        for name, mutate in fixture.invalid_identities():
            with self.subTest(name=name), self.assertRaises(ValueError):
                self.make_oci(name, mutate)

    def make_oci(self, restricted=None, mutate=None):
        import engine_oci as oci
        import tarfile
        layout = self.root / (restricted or "oci")
        blobs = layout / "blobs/sha256"
        blobs.mkdir(parents=True)

        def blob(raw):
            code = policy.sha(raw)
            (blobs / code).write_bytes(raw)
            return {"digest": "sha256:" + code, "size": len(raw)}

        manifests = []
        for arch in engine_packages.ARCHES:
            platform = {"os": "linux", "architecture": arch}
            runtime, files = fixture.runtime(), fixture.files()
            if arch == "amd64" and mutate:
                mutate(runtime, files)
            if arch == "arm64" and restricted == "old":
                files[0] = (fixture.ENTRY, fixture.OLD_ENTRY)
            layer = io.BytesIO()
            rows = f"demo:{arch}\t1.0+b1\tdemo\t1.0\nlibdemo\t1.0\tdemo\t1.0\n".encode()
            with tarfile.open(fileobj=layer, mode="w:gz") as archive:
                parent = tarfile.TarInfo("usr/local/share/seenzus-gateway")
                parent.type = tarfile.DIRTYPE
                parent.mode = 0o644 if restricted == "parent" else 0o755
                archive.addfile(parent)
                fixture.add_files(archive, files, restricted == "entry" and arch == "arm64")
                entry = tarfile.TarInfo("usr/local/share/seenzus-gateway/configuration.yaml")
                entry.mode = 0o600 if restricted == "template" and arch == "arm64" else 0o644
                entry.size = 1
                archive.addfile(entry, io.BytesIO(b"x"))
                for name, data in [("PACKAGES.tsv", rows), ("os-release", b"VERSION_CODENAME=trixie\n"),
                                   ("sources.list.d/debian.sources", b"Types: deb\n")]:
                    entry = tarfile.TarInfo(oci.ROOT + name)
                    entry.size = len(data)
                    archive.addfile(entry, io.BytesIO(data))
            config = dict(platform, config=runtime)
            manifest = {"config": blob(json.dumps(config).encode()), "layers": [blob(layer.getvalue())]}
            manifests.append(dict(blob(json.dumps(manifest).encode()), platform=platform))
        raw = json.dumps({"mediaType": oci.INDEX, "schemaVersion": 2, "manifests": manifests}).encode()
        (layout / "index.json").write_bytes(raw)
        self.assertEqual(oci.prepare(layout, self.meta), "sha256:" + policy.sha(raw))
        self.assertEqual(oci.prepare(layout, self.meta), "sha256:" + policy.sha(raw))
        self.assertEqual(sources.requirements(self.meta), [("demo", "1.0")])
        return layout

    def test_readonly_index(self):
        import engine_oci as oci
        layout = self.make_oci()
        wrapper = layout / "index.json"
        digest = json.loads(wrapper.read_bytes())["manifests"][0]["digest"]
        index = layout / "blobs/sha256" / digest[7:]
        original = index.read_bytes()
        self.assertEqual("sha256:" + policy.sha(original), digest)
        index.chmod(0o444)
        wrapper.chmod(0o444)
        before = index.stat()
        for _ in range(2):
            self.assertEqual(oci.prepare(layout, self.meta), digest)
        after = index.stat()
        self.assertEqual((after.st_mode, after.st_ino, after.st_mtime_ns),
                         (before.st_mode, before.st_ino, before.st_mtime_ns))
        self.assertEqual(index.read_bytes(), original)

    def test_hardlinked_index(self):
        import engine_oci as oci
        layout = self.make_oci()
        wrapper = layout / "index.json"
        digest = json.loads(wrapper.read_bytes())["manifests"][0]["digest"]
        index = layout / "blobs/sha256" / digest[7:]
        original = index.read_bytes()
        wrapper.unlink()
        wrapper.hardlink_to(index)
        self.assertTrue(wrapper.samefile(index))
        self.assertEqual(oci.prepare(layout, self.meta), digest)
        self.assertEqual("sha256:" + policy.sha(index.read_bytes()), digest)
        self.assertEqual(index.read_bytes(), original)
        self.assertFalse(wrapper.samefile(index))
        self.assertEqual(oci.prepare(layout, self.meta), digest)

    def test_failed_index_replace(self):
        import engine_oci as oci
        from unittest.mock import patch
        layout = self.make_oci()
        wrapper = layout / "index.json"
        digest = json.loads(wrapper.read_bytes())["manifests"][0]["digest"]
        original = (layout / "blobs/sha256" / digest[7:]).read_bytes()
        wrapper.write_bytes(original)
        before = set(layout.iterdir())
        with patch.object(Path, "replace", side_effect=OSError), self.assertRaises(OSError):
            oci.prepare(layout, self.meta)
        self.assertEqual(set(layout.iterdir()), before)
        self.assertEqual(wrapper.read_bytes(), original)

    def test_conflicting_index(self):
        import engine_oci as oci
        layout = self.make_oci()
        wrapper = layout / "index.json"
        digest = json.loads(wrapper.read_bytes())["manifests"][0]["digest"]
        index = layout / "blobs/sha256" / digest[7:]
        original = index.read_bytes()
        wrapper.write_bytes(original)
        index.write_bytes(b"!" + original[1:])
        with self.assertRaises(ValueError):
            oci.prepare(layout, self.meta)
        self.assertEqual(index.read_bytes(), b"!" + original[1:])
        self.assertEqual(wrapper.read_bytes(), original)
        index.unlink()
        self.assertEqual(oci.prepare(layout, self.meta), digest)
        self.assertEqual(index.read_bytes(), original)

    def make_source(self):
        folder = self.spool / "demo" / "1.0"
        folder.mkdir(parents=True)
        dsc = "Format: 3.0 (quilt)\nSource: demo\nVersion: 1.0\n"
        md5, hashes = "Files:\n", "Checksums-Sha256:\n"
        for name in ("demo_1.0.orig.tar.gz", "demo_1.0.debian.tar.xz"):
            data = name.encode()
            (folder / name).write_bytes(data)
            md5 += f" {'a' * 32} {len(data)} {name}\n"
            hashes += f" {policy.sha(data)} {len(data)} {name}\n"
        (folder / "demo_1.0.dsc").write_text(dsc + hashes + md5)
        self.assertEqual(len(sources.verify_source(folder, "demo", "1.0")), 3)
        return folder

    def test_inventory_and_oci_mismatch(self):
        import engine_oci as oci
        layout = self.make_oci()
        (self.meta / "arm64/PACKAGES.tsv").write_bytes(b"other\t1\tother\t1\n")
        with self.assertRaisesRegex(ValueError, "inventory differs"):
            sources.requirements(self.meta)
        desc = json.loads((layout / "index.json").read_bytes())["manifests"][0]
        (layout / "blobs/sha256" / desc["digest"][7:]).write_bytes(b"wrong")
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            oci.prepare(layout, self.meta)

    def test_missing_or_corrupt_source(self):
        self.make_oci()
        with self.assertRaises(ValueError):
            sources.build(self.meta, self.spool, self.output, self.tag)
        folder = self.make_source()
        with self.assertRaisesRegex(ValueError, "identity"):
            sources.verify_source(folder, "demo", "2.0")
        patch = folder / "demo_1.0.debian.tar.xz"
        patch.write_bytes(b"!" * patch.stat().st_size)
        with self.assertRaisesRegex(ValueError, "corrupt"):
            sources.build(self.meta, self.spool, self.output, self.tag)
        patch.unlink()
        with self.assertRaisesRegex(ValueError, "Missing"):
            sources.build(self.meta, self.spool, self.output, self.tag)
        dsc = folder / "demo_1.0.dsc"
        dsc.write_text("\n".join(line for line in dsc.read_text().splitlines()
                                 if not (line.endswith(patch.name) and len(line.split()[0]) == 64)))
        with self.assertRaisesRegex(ValueError, "Incomplete"):
            sources.verify_source(folder, "demo", "1.0")
        self.assertFalse(self.output.exists())

    def test_download_uses_exact_versions_and_snapshot_fallback(self):
        from unittest.mock import patch
        self.make_oci()
        fixture = self.make_source()
        spool = self.root / "collected"
        spool.mkdir()
        apt = self.root / "debian.sources"
        apt.write_text("Types: deb\n")
        original = Path
        def path(value):
            return apt if str(value) == "/etc/apt/sources.list.d/debian.sources" else original(value)

        def fallback(folder, name, version):
            self.assertEqual((name, version), ("demo", "1.0"))
            for f in fixture.iterdir():
                (folder / f.name).write_bytes(f.read_bytes())

        with patch.object(sources, "Path", side_effect=path), patch.object(sources, "snapshot", side_effect=fallback), \
                patch.object(sources.subprocess, "run", return_value=subprocess.CompletedProcess([], 1)) as apt_get:
            sources.download(self.meta, spool)
            self.assertEqual(apt_get.call_count, 2)
            self.assertIn("--download-only", apt_get.call_args.args[0])
            self.assertIn("demo=1.0", apt_get.call_args.args[0])
        self.assertIn("deb-src", apt.read_text())
        self.assertEqual(len(sources.verify_source(spool/"demo/1.0", "demo", "1.0")), 3)

    def test_source_archive_and_split(self):
        import tarfile
        self.make_oci()
        self.make_source()
        sources.build(self.meta, self.spool, self.output, self.tag, limit=4096)
        names = sources.verify_assets(self.output, self.tag)
        repeated = self.root / "repeat"
        sources.build(self.meta, self.spool, repeated, self.tag, limit=4096)
        self.assertEqual((self.output / sources.SUMS).read_bytes(), (repeated / sources.SUMS).read_bytes())
        self.assertTrue(names[1].endswith(".part-aa") and names[2].endswith(".part-ab"))
        data = b"".join((self.output / name).read_bytes() for name in names[1:])
        with tarfile.open(fileobj=io.BytesIO(data), mode="r:gz") as tar:
            self.assertIn("engine/Dockerfile", tar.getnames())
            self.assertIn("sources/demo/1.0/demo_1.0.debian.tar.xz", tar.getnames())
            self.assertIn("metadata/arm64/os-release", tar.getnames())
            self.assertEqual(tar.extractfile(engine_packages.NAME).read(), (self.meta / engine_packages.NAME).read_bytes())
        (self.output / names[1]).write_bytes(b"wrong")
        with self.assertRaisesRegex(ValueError, "checksum mismatch"):
            sources.verify_assets(self.output, self.tag)
        (self.output / names[1]).unlink()
        with self.assertRaisesRegex(ValueError, "Unexpected"):
            sources.verify_assets(self.output, self.tag)

    def test_public_source_digests(self):
        from unittest.mock import patch
        import engine_source_release as public
        self.make_oci()
        self.make_source()
        sources.build(self.meta, self.spool, self.output, self.tag)
        sums = self.output / sources.SUMS
        assets = [dict(name=p.name, state="uploaded", digest="sha256:" + sources.digest(p))
                  for p in self.output.iterdir()]
        record = dict(id=12, draft=True, tag_name="engine-sources-" + self.tag)
        expected = public.dist.source_files(self.tag, sums.read_bytes())
        with patch.object(public, "listing", return_value=assets):
            self.assertEqual(public.check_assets(record, expected), [])
            assets[0]["digest"] = "sha256:" + "f" * 64
            with self.assertRaisesRegex(ValueError, "digest differs"):
                public.check_assets(record, expected)

    def test_light_panther_kit(self):
        from unittest.mock import patch
        import build_panther_x2 as kit
        import tarfile
        out = self.root / "output/m4/panther-x2"
        # Match the builder's guarded output tree without any external Docker calls.
        (self.root / "output").mkdir()
        def compile_fixture(path, version):
            path.write_bytes(b"fixture")
            return path.read_bytes()

        with patch.object(kit, "OUT", out), patch.object(kit, "run", side_effect=AssertionError("Docker")), \
                patch.object(kit, "compile_binary", side_effect=compile_fixture), \
                patch.object(sys, "argv", ["build_panther_x2.py", "--skip-engine-export"]):
            kit.main()
        light = out / "light"
        self.assertFalse((light / engine_packages.NAME).exists())
        with tarfile.open(next(light.glob("*.tar.gz")), "r:gz") as archive:
            self.assertNotIn(kit.ENGINE, archive.getnames())
            self.assertNotIn(engine_packages.NAME, archive.getnames())
            self.assertNotIn(engine_packages.NAME.encode(), archive.extractfile(kit.SUMS).read())
            self.assertTrue(set(policy.LEGAL) <= set(archive.getnames()))

    def test_local_engine_notices(self):
        import engine_archive
        import tarfile
        layer = self.root / "layer.tar"
        for error in ("", "missing", "changed", "duplicate"):
            with tarfile.open(layer, "w") as output:
                for name in policy.LEGAL:
                    repeats = 1
                    data = (policy.ROOT / name).read_bytes()
                    if name == "NOTICE":
                        if error == "missing":
                            continue
                        if error == "changed":
                            data = b"x" + data[1:]
                        if error == "duplicate":
                            repeats = 2
                    for _ in range(repeats):
                        engine_archive.kit.add(output, "usr/local/share/licenses/seenzus-gateway/" + name, data)
            if error:
                with self.assertRaisesRegex(ValueError, "engine notice"):
                    engine_archive.check_notices(layer)
            else:
                engine_archive.check_notices(layer)

    def test_notice_stub_and_workflow_order(self):
        from unittest.mock import patch
        original = policy.read
        fake = "\n".join(line for line in original(policy.LEGAL[-1]).splitlines() if line.startswith("== "))
        fake += "\nEclipse Distribution License\nGorilla Websockets\nUNICODE LICENSE V3\n"
        with patch.object(policy, "read", side_effect=lambda n: fake if n == policy.LEGAL[-1] else original(n)):
            with self.assertRaisesRegex(ValueError, "license"):
                policy.check_legal()
        workflow = original(".github/workflows/release.yml")
        policy.check_release_order(workflow)
        for marker in ["scripts/anonymous_engine.py", "--check-channel", "scripts/engine_sources.py verify", "scripts/engine_sources.py build",
                       "scripts/ota_release.py", "--expected-public-key", "--stage", "--proof-dir", "--public-commit", "--source-sums",
                       "scripts/release_batch.py trust", "vars.SEENZUS_GATEWAY_OTA_HISTORICAL_KEYS",
                       'preflight_index "$engine_target"', "$engine-gateway-${GITHUB_REF_NAME#v}",
                       "scripts/release_batch.py restore", "--fresh", "--previous", "--source-base",
                       "scripts/release_batch.py seal", "scripts/release_batch.py store", "scripts/release_batch.py compare"]:
            with self.assertRaises(ValueError):
                policy.check_release_order(workflow.replace(marker, "") + "\n" + marker)
        with self.assertRaises(ValueError):
            policy.check_release_order(workflow.replace("type=oci,", "--push type=oci,"))


class Signing(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory(prefix="m4b-signer-")
        self.addCleanup(tmp.cleanup)
        self.folder = Path(tmp.name)
        self.key = ota.signer(io.BytesIO(os.urandom(32)))
        self.base = "https://updates.example.org/seenzus-gateway"
        self.release = {
            "version": "1.2.3",
            "engine_image": "ghcr.io/neuron-future/seenzus-gateway-engine@sha256:" + "1" * 64,
            "targets": {
                target: {"binary": policy.binary(target), "bytes": 1024, "sha256": policy.sha(target.encode())}
                for target in policy.TARGETS
            },
        }
        ota.sign(self.folder, self.release, self.base, "beta", self.key)

    def test_extract_both_immutable_images(self):
        import tarfile
        from unittest.mock import patch, call
        image = self.release["engine_image"]
        repo = image.split("@")[0]
        manifest = {"manifests": [
            {"platform": {"os": "linux", "architecture": arch}, "digest": "sha256:" + digit * 64}
            for arch, digit in zip(engine_packages.ARCHES, "ab")]}
        file = io.BytesIO()
        rows = b"demo:amd64\t1\tdemo\t1\n"
        with tarfile.open(mode="w", fileobj=file) as archive:
            item = tarfile.TarInfo("PACKAGES.tsv")
            item.size = len(rows)
            archive.addfile(item, io.BytesIO(rows))
        cid = "c" * 64
        with patch.object(engine_packages, "docker", side_effect=[
                json.dumps(manifest), *([cid.encode(), file.getvalue(), b""] * 2)]) as docker:
            data = engine_packages.collect(image)
            self.assertEqual(data.count(rows), 2)
            for arch, m in zip(engine_packages.ARCHES, manifest["manifests"]):
                self.assertIn(call("create", "--pull", "always", "--platform", "linux/" + arch,
                                   repo + "@" + m["digest"]), docker.call_args_list)
        with patch.object(engine_packages, "docker", side_effect=[cid.encode(), b"", b""]) as docker:
            with self.assertRaises(tarfile.ReadError):
                engine_packages.extract("arm64", "sha256:" + "b" * 64)
            docker.assert_called_with("rm", "-v", cid)

    def test_exact_bytes_and_targets(self):
        raw = (self.folder / ota.MANIFEST).read_bytes()
        signature = (self.folder / ota.SIGNATURE).read_bytes()
        self.assertEqual(len(signature), 64)
        self.key.public_key().verify(signature, raw)
        self.assertEqual(ota.verify(self.folder, self.release), ota.public_hex(self.key).encode())
        doc = json.loads(raw)
        self.assertEqual(doc["engine_image"], self.release["engine_image"])
        self.assertEqual(doc["channel"], "beta")
        for platform, binary in self.release["targets"].items():
            self.assertEqual(doc["targets"][platform], {
                "url": f"{self.base}/beta/v1.2.3/{binary['sha256']}/{binary['binary']}",
                "size": binary["bytes"], "sha256": binary["sha256"],
            })
        # Even a harmless trailing space must invalidate the signature.
        (self.folder / ota.MANIFEST).write_bytes(raw + b" ")
        with self.assertRaisesRegex(ValueError, "signature"):
            ota.verify(self.folder, self.release)

    def test_public_channel(self):
        base = "https://neuron-future.github.io/seenzus-gateway-releases/ota"
        ota.sign(self.folder, self.release, base, "stable", self.key)
        pin = ota.public_hex(self.key).encode()
        self.assertEqual(ota.verify(self.folder, self.release), pin)
        doc = json.loads((self.folder / ota.MANIFEST).read_bytes())
        self.assertEqual(doc["notes_url"], "https://github.com/neuron-future/seenzus-gateway-releases/releases/tag/v1.2.3")
        for target, info in self.release["targets"].items():
            self.assertEqual(doc["targets"][target]["url"],
                             f"{base}/stable/v1.2.3/{info['sha256']}/{info['binary']}")
        from unittest.mock import patch
        with patch.dict(os.environ, OTA_PUBLIC_KEY_HEX=pin.decode()):
            self.assertEqual(ota.expected_pin(), pin)

    def test_approved_signer(self):
        seed = os.urandom(32)
        pin = ota.public_hex(ota.signer(io.BytesIO(seed)))
        for bad in ("", "f" * 64, pin.upper(), pin + "\n"):
            with self.assertRaises(ValueError):
                ota.approved_pin(io.BytesIO(base64.b64encode(seed)), bad)
        self.assertEqual(ota.approved_pin(io.BytesIO(base64.b64encode(seed)), pin), pin)

    def test_channel_rotation(self):
        from unittest.mock import patch
        repo = self.folder / "pages"
        repo.mkdir()
        def git(*args):
            return subprocess.check_output(["git", "-c", "core.hooksPath=/dev/null",
                                            "-c", "user.name=Test", "-c", "user.email=test@example.org",
                                            "-c", "commit.gpgSign=false", *args], cwd=repo)
        git("init", "-q", "-b", "main")
        git("commit", "-qm", "initial", "--allow-empty")
        old = ota.public_hex(self.key).encode()
        ota.sign(self.folder, self.release, pages.BASE, "stable", self.key)
        pages.stage(repo, {"ota/stable/" + n: (self.folder/n).read_bytes() for n in ota.OUTPUTS}, old)
        git("commit", "-qm", "previous")
        new = ota.signer(io.BytesIO(os.urandom(32)))
        pin = ota.public_hex(new)
        with patch.object(policy, "version", return_value="1.2.4"), patch.object(policy, "OUTPUT", self.folder), \
                patch.dict(os.environ, OTA_PUBLIC_KEY_HEX=pin):
            synthetic_release(self.folder / "release", new)
            argv = ["ota_pages.py", "v1.2.4", str(repo), "--expected-public-key", pin]
            with patch.object(sys, "argv", argv + ["--allow-key-rotation-to", pin]), \
                    self.assertRaisesRegex(ValueError, "distribution proofs"):
                pages.main()
            self.assertFalse(git("diff", "--cached", "--name-only"))
            import distribution
            source, proofs = self.folder / "sources", self.folder / "proofs"
            source.mkdir()
            inventory = engine_packages.NAME
            release = self.folder / "release"
            (source / inventory).write_bytes((release / inventory).read_bytes())
            archive = sources.archive_name("v1.2.4")
            (source / archive).write_bytes(b"synthetic source for rotation")
            (source / sources.SUMS).write_bytes("".join(
                f"{sources.digest(source / name)}  {name}\n" for name in (inventory, archive)).encode())
            distribution.sign(release, "v1.2.4", source, proofs, new)
            argv += ["--source-sums", str(source / sources.SUMS), "--proof-dir", str(proofs)]
            for extra in ([], ["--allow-key-rotation-to", old.decode()]):
                with patch.object(sys, "argv", argv + extra), self.assertRaisesRegex(ValueError, "rotation"):
                    pages.main()
                self.assertFalse(git("diff", "--cached", "--name-only"))
            with patch.object(sys, "argv", argv + ["--allow-key-rotation-to", pin]):
                pages.main()
            self.assertEqual(git("show", ":ota/stable/ota-public-key.hex"), pin.encode() + b"\n")

    def test_signer_preflight(self):
        from unittest.mock import patch
        seed = os.urandom(32)
        pin = ota.public_hex(ota.signer(io.BytesIO(seed)))
        self.assertEqual(ota.derive_pin(io.BytesIO(base64.b64encode(seed))), pin)
        for bad in [b"", b"!", base64.b64encode(seed[:-1]), base64.b64encode(seed + b"x"),
                    base64.b64encode(seed) + b"\n"]:
            with self.assertRaises(ValueError):
                ota.derive_pin(io.BytesIO(bad))
        for bad in ["", "0" * 64, "A" * 64, "a" * 63, pin + "\n"]:
            with patch.dict(os.environ, OTA_PUBLIC_KEY_HEX=bad), self.assertRaises(ValueError):
                ota.expected_pin()
        for binary in [b"", b"f" * 64 + b"\0", b"-X publicKeyHex=" + pin.encode() + b" "]:
            with self.assertRaises(ValueError):
                ota.check_pin(binary, pin.encode())

    def test_package_inventory(self):
        image = self.release["engine_image"]
        good = inventory(image)
        self.assertEqual(engine_packages.validate(good, image), good)
        for bad in [good.replace(b"arm64", b"amd64"), good.replace(b"\tdemo", b""),
                    good.replace(b"1" * 64, b"2" * 64), good[:-1]]:
            with self.assertRaises(ValueError):
                engine_packages.validate(bad, image)

    def test_pages_index(self):
        for target, info in self.release["targets"].items():
            data = target.encode() + embedded(self.key)
            info["sha256"] = policy.sha(data)
            info["bytes"] = len(data)
            (self.folder / info["binary"]).write_bytes(data)
        (self.folder / "manifest.json").write_text(json.dumps(self.release))
        (self.folder / engine_packages.NAME).write_bytes(inventory(self.release["engine_image"]))
        (self.folder / "private.zip").write_bytes(b"must stay private")
        pin = ota.public_hex(self.key).encode()
        for base, channel in ((self.base, "stable"), (pages.BASE, "beta")):
            ota.sign(self.folder, self.release, base, channel, self.key)
            with self.assertRaisesRegex(ValueError, "origin or channel"):
                pages.public_files(self.folder, "v1.2.3", pin)
        ota.sign(self.folder, self.release, pages.BASE, "stable", self.key)
        with self.assertRaisesRegex(ValueError, "client pin"):
            pages.public_files(self.folder, "v1.2.3", b"f" * 64)
        with self.assertRaisesRegex(ValueError, "Pages release"):
            pages.public_files(self.folder, "v1.2.4", pin)
        files = pages.public_files(self.folder, "v1.2.3", pin)
        expected = {".nojekyll", *("ota/stable/" + name for name in ota.OUTPUTS)}
        for target, record in self.release["targets"].items():
            path = f"ota/stable/v1.2.3/{record['sha256']}/{record['binary']}"
            self.assertEqual(files[path], target.encode() + embedded(self.key))
            expected.add(path)
        for name in (*policy.LEGAL, engine_packages.NAME):
            source = self.folder if name == engine_packages.NAME else policy.ROOT
            for prefix in ("ota/stable/", "ota/stable/v1.2.3/"):
                expected.add(prefix + name)
                self.assertEqual(files[prefix + name], (source / name).read_bytes())
        self.assertEqual(set(files), expected)
        repo = self.folder / "pages"
        repo.mkdir()

        def git(*args):
            return subprocess.check_output(["git", "-c", "core.hooksPath=/dev/null",
                                            "-c", "user.name=Test", "-c", "user.email=test@example.org",
                                            "-c", "commit.gpgSign=false", *args], cwd=repo)

        git("init", "-q", "-b", "main")
        git("commit", "-qm", "initial", "--allow-empty")
        pages.stage(repo, files, pin)
        self.assertEqual(set(git("ls-files").decode().splitlines()), expected)
        for path, data in files.items():
            self.assertEqual(git("show", ":" + path), data)
        git("commit", "-qm", "public")
        pages.stage(repo, files, pin)
        self.assertFalse(git("diff", "--cached", "--name-only"))
        with self.assertRaisesRegex(ValueError, "downgrade or replace"):
            pages.stage(repo, files, pin, new_release=True)
        # A retry can rebuild the same source tag with a new engine digest.
        rebuilt = {**self.release, "engine_image": "ghcr.io/neuron-future/seenzus-gateway-engine@sha256:" + "2" * 64}
        (self.folder / "manifest.json").write_text(json.dumps(rebuilt))
        ota.sign(self.folder, rebuilt, pages.BASE, "stable", self.key)
        (self.folder / engine_packages.NAME).write_bytes(inventory(rebuilt["engine_image"]))
        retry = pages.public_files(self.folder, "v1.2.3", pin)
        with self.assertRaisesRegex(ValueError, "downgrade or replace"):
            pages.stage(repo, retry, pin)
        self.assertFalse(git("diff", "--cached", "--name-only"))
        for version in ("1.2.2", "1.2.3"):
            changed = {**files, "ota/stable/ota-manifest.json": json.dumps({"version": version}).encode()}
            with self.assertRaisesRegex(ValueError, "downgrade"):
                pages.stage(repo, changed, pin)
        (self.folder / policy.binary("linux-arm64")).write_bytes(b"wrong")
        with self.assertRaisesRegex(ValueError, "Published bytes"):
            pages.public_files(self.folder, "v1.2.3", pin)

    def test_wrong_key(self):
        other = ota.signer(io.BytesIO(os.urandom(32)))
        (self.folder / ota.PUBLIC).write_bytes((ota.public_hex(other) + "\n").encode())
        with self.assertRaisesRegex(ValueError, "signature"):
            ota.verify(self.folder, self.release)

    def test_release_mismatch(self):
        self.release["targets"]["linux-arm64"]["sha256"] = "2" * 64
        with self.assertRaisesRegex(ValueError, "native release"):
            ota.verify(self.folder, self.release)

    def test_reject_invalid_inputs(self):
        for size in (0, 31, 33, 64):
            with self.assertRaises(ValueError):
                ota.signer(io.BytesIO(os.urandom(size)))
        for base in ("http://updates.example.org", "https://127.0.0.1", "https://user@updates.example.org",
                     self.base + "?token=example", self.base + "/../other", self.base + "\n"):
            with self.assertRaises(ValueError):
                ota.encode(self.release, base, "stable")
        for version in ("0.01.0", "1.0.0-rc", "1.2." + "3" * 64):
            with self.assertRaises(ValueError):
                ota.encode({**self.release, "version": version}, self.base, "stable")
        with self.assertRaises(ValueError):
            ota.encode(self.release, self.base, "edge")
        self.release["targets"]["windows-amd64"]["bytes"] = (128 << 20) + 1
        with self.assertRaises(ValueError):
            ota.encode(self.release, self.base, "stable")


if __name__ == "__main__":
    unittest.main()
