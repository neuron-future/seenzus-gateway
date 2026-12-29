"""Ordinary files only. No Docker daemon, USB, network, gateway or signing files."""
import ast
import gzip
import io
import json
import sqlite3
import sys
import tarfile
import tempfile
import unittest
from dataclasses import replace
from pathlib import Path
from struct import pack_into
from unittest.mock import Mock, patch

from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
from cryptography.hazmat.primitives.serialization import Encoding, PublicFormat

sys.path.insert(0, str(Path(__file__).resolve().parent))
from appliance import firstboot as boot, flash, gpt, payload as p
import engine_fixture as fixture
from appliance.journal import BootJournal
from appliance.panther import PantherKit, TARGET
from appliance import linux, linux_storage, oci

BOARD = p.Board(("fixture,x2", "fixture,soc"), "pcb", "ddr", "emmc", "mmc",
                "arm64", 512, p.digest(b"boot"))
OTA = bytes.fromhex("da391c4d4cd1617b6ff4ffaa03467d280f9f01aeb38aa89645cb2690d98152bd")
ROOT = b"r"*16


def layout(count, sector=512, entries=128):
    table = bytearray(entries*128)
    for i, uid in enumerate((b"a"*16, ROOT)):
        pack_into("<16s16sQQ", table, i*128, b"x"*16, uid, 80+i*10, 89+i*10)
    mbr = bytearray(sector)
    mbr[447:451] = b"\x00\x02\x00\xee"
    pack_into("<I", mbr, 454, 1)
    mbr[510:512] = b"\x55\xaa"
    return gpt.Layout(sector, count, bytes(mbr), b"g"*16, bytes(table), 80).resized(count)


def apply(file, patches):
    for offset, data in patches:
        file.seek(offset)
        file.write(data)
    file.flush()


def disk(path, spec, fill):
    path.write_bytes(fill * spec.end)
    with path.open("r+b") as f:
        apply(f, spec.metadata())


def engine(layer=b"layer"):
    code = p.digest(b"layer")
    config = p.canonical(dict(os="linux", architecture="arm64",
                              rootfs=dict(diff_ids=["sha256:" + code])))
    image = p.digest(config)
    record = dict(Config=image+".json", RepoTags=["seenzus-gateway-panther-stage:"+image],
                  Layers=[code+"/layer.tar"])
    archive = io.BytesIO()
    with tarfile.open(fileobj=archive, mode="w:gz") as tar:
        for name, data in (("manifest.json", p.canonical([record])),
                           (record["Config"], config), (record["Layers"][0], layer)):
            info = tarfile.TarInfo(name)
            info.size = len(data)
            tar.addfile(info, io.BytesIO(data))
    manifest = p.canonical(dict(schemaVersion=2, config=dict(digest="sha256:"+image),
                                layers=[dict(digest="sha256:"+code)]))
    packages = f"# linux/arm64\tsha256:{image}\na\t1\ta\t1\n".encode()
    return dict(archive=archive, packages=packages, platform_manifest=manifest)


def release_inputs(change=None):
    blobs = {"oci-layout": b'{"imageLayoutVersion":"1.0.0"}'}

    def add(content, media):
        code = p.digest(content)
        blobs["blobs/sha256/" + code] = content
        return dict(mediaType=oci.OCI + media, size=len(content), digest="sha256:" + code)

    manifests = []
    inventory = b""
    for arch in ("amd64", "arm64"):
        runtime, files = fixture.runtime(), fixture.files()
        if change:
            change(arch, runtime, files)
        buf = io.BytesIO()
        with tarfile.open(fileobj=buf, mode="w:") as archive:
            fixture.add_files(archive, files + [("platform", arch.encode())])
        layer = buf.getvalue()
        config = p.canonical(dict(os="linux", architecture=arch, config=runtime,
                                  rootfs=dict(type="layers", diff_ids=["sha256:"+p.digest(layer)])))
        manifest = p.canonical(dict(schemaVersion=2, config=add(config, "config.v1+json"),
                                    layers=[add(gzip.compress(layer, mtime=0), "layer.v1.tar+gzip")]))
        desc = add(manifest, "manifest.v1+json")
        desc["platform"] = dict(os="linux", architecture=arch)
        manifests.append(desc)
        inventory += p.engine_packages.section(arch, desc["digest"], b"a\t1\ta\t1\n")
    index = p.canonical(dict(schemaVersion=2, mediaType=oci.OCI+"index.v1+json", manifests=manifests))
    root = add(index, "index.v1+json")
    pin = oci.REPO + "@" + root["digest"]
    blobs["index.json"] = p.canonical(oci.wrapper(pin, len(index)))
    archive = io.BytesIO()
    with tarfile.open(fileobj=archive, mode="w:") as tar:
        for name, content in blobs.items():
            info = tarfile.TarInfo(name)
            info.size = len(content)
            tar.addfile(info, io.BytesIO(content))
    return pin, dict(archive=archive, packages=f"# index\t{root['digest']}\n".encode()+inventory,
                     platform_manifest=manifest)


class ReleaseIdentity(unittest.TestCase):
    def test_other_platform_identity(self):
        for name, mutate in fixture.invalid_identities():
            def change(arch, runtime, files):
                if arch == "amd64":
                    mutate(runtime, files)
            with self.subTest(name=name):
                pin, inputs = release_inputs(change)
                with self.assertRaises(ValueError):
                    p.inspect_engine(**inputs, arch="arm64", release=pin)

    def test_self_consistent_wrong_path(self):
        def wrong(arch, runtime, files):
            if arch == "arm64":
                runtime["Env"][0] = "PYTHONPATH=/config/deps/ha-2026.12.1-py314"
        pin, inputs = release_inputs(wrong)
        with self.assertRaises(ValueError):
            p.inspect_engine(**inputs, arch="arm64", release=pin)


class Fixture(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        disk(self.root/"raw", layout(160), b"A")
        self.raw = (self.root/"raw").open("rb")
        self.addCleanup(self.raw.close)
        self.inputs = engine()
        evidence = p.inspect_engine(**self.inputs, arch="arm64")
        self.seed = p.Seed("fixture", b"fixture binary", OTA, p.digest(b"base"),
                           p.digest(b"release"), evidence, ROOT)
        key = Ed25519PrivateKey.generate()
        self.pub = key.public_key().public_bytes(Encoding.Raw, PublicFormat.Raw)
        self.sig = key.sign(p.assemble(BOARD, self.raw, self.seed))
        self.image = self.verify()

    def verify(self, **changes):
        args = dict(board=BOARD, raw=self.raw, seed=self.seed, signature=self.sig,
                    image_key=self.pub, release_check=lambda *_: True, approved=(BOARD,),
                    fixture=True, **self.inputs)
        return p.verify(**dict(args, **changes))

    def setup_plan(self, count=300, entries=128):
        self.path = self.root/"disk"
        disk(self.path, layout(count, entries=entries), b"B")
        self.device = flash.Device("port", "private-asset", "one", BOARD, "user", 512,
                                   count, "fixture-tool")
        self.backup = p.digest(self.path.read_bytes())
        self.plan = self.build([self.device])

    def build(self, devices):
        with self.path.open("rb") as before:
            return flash.flash_plan(self.image, devices, before, self.backup, self.raw,
                                    expected=self.device)

    def connect(self):
        db = sqlite3.connect(self.root/"journal")
        self.addCleanup(db.close)
        self.ledger = flash.Attestor(db)

    def attest(self, phase, devices=None):
        with self.path.open("rb") as readback:
            return self.ledger.attest(self.plan, devices or [self.device], phase, readback)

    def copy(self):
        with self.path.open("r+b") as f:
            apply(f, [(0, gpt.read(self.raw, 0, self.image.layout.end))])

    def damage(self, offset):
        with self.path.open("r+b") as f:
            apply(f, [(offset, b"!")])


class ProofTests(Fixture):
    def test_no_unsigned_panther_or_trial_in_production_request(self):
        observed = replace(BOARD, compatible=("panther,x2", "rockchip,rk3566"),
                           controller="fe310000.mmc")
        with self.assertRaises(ValueError):
            p.assemble(observed, self.raw, self.seed)
        trial = replace(self.seed, binary=b"ELF SEENZUS_GATEWAY_XIAOMI_HOME_TRIAL")
        with self.assertRaises(ValueError):
            p.assemble(BOARD, self.raw, trial)

    def test_board(self):
        with self.assertRaisesRegex(ValueError, "release OCI"):
            self.verify(fixture=False)
        with self.assertRaises(ValueError):
            self.verify(approved=())
        with self.assertRaises(ValueError):
            self.verify(approved=(replace(BOARD, pcb="other"),))

    def test_signatures(self):
        with self.assertRaises(ValueError):
            self.verify(seed=replace(self.seed, root_partuuid=b"a"*16))
        with self.assertRaises(InvalidSignature):
            self.verify(signature=bytes(64))
        with self.assertRaises(InvalidSignature):
            self.verify(seed=replace(self.seed, binary=b"wrong"))
        with self.assertRaises(ValueError):
            self.verify(seed=replace(self.seed, ota_key=bytes(32)))
        with self.assertRaises(ValueError):
            self.verify(release_check=lambda *_: False)
        with self.assertRaises(ValueError):
            self.verify(raw=io.BytesIO((self.root/"raw").read_bytes()[:-1]))

    def test_engine(self):
        with self.assertRaises(ValueError):
            self.verify(**engine(b"tampered"))
        with self.assertRaises(ValueError):
            self.verify(packages=self.inputs["packages"].replace(b"a\t1", b"b\t2"))
        with self.assertRaises(ValueError):
            self.verify(platform_manifest=self.inputs["platform_manifest"].replace(b"sha256", b"sha257"))

    def test_corruption(self):
        for offset in (450, 458, 510, 512+16, 512+32, 1024, 160*512-16385, 160*512-496):
            with self.subTest(offset=offset), self.assertRaises(ValueError):
                data = bytearray((self.root/"raw").read_bytes())
                data[offset] ^= 1
                gpt.parse(io.BytesIO(data), 512, 160)


class FlashTests(Fixture):
    def test_unapproved_panther_cannot_plan(self):
        self.setup_plan()
        observed = replace(BOARD, compatible=("panther,x2", "rockchip,rk3566"),
                           controller="fe310000.mmc")
        self.image = replace(self.image, board=observed)
        self.device = replace(self.device, board=observed)
        with self.assertRaises(ValueError):
            self.build([self.device])

    def test_capacities(self):
        for count, entries in ((160, 128), (161, 128), (193, 128), (194, 128), (300, 256)):
            with self.subTest(count=count):
                self.setup_plan(count, entries)
                self.assertEqual(self.backup, p.digest(self.path.read_bytes()))
                self.connect()
                self.assertNotIn("private-asset", str(self.attest("before")))
                self.copy()
                self.attest("raw")
                with self.path.open("r+b") as f:
                    apply(f, self.plan.patches)
                self.attest("final")
                data = self.path.read_bytes()
                dest = layout(count)
                end = min(dest.backup, 160*512)
                self.assertFalse(any(data[layout(160).backup:end]))
                if entries == 256:
                    self.assertFalse(any(data[layout(count, entries=256).backup:dest.backup]))
                self.ledger.db.close()
                # Each case models a different isolated operator database.
                self.root = self.root/"next"
                self.root.mkdir()

    def test_4k(self):
        spec = layout(160, 4096)
        disk(self.root/"four", spec, b"F")
        with (self.root/"four").open("rb") as f:
            self.assertEqual(gpt.parse(f, 4096, 160), spec)
            with self.assertRaises(ValueError):
                gpt.parse(f, 4096, 161)
            with self.assertRaises(ValueError):
                gpt.parse(f, 512, 1280)

    def test_changed_device_locks_session(self):
        self.setup_plan()
        self.connect()
        self.attest("before")
        self.copy()
        with self.assertRaises(ValueError):
            self.attest("raw", [replace(self.device, session="other")])
        with self.assertRaises(ValueError):
            self.attest("raw")

    def test_reject(self):
        with self.assertRaises(ValueError):
            self.setup_plan(159)
        self.setup_plan()
        d = self.device
        for observed in ([], [d, d], [replace(d, sector=4096)], [replace(d, count=301)],
                         [replace(d, area="boot0")], [replace(d, board=replace(BOARD, pcb="x"))]):
            with self.assertRaises(ValueError):
                self.build(observed)
        self.connect()
        for devices in ([replace(d, port="other")], [replace(d, asset="other")], [d, d]):
            with self.assertRaises(ValueError):
                self.attest("before", devices)
        self.damage(50000)
        with self.assertRaises(ValueError):
            self.attest("before")

    def test_interrupted(self):
        self.setup_plan()
        self.connect()
        self.attest("before")
        self.ledger.db.close()
        self.connect()
        with self.assertRaises(sqlite3.IntegrityError):
            self.attest("before")
        self.copy()
        with self.assertRaises(ValueError):
            self.attest("raw")

    def test_bad_raw(self):
        self.setup_plan()
        self.connect()
        self.attest("before")
        self.copy()
        self.damage(40000)
        with self.assertRaises(ValueError):
            self.attest("raw")
        self.copy()
        with self.assertRaises(ValueError):
            self.attest("raw")

    def test_bad_readback(self):
        self.setup_plan()
        self.connect()
        self.attest("before")
        self.copy()
        self.attest("raw")
        with self.path.open("r+b") as f:
            apply(f, self.plan.patches)
        self.damage(50000)
        with self.assertRaises(ValueError):
            self.attest("final")



class BootTests(Fixture):
    def test_release_archive(self):
        pin, inputs = release_inputs()
        evidence = p.inspect_engine(**inputs, arch="arm64", release=pin)
        self.assertNotEqual(evidence.runtime_id, evidence.image_id)
        self.assertEqual(evidence.runtime_id, pin.split("@")[1])
        seed = replace(self.seed, engine=evidence,
                       binary=pin.encode() + b"\0" + OTA.hex().encode() + b"\0")
        with self.assertRaisesRegex(ValueError, "binary pins"):
            self.verify(**inputs, fixture=False, seed=replace(seed, binary=b"wrong"))
        key = Ed25519PrivateKey.generate()
        pub = key.public_key().public_bytes(Encoding.Raw, PublicFormat.Raw)
        self.image = self.verify(**inputs, fixture=False, seed=seed, image_key=pub,
                                 signature=key.sign(p.assemble(BOARD, self.raw, seed)))
        self.run_boot(self.host())
        with self.assertRaises(ValueError):
            p.inspect_engine(**inputs, arch="amd64", release=pin)
        with self.assertRaises(ValueError):
            p.inspect_engine(**inputs, arch="arm64", release=oci.REPO+"@sha256:"+"0"*64)
        changed = inputs["archive"].getvalue().replace(b"offline-", b"invalid-")
        with self.assertRaises(ValueError):
            p.inspect_engine(**dict(inputs, archive=io.BytesIO(changed)), arch="arm64", release=pin)

    def test_release_install_gate(self):
        pin, inputs = release_inputs()
        engine = p.inspect_engine(**inputs, arch="arm64", release=pin)
        image = replace(self.image, engine=engine)
        script = Path(__file__).resolve().parents[1] / "deploy/panther-x2/install-panther-x2.sh"
        source = script.read_text(encoding="utf8").split("<<'PY'\n")[1].rsplit("\nPY", 1)[0]
        # Exercise the exact embedded inspect and install functions without running main.
        tree = ast.parse(source)
        tree.body = [f for f in tree.body if isinstance(f, ast.FunctionDef) and
                     f.name in ("inspect", "install_engine", "check")]
        record = dict(Id=engine.runtime_id, Os="linux", Architecture="arm64",
                      RepoDigests=[pin], RootFS=dict(Layers=list(engine.layers)))
        images = {}
        calls = []

        def run(*argv):
            calls.append(argv)
            if argv[:2] == ("docker", "load"):
                self.assertEqual(argv[-1], "/opt/seenzus/engine.oci.tar")
                images[oci.stage_name(pin)] = images[pin] = record
            elif argv[:3] == ("docker", "image", "tag"):
                self.assertEqual(argv[3:], (pin, TARGET))
                images[TARGET] = record
            elif argv[:3] == ("docker", "image", "ls"):
                return images.get(argv[-1], {}).get("Id", "")
            elif argv[:3] == ("docker", "image", "inspect"):
                if argv[-1] not in images:
                    raise OSError("missing image")
                return json.dumps([images[argv[-1]]])
            elif argv[0] != "sh" and argv[1] not in ("info", "compose"):
                self.fail(argv)

        kit = PantherKit(run)
        kit.load_local(engine, boot.STAGE)
        kit.tag_local(engine)
        kit.install_preloaded(image)
        argv = calls[-1]
        args = Mock(firstboot_preloaded_id=argv[argv.index("--firstboot-preloaded-id")+1],
                    firstboot_release=argv[argv.index("--firstboot-release")+1],
                    firstboot_layers=argv[argv.index("--firstboot-layers")+1])
        scope = dict(args=args, target=TARGET, json=json, run=run, env={})
        exec(compile(tree, str(script), "exec"), scope)
        scope["install_engine"]()
        self.assertEqual(scope["env"], {"SEENZUS_GATEWAY_INSTALL_ENGINE": pin})
        for ref, bad in ((pin, dict(RepoDigests=[])), (pin, dict(Architecture="amd64")),
                         (TARGET, dict(Id=engine.image_id)), (TARGET, dict(RepoDigests=["wrong"])),
                         (TARGET, dict(RootFS=dict(Layers=[]))), (pin, None)):
            with self.subTest(ref=ref, bad=bad):
                if bad is None:
                    images.pop(ref)
                else:
                    images[ref] = dict(record, **bad)
                scope["env"].clear()
                with self.assertRaises((SystemExit, OSError)):
                    scope["install_engine"]()
                self.assertFalse(scope["env"])
                with self.assertRaises((ValueError, OSError)):
                    kit.images(engine)
                images[ref] = record

    def test_offline_adapter(self):
        run = Mock()
        kit = PantherKit(run)
        engine = self.image.engine
        record = p.canonical([dict(Id=engine.image_id, Os="linux", Architecture="arm64",
                                   RootFS=dict(Layers=engine.layers))])
        run.side_effect = ["", "", "", "", engine.image_id, record, "", ""]
        kit.load_local(engine, boot.STAGE)
        kit.tag_local(engine)
        kit.install_preloaded(self.image)
        calls = [c.args for c in run.call_args_list]
        self.assertEqual(calls[2][:3], ("docker", "load", "--input"))
        self.assertEqual(calls[-2][:4], ("docker", "image", "tag", engine.image_id))
        self.assertIn("--firstboot-preloaded-id", calls[-1])
        self.assertIn("--firstboot-layers", calls[-1])
        self.assertFalse(any("pull" in argv for argv in calls))
        script = Path(__file__).resolve().parents[1] / "deploy/panther-x2/install-panther-x2.sh"
        source = script.read_text(encoding="utf8").split("<<'PY'\n")[1].rsplit("\nPY", 1)[0]
        compile(source, str(script), "exec")
        for flag in calls[-1]:
            if flag.startswith("--"):
                self.assertIn('"' + flag + '"', source)

    def host(self):
        h = Mock()
        h.folder = Path(tempfile.mkdtemp(dir=self.root))
        h.journal = self.open_journal(h.folder)
        h.offline.return_value = h.verify_seed.return_value = True
        h.geometry.return_value = (layout(300), False)
        h.ext4.return_value = (1024, 3)
        h.mount_root.side_effect = lambda: setattr(h.geometry, "return_value",
                                                   (h.geometry()[0], True))
        h.machine_id.return_value = ""
        h.create_machine_id.side_effect = lambda mid: setattr(h.machine_id, "return_value", mid)
        h.ensure_identity.side_effect = lambda name: setattr(h.hostname, "return_value", name)
        h.control.return_value = boot.CONTROL
        h.uv_lock.return_value = None
        h.installed_binary.return_value = None
        h.images.return_value = (None, None)
        h.stage.return_value = (0, 0, 0o700, "disk")
        h.space.return_value = [boot.Space(role, "fs", boot.RESERVE+4000, 40, 1000, 10)
                                for role in ("stage", "docker", "containerd", "runtime")]
        h.space.side_effect = lambda phase: [
            row if phase == "import" else replace(row, peak_bytes=500, peak_inodes=5)
            for row in h.space.return_value]
        expected = self.image.engine.runtime_id, self.image.engine.layers

        def gpt_write(patches):
            spec = layout(300).expand_root(ROOT)
            self.assertEqual(patches, spec.metadata())
            h.geometry.return_value = (spec, False)

        def install(image):
            h.installed_binary.return_value = image.binary
            h.uv_lock.return_value = (0, 0, 0o600, 1, True, 0, 90)

        h.write_gpt.side_effect = gpt_write
        h.check_and_resize_ext4.side_effect = lambda n: setattr(h.ext4, "return_value", (1024, n))
        h.load_local.side_effect = lambda *_: setattr(h.images, "return_value", (None, expected))
        h.tag_local.side_effect = lambda *_: setattr(h.images, "return_value", (expected, expected))
        h.install_preloaded.side_effect = install
        return h

    def open_journal(self, folder):
        databases = [sqlite3.connect(folder/name, timeout=0) for name in ("mutex", "state")]
        for db in databases:
            self.addCleanup(db.close)
        return BootJournal(*databases)

    def run_boot(self, h):
        boot.firstboot(h, self.image, layout(300), h.journal)

    def test_exclusion(self):
        h = self.host()
        other = self.open_journal(h.folder)
        with other.exclusive(), self.assertRaises(sqlite3.OperationalError):
            self.run_boot(h)
        h.write_gpt.assert_not_called()

    def test_restart(self):
        a, b = self.host(), self.host()
        self.run_boot(a)
        self.run_boot(b)
        self.assertNotEqual(a.machine_id(), b.machine_id())
        self.assertNotEqual(a.hostname(), b.hostname())
        original = a.machine_id()
        self.run_boot(a)
        self.assertEqual(a.machine_id(), original)
        a.load_local.assert_called_once()
        a.install_preloaded.assert_called_once()
        a.write_gpt.assert_called_once()
        self.assertEqual(a.geometry()[0].partitions()[-1][:3], (90, 266, ROOT))
        self.assertEqual(a.journal.complete(), self.image.proof)
        for info in ((0, 0, 0o666, 1, True, 0, 90), (0, 0, 0o600, 1, True, 0, 91),
                     (0, 0, 0o600, 1, True, 12, 90), None):
            a.uv_lock.return_value = info
            with self.assertRaises(ValueError):
                self.run_boot(a)

    def test_interruptions(self):
        for step in ("write_gpt", "check_and_resize_ext4", "load_local", "tag_local",
                     "install_preloaded"):
            with self.subTest(step=step):
                h = self.host()
                action = getattr(h, step)
                original = action.side_effect

                def interrupt(*args):
                    original(*args)
                    raise InterruptedError()

                action.side_effect = interrupt
                with self.assertRaises(InterruptedError):
                    self.run_boot(h)
                h.journal = self.open_journal(h.folder)
                self.assertIsNone(h.journal.complete())
                self.run_boot(h)
                action.assert_called_once()
                self.assertEqual(h.journal.complete(), self.image.proof)

    def test_resume_low_space(self):
        for action in ("tag_local", "install_preloaded"):
            for role in ("stage", "runtime"):
                for low in (dict(available=0), dict(inodes=0)):
                    with self.subTest(action=action, role=role, low=low):
                        h = self.host()
                        original = h.tag_local.side_effect

                        def interrupt(*args):
                            if action == "tag_local":
                                original(*args)
                            raise InterruptedError()

                        getattr(h, action).side_effect = interrupt
                        with self.assertRaises(InterruptedError):
                            self.run_boot(h)
                        h.journal = self.open_journal(h.folder)
                        h.space.return_value = [replace(row, **low) if row.role == role else row
                                                for row in h.space.return_value]
                        h.install_preloaded.reset_mock()
                        with self.assertRaisesRegex(ValueError, "insufficient storage"):
                            self.run_boot(h)
                        h.space.assert_called_with("install")
                        h.install_preloaded.assert_not_called()
                        h.load_local.assert_called_once()

    def test_install_separate_daemon_volumes(self):
        for role in ("docker", "containerd"):
            for low in (dict(available=boot.RESERVE+499), dict(inodes=4)):
                with self.subTest(role=role, low=low):
                    h = self.host()
                    healthy = [replace(row, filesystem=row.role) for row in h.space.return_value]
                    h.space.return_value = healthy
                    tag = h.tag_local.side_effect

                    def consume(*args):
                        tag(*args)
                        h.space.return_value = [replace(row, **low) if row.role == role else row
                                                for row in healthy]

                    h.tag_local.side_effect = consume
                    for _ in range(2):
                        with self.assertRaisesRegex(ValueError, "insufficient storage"):
                            self.run_boot(h)
                        h.space.assert_called_with("install")
                        h.install_preloaded.assert_not_called()
                        h.journal = self.open_journal(h.folder)
                    h.space.return_value = healthy
                    self.run_boot(h)
                    h.install_preloaded.assert_called_once()
                    h.load_local.assert_called_once()
                    h.tag_local.assert_called_once()

    def test_import_peak_exceeded(self):
        h = self.host()
        original = h.tag_local.side_effect

        def consume(*args):
            original(*args)
            h.space.return_value[0] = replace(h.space.return_value[0], available=boot.RESERVE+1999)

        h.tag_local.side_effect = consume
        with self.assertRaisesRegex(ValueError, "insufficient storage"):
            self.run_boot(h)
        h.install_preloaded.assert_not_called()
        h.space.return_value[0] = replace(h.space.return_value[0], available=boot.RESERVE+2000)
        self.run_boot(h)
        h.install_preloaded.assert_called_once()
        h.load_local.assert_called_once()

    def test_capacity(self):
        for changes in (dict(available=boot.RESERVE+3999), dict(inodes=39)):
            h = self.host()
            h.space.return_value[0] = replace(h.space.return_value[0], **changes)
            with self.assertRaises(ValueError):
                self.run_boot(h)
            h.load_local.assert_not_called()

    def test_fail_closed(self):
        good = self.image.engine.image_id, self.image.engine.layers
        for field, result in (("images", (None, good)), ("images", ((good[0], ()), None)),
                              ("offline", False), ("doctor", False), ("ready", False),
                              ("control", "0.0.0.0:9792"), ("ssh_disabled", False),
                              ("stage", (0, 0, 0o700, "tmpfs")), ("verify_seed", False)):
            with self.subTest(field=field):
                h = self.host()
                getattr(h, field).return_value = result
                with self.assertRaises(ValueError):
                    self.run_boot(h)
                self.assertIsNone(h.journal.complete())
                h.pull.assert_not_called()
        h = self.host()
        self.run_boot(h)
        h.images.return_value = (None, None)
        with self.assertRaises(ValueError):
            self.run_boot(h)
        h.load_local.assert_called_once()


class LinuxTests(Fixture):
    def test_headless_install_only_admits_protected_preparation(self):
        data = self.root / "new-device"
        data.mkdir()
        owner = data / "local-owner.json"
        policy = data / "web-lan.json"
        policy.write_text("{}")
        owner.write_text(json.dumps({"Preinstalled": True, "Challenge": "fixture"}))
        with patch.multiple(linux, EXE=self.root / "missing-exe", UNIT=self.root / "missing-unit",
                            DATA=data, protected=Mock(return_value=Mock(st_mode=0o600, st_size=64))):
            self.assertIsNone(self.host.installed_binary())
            linux.protected.return_value.st_mode = 0o644
            with self.assertRaises(ValueError):
                self.host.installed_binary()
            linux.protected.return_value.st_mode = 0o600
            owner.write_text(json.dumps({"Install": "existing", "Verifier": "fixture"}))
            with self.assertRaises(ValueError):
                self.host.installed_binary()
            owner.write_text(json.dumps({"Preinstalled": True, "Challenge": "fixture"}))
            (data / "config.json").write_text("{}")
            with self.assertRaises(ValueError):
                self.host.installed_binary()

    def setUp(self):
        super().setUp()
        self.execute = Mock()
        self.host = linux.LinuxHost(Mock(), self.image, "a"*64, "b"*64, self.execute)

    def test_verify_seed_checks_both_oci_platforms_before_import(self):
        installer = self.root / "install.sh"
        installer.write_bytes(b"installer")
        (self.root / "seenzus-gateway").write_bytes(self.seed.binary)

        def stale(arch, runtime, files):
            if arch == "amd64":
                runtime["Env"][0] = "PYTHONPATH=/config/deps/ha-2026.12.1-py314"

        def verify(pin, inputs):
            (self.root / "engine.oci.tar").write_bytes(inputs["archive"].getvalue())
            (self.root / "platform.json").write_bytes(inputs["platform_manifest"])
            (self.root / "engine-debian-packages.tsv").write_bytes(inputs["packages"])
            image = replace(self.image, engine=replace(engine, release=pin))
            host = linux.LinuxHost(Mock(), image, p.digest(b"installer"), "b"*64, self.execute)
            return host.verify_seed(image)

        pin, inputs = release_inputs()
        engine = p.inspect_engine(**inputs, arch="arm64", release=pin)
        with patch.object(linux, "KIT", self.root), patch.object(linux, "INSTALLER", installer), \
                patch.object(linux, "protected"):
            self.assertTrue(verify(pin, inputs))
            with self.assertRaisesRegex(ValueError, "engine path: PYTHONPATH"):
                verify(*release_inputs(stale))
        self.execute.assert_not_called()

    def test_command_environment(self):
        with patch.object(linux.subprocess, "run") as proc:
            linux.run("docker", "image", "inspect", TARGET)
            args, kwargs = proc.call_args
            self.assertEqual(args[0], ("docker", "image", "inspect", TARGET))
            self.assertTrue(kwargs["check"])
            self.assertEqual(kwargs["env"]["DOCKER_HOST"], "unix:///run/docker.sock")
            self.assertFalse({"HTTP_PROXY", "DOCKER_CONTEXT", "DOCKER_CONFIG", "LD_PRELOAD"}
                             & kwargs["env"].keys())
            self.assertFalse(kwargs.get("shell"))

    def test_profile_handoff(self):
        board = replace(BOARD, arch="amd64")
        image = replace(self.image, board=board,
                        engine=replace(self.image.engine, release=oci.REPO+"@sha256:"+"a"*64))
        with self.assertRaisesRegex(ValueError, "board not approved"):
            linux.encode_profile(image, "a"*64, "b"*64)
        handoff, receipt = self.root/"verified", self.root/"receipt"
        lock = p.lock
        with patch.object(linux, "HANDOFF", handoff), patch.object(linux, "RECEIPT", receipt), \
                patch.object(linux, "protected"), patch.object(linux.platform, "machine",
                                                               return_value="x86_64"), \
                patch.object(p, "lock", side_effect=lambda observed: lock(observed, (board,))):
            data = linux.encode_profile(image, "a"*64, "b"*64)
            handoff.write_bytes(data)
            receipt.write_text(p.digest(data))
            self.assertEqual(linux.profile(False)[0], image)
            handoff.write_bytes(data+b" ")
            with self.assertRaisesRegex(ValueError, "profile mismatch"):
                linux.profile(False)

    def test_failed_reentry_and_mark(self):
        with patch.object(linux.os, "geteuid", return_value=0, create=True), \
                patch.object(linux.os, "umask"), patch.object(linux, "protected",
                    return_value=Mock(st_mode=0o700)), patch.object(linux, "LinuxDisk") as disk, \
                patch.object(linux, "STATE", self.root/"state"), \
                patch.object(linux, "DONE", self.root/"complete"), \
                patch.object(linux, "profile", return_value=(self.image, "a"*64, "b"*64, "c"*64)), \
                patch.object(linux, "run") as run, patch.object(linux, "persist") as save, \
                patch.object(boot, "firstboot", side_effect=InterruptedError) as invoke:
            disk.return_value.disk.parts = (self.image.board.controller,)
            with self.assertRaises(InterruptedError):
                linux.start()
            save.assert_not_called()
            def finish(host, image, geometry, journal):
                with journal.exclusive():
                    journal.persist(dict(installed=True, proof=image.proof, inode=7))
                    journal.mark_complete(image.proof)
            invoke.side_effect = finish
            run.side_effect = InterruptedError
            with self.assertRaises(InterruptedError):
                linux.start()
            self.assertNotIn(linux.DONE, [c.args[0] for c in save.call_args_list])
            run.side_effect = None
            linux.start()
            self.assertEqual(invoke.call_count, 2)
            self.assertEqual([c.args[0] for c in save.call_args_list],
                             [Path("/run/seenzus-finalizing")]*2 + [linux.DONE])
            save.assert_called_with(linux.DONE, self.image.proof)
            self.assertEqual(run.call_count, 2)
            run.assert_called_with("systemctl", "daemon-reload")

    def test_root_fsck_serialized(self):
        unit = (Path(__file__).resolve().parents[1]/"deploy/appliance/seenzus-grow.service").read_text()
        before = {dep for line in unit.splitlines() if line.startswith("Before=")
                  for dep in line[7:].split()}
        self.assertTrue({"systemd-fsck-root.service", "sysroot.mount"} <= before)
        self.assertIn("RequiredBy=systemd-fsck-root.service", unit)

    def test_fsck_codes(self):
        disk = object.__new__(linux.LinuxDisk)
        disk.early, disk.final, disk.root = True, object(), "fixture"
        disk.geometry = lambda: (disk.final, False)
        for code in (1, 2, 3, 4, 8, 16, 32, 128, -1):
            with self.subTest(code=code):
                disk.run = Mock(side_effect=[linux.subprocess.CalledProcessError(code, "e2fsck"), ""])
                if code == 1:
                    disk.check_and_resize_ext4(77)
                    disk.run.assert_called_with("resize2fs", "fixture", "77")
                else:
                    with self.assertRaises((ValueError, linux.subprocess.CalledProcessError)):
                        disk.check_and_resize_ext4(77)
                    disk.run.assert_called_once_with("e2fsck", "-fp", "fixture")

    def test_runtime_storage_required(self):
        self.host.on_disk = lambda path: True
        self.execute.return_value = '{"Containerd":{"Address":"/unexpected.sock"}}'
        with patch.object(linux, "protected", return_value=Mock(st_dev=1)), \
                patch.object(linux.os, "statvfs", create=True, return_value=Mock(
                    f_bavail=10**8, f_frsize=4096, f_favail=10**7)):
            for phase in ("import", "install"):
                with self.subTest(phase=phase), self.assertRaises(ValueError):
                    boot.capacity(self.host.space(phase))

    def test_running_containerd_flags(self):
        proc = self.root/"proc"
        proc.mkdir()
        with patch.object(Path, "samefile", return_value=True):
            for arg in (b"--config=/custom", b"--root=/custom", b"-c\0/other"):
                (proc/"cmdline").write_bytes(b"containerd\0"+arg+b"\0")
                with self.assertRaisesRegex(ValueError, "custom containerd arguments"):
                    linux_storage.check_process(proc, Mock())

    def test_same_path_different_mount(self):
        s = linux_storage
        info = "/var/lib/docker overlayfs /run/containerd/containerd.sock"
        detail = ("Type: io.containerd.snapshotter.v1\nID: overlayfs\nExports:\n"
                  "   root /var/lib/containerd/io.containerd.snapshotter.v1.overlayfs\n"
                  "Type: io.containerd.content.v1\nID: content\nExports:\n"
                  "   root /var/lib/containerd/io.containerd.content.v1.content\n")
        self.execute.side_effect = lambda *args: info if args[0] == "docker" else detail
        with patch.object(s.socket, "SO_PEERCRED", 17, create=True), \
                patch.object(s.socket, "AF_UNIX", 1, create=True), \
                patch.object(s.socket, "socket") as sock, patch.object(s, "check_process"), \
                patch.object(s, "docker_process", return_value=Path("/proc/456")), \
                patch.object(Path, "exists", return_value=True), \
                patch.object(Path, "samefile", autospec=True) as same:
            sock.return_value.__enter__.return_value.getsockopt.return_value = (
                s.struct.pack("3i", 123, 0, 0))
            same.return_value = True
            protected = Mock(return_value=Mock(st_dev=1))
            self.assertEqual(s.storage_root(self.execute, protected), s.ROOT)
            for path in (s.ADDRESS, "/var/lib/docker", "/run/docker.sock"):
                with self.subTest(path=path), self.assertRaisesRegex(ValueError, "dockerd view"):
                    same.side_effect = lambda a, b: a.as_posix() != "/proc/456/root" + path
                    s.storage_root(self.execute, protected)

    def test_docker_socket_responder(self):
        s = linux_storage
        self.execute.return_value = "456\n"
        with patch.multiple(s.socket, create=True, AF_UNIX=1, SO_PASSCRED=16,
                            SCM_CREDENTIALS=2, MSG_CTRUNC=8, CMSG_SPACE=lambda _: 32), \
                patch.object(s.socket, "socket") as sock, patch.object(Path, "samefile", return_value=True), \
                patch.object(Path, "lstat", return_value=Mock(st_mode=s.stat.S_IFSOCK | 0o660, st_uid=0)):
            receive = sock.return_value.__enter__.return_value.recvmsg
            for pid, uid in ((456, 0), (789, 0), (456, 1000)):
                receive.return_value = (b"H", [(s.socket.SOL_SOCKET, 2, s.struct.pack("3i", pid, uid, 0))],
                                        0, None)
                if (pid, uid) == (456, 0):
                    self.assertEqual(s.docker_process(self.execute, Mock()), Path("/proc/456"))
                else:
                    with self.assertRaisesRegex(ValueError, "responder mismatch"):
                        s.docker_process(self.execute, Mock())

    def test_snapshotter_export(self):
        detail = ("Type: io.containerd.snapshotter.v1\nID: overlayfs\nExports:\n"
                  "   root  /alt/snapshots\nType: io.containerd.content.v1\nID: content\n"
                  "Exports:\n   root  /var/lib/containerd/io.containerd.content.v1.content\n")
        self.execute.side_effect = ["/var/lib/docker overlayfs /run/containerd/containerd.sock", detail]
        with patch.object(linux_storage.socket, "SO_PEERCRED", 17, create=True), \
                patch.object(linux_storage.socket, "AF_UNIX", 1, create=True), \
                patch.object(linux_storage.socket, "socket") as sock, \
                patch.object(linux_storage, "docker_process", return_value=Path("/proc/456")), \
                patch.object(Path, "samefile", return_value=True), \
                patch.object(linux_storage, "check_process") as check:
            sock.return_value.__enter__.return_value.getsockopt.return_value = (
                linux_storage.struct.pack("3i", 123, 0, 0))
            with self.assertRaisesRegex(ValueError, "plugin roots"):
                linux_storage.storage_root(self.execute, linux.protected)
            check.assert_called_once_with(Path("/proc/123"), linux.protected)

    def test_ssh_interrupted_pair(self):
        # Synthetic file names and public output only. No private material.
        directory = self.root/"ssh"
        directory.mkdir()
        key = directory/"ssh_host_ed25519_key"
        key.write_bytes(b"fixture")
        public = key.with_suffix(".pub")
        self.host.ssh_disabled = Mock(return_value=True)
        def execute(*args):
            self.assertEqual(args[:2], ("ssh-keygen", "-y"))
            name = Path(args[-1]).name
            return {"ssh_host_ed25519_key":"ssh-ed25519", "ssh_host_ecdsa_key":"ecdsa-sha2-nistp256",
                    "ssh_host_rsa_key":"ssh-rsa"}[name] + " Zml4dHVyZQ==\n"
        self.execute.side_effect = execute
        for kind in ("ecdsa", "rsa"):
            (directory/("ssh_host_"+kind+"_key")).touch()
        with patch.object(linux, "Path", side_effect=lambda name: directory/Path(name).name), \
                patch.object(linux, "protected", side_effect=lambda path,*_: (
                    Mock(st_mode=0o600) if path.exists() else path.stat())), \
                patch.object(linux, "persist", side_effect=lambda path, data:
                             path.write_bytes(data if isinstance(data, bytes) else data.encode())):
            (directory/"hostname").write_text("fixture")
            with patch.object(linux.socket, "gethostname", return_value="fixture"):
                for partial in (None, "ssh-ed25519 invalid", "truncated"):
                    if partial:
                        public.write_text(partial)
                    self.host.ensure_identity("fixture")
                    self.assertTrue(self.host.host_keys_ready())
                    self.assertEqual(public.read_text().split(), ["ssh-ed25519", "Zml4dHVyZQ=="])
                    self.assertEqual(key.read_bytes(), b"fixture")
                self.execute.side_effect = linux.subprocess.CalledProcessError(1, "ssh-keygen")
                with self.assertRaises(linux.subprocess.CalledProcessError):
                    self.host.ensure_identity("fixture")
                self.assertTrue(self.host.ssh_disabled.called)


    def test_reentry_docker_bridge(self):
        links = [dict(ifname="br-000011112222", flags=["UP"], linkinfo=dict(info_kind="bridge")),
                 dict(ifname="veth1", flags=["UP"], master="br-000011112222",
                      linkinfo=dict(info_kind="veth"))]
        self.execute.return_value = json.dumps(links)
        self.assertTrue(self.host.offline())
        links.append(dict(ifname="eth0", flags=["UP"], master="br-000011112222"))
        self.execute.return_value = json.dumps(links)
        self.assertFalse(self.host.offline())

    def test_unit_order(self):
        deploy = Path(__file__).resolve().parents[1]/"deploy/appliance"
        unit = (deploy/"seenzus-firstboot.service").read_text()
        self.assertIn("ConditionPathExists=!/etc/seenzus-firstboot/complete", unit)
        self.assertIn("Type=oneshot", unit)
        for dep in ("ConditionFirstBoot", "network-online.target", "docker.service",
                    "seenzus-gateway.service", "Before=", "PrivateNetwork=yes"):
            self.assertNotIn(dep, unit)
        early = (deploy/"seenzus-grow.service").read_text()
        for line in ("After=initrd-root-device.target", "Before=sysroot.mount",
                     "RequiredBy=sysroot.mount", "DefaultDependencies=no"):
            self.assertIn(line, early)
        generator = (deploy/"seenzus-pending").read_text()
        for name in ("containerd.service", "docker.service", "docker.socket", "/run/seenzus-finalizing",
                     "seenzus-gateway.service", "/run/seenzus-docker-ready"):
            self.assertIn(name, generator)

    def test_completed_skip(self):
        marker = self.root/"complete"
        marker.write_text(self.image.proof)
        with patch.object(linux, "DONE", marker), patch.object(linux, "protected"), \
                patch.object(linux.os, "geteuid", return_value=0, create=True), \
                patch.object(linux, "profile") as profile, patch.object(linux, "run") as run:
            linux.start()
            profile.assert_not_called()
            run.assert_not_called()

    def test_network_gate(self):
        self.execute.return_value = '[{"ifname":"eth0","flags":["UP"]}]'
        with self.assertRaisesRegex(ValueError, "external link"):
            self.host.images(self.image.engine)
        self.execute.assert_called_once_with("ip", "-j", "-d", "link")

    def test_daemon_and_missing(self):
        self.execute.side_effect = ['[{"ifname":"lo","flags":["UP"]}]', "", "",
                                    "v2", "", ""]
        with patch.object(linux, "persist"), patch.object(linux, "storage_root"):
            self.assertEqual(self.host.images(self.image.engine), (None, None))
        self.execute.side_effect = ["", ""]
        with self.assertRaisesRegex(ValueError, "tag conflict"):
            self.host.tag_local(self.image.engine)
        calls = [c.args for c in self.execute.call_args_list]
        self.assertEqual(calls[1:3], [("systemctl", "daemon-reload"),
                                      ("systemctl", "start", "docker.service")])
        self.assertFalse(any("pull" in args for args in calls))

    def test_space_per_device(self):
        self.host.on_disk = lambda path: True
        def usage(path):
            return Mock(f_bavail=1 if path == Path("/var/lib/containerd") else 10**8,
                        f_frsize=4096, f_favail=10**7)
        for phase in ("import", "install"):
            with patch.object(linux, "storage_root", return_value=Path("/var/lib/containerd")), \
                    patch.object(linux, "protected", side_effect=lambda path, _: Mock(st_dev=str(path))), \
                    patch.object(linux.os, "statvfs", side_effect=usage, create=True):
                with self.assertRaisesRegex(ValueError, "insufficient storage"):
                    boot.capacity(self.host.space(phase))

    def test_doctor(self):
        ok = dict(engine_api="ready", control_api="ready")
        self.host.offline = Mock(return_value=True)
        with patch.object(linux, "Path") as path:
            path.return_value.exists.side_effect = [True, False]*3
            path.return_value.read_text.return_value = "hdr\n0: 0100007F:2640 remote 0A\n"
            self.execute.return_value = json.dumps(dict(ok=True, data=dict(checks=ok)))
            self.assertTrue(self.host.doctor())
            self.execute.return_value = json.dumps(dict(ok=True, data=dict(checks=dict(ok, safe_mode=True))))
            self.assertFalse(self.host.doctor())
            path.return_value.read_text.return_value = "hdr\n0: 00000000:2640 remote 0A\n"
            with self.assertRaisesRegex(ValueError, "listener"):
                self.host.doctor()

    def test_wait_for_engine_api(self):
        self.host.offline = Mock(return_value=True)
        self.host.doctor = Mock(side_effect=[False, True])
        self.execute.return_value = '{"ok":true,"data":{"engine":{"managed":true}}}'
        with patch.object(linux.time, "sleep") as sleep:
            self.assertTrue(self.host.ready())
            sleep.assert_called_once_with(3)
        self.assertEqual(self.host.doctor.call_count, 2)

    def test_x86_release_identity(self):
        kit = PantherKit(self.execute, "amd64")
        e = replace(self.image.engine, release=oci.REPO+"@sha256:"+"a"*64)
        record = dict(Id=e.runtime_id, Architecture="amd64", Os="linux", RepoDigests=[e.release],
                      RootFS=dict(Layers=e.layers))
        self.execute.return_value = json.dumps([record])
        self.assertEqual(kit.inspect(e.release, e), (e.runtime_id, e.layers))
        for change in (dict(Architecture="arm64"), dict(RepoDigests=[]), dict(Id="wrong"),
                       dict(RootFS=dict(Layers=[]))):
            self.execute.return_value = json.dumps([dict(record, **change)])
            with self.assertRaises(ValueError):
                kit.inspect(e.release, e)

    def test_no_late_writes(self):
        disk = object.__new__(linux.LinuxDisk)
        disk.early = False
        for call in (lambda: disk.write_gpt([]), lambda: disk.check_and_resize_ext4(42)):
            with self.assertRaises(ValueError):
                call()


class PantherMediaTests(unittest.TestCase):
    def test_observations_are_not_boot_approval(self):
        for controller in ("fe2b0000.mmc", "fe310000.mmc"):
            board = replace(BOARD, compatible=("panther,x2", "rockchip,rk3566"),
                            controller=controller)
            with self.subTest(controller=controller), self.assertRaises(ValueError):
                p.lock(board, (board,))
            with self.assertRaises(ValueError):
                linux.LinuxDisk(layout(256), self.fail, True, board)

    def test_observation_geometry_and_identity(self):
        from appliance import media
        for controller, card, count in (("fe2b0000.mmc", "SD", 122138624),
                                        ("fe310000.mmc", "MMC", 61071360)):
            board = replace(BOARD, compatible=("panther,x2", "rockchip,rk3566"),
                            controller=controller)
            observed = media.for_board(board)
            self.assertEqual((observed.card_type, observed.sectors, observed.sector),
                             (card, count, 512))
            for bad in (dict(arch="amd64"), dict(controller="mmcblk0"), dict(sector=4096),
                        dict(compatible=("rockchip,rk3566-ha-green", "rockchip,rk3566"))):
                with self.assertRaises(ValueError):
                    media.for_board(replace(board, **bad))

    def test_cloned_partuuid_on_other_controller_stops_root_selection(self):
        from appliance import linux_disk, media
        uid = "abcdef01-1234-5678-9abc-def012345678"
        with tempfile.TemporaryDirectory() as tmp:
            parts = []
            for index, medium in enumerate(media.OBSERVED):
                disk = Path(tmp)/medium.controller/f"mmcblk{index}"
                part = disk/(disk.name+"p2")
                part.mkdir(parents=True)
                (disk/"device").mkdir()
                (disk/"queue").mkdir()
                for name, value in (("size", medium.sectors), ("device/type", medium.card_type),
                                    ("removable", 0), ("queue/logical_block_size", 512)):
                    (disk/name).write_text(str(value))
                parts.append(part)

            def probe(command, *args):
                if command == "udevadm":
                    return "ID_PART_ENTRY_UUID=" + uid.upper()
                self.assertEqual(command, "blkid")
                return " ".join(a for a in args if a.startswith("/dev/mmcblk"))

            with patch.object(linux_disk, "root_node", return_value=(uid, 90, parts)), \
                    patch.object(linux_disk, "device", side_effect=lambda n: "/dev/"+n.name), \
                    patch.object(Path, "samefile", return_value=True):
                for target, part in zip(media.OBSERVED, parts):
                    with self.subTest(target=target.name), self.assertRaisesRegex(ValueError, "ambiguous root"):
                        linux_disk.select_root(layout(256), probe, target)
                    # A clone can also appear after the initial selection.
                    disk = object.__new__(linux.LinuxDisk)
                    disk.medium, disk.part, disk.run, disk.early = target, part, probe, True
                    disk.initial = layout(256)
                    disk.final = disk.initial.expand_root(ROOT)
                    with patch.object(linux_disk.os, "open", side_effect=self.fail):
                        with self.assertRaisesRegex(ValueError, "ambiguous root"):
                            disk.write_gpt(disk.final.metadata())
                        with self.assertRaisesRegex(ValueError, "ambiguous root"):
                            disk.check_and_resize_ext4(77)

    def test_initrd_rechecks_root_after_growth_before_handoff(self):
        image = Mock(board=BOARD, layout=layout(256))
        with patch.object(linux.os, "geteuid", create=True, return_value=0), \
                patch.object(linux.os, "umask"), patch.object(Path, "exists", return_value=True), \
                patch.object(linux, "profile", return_value=(image, "", "", "")), \
                patch.object(linux, "LinuxDisk") as disk, patch.object(boot, "grow") as grow, \
                patch.object(linux, "persist") as save:
            disk.return_value.disk.parts = (BOARD.controller,)
            disk.return_value.geometry.side_effect = ValueError("ambiguous root")
            with self.assertRaisesRegex(ValueError, "ambiguous root"):
                linux.start(early=True)
            grow.assert_called_once()
            save.assert_not_called()

    def test_only_expected_controller_is_probed(self):
        from appliance import linux_disk, media
        for medium, other in ((media.TF, media.EMMC), (media.EMMC, media.TF)):
            with self.subTest(medium=medium.name), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp).resolve()
                disk = root/medium.controller/"mmcblk7"
                part = disk/"mmcblk7p2"
                part.mkdir(parents=True)
                (disk/"device").mkdir()
                (disk/"queue").mkdir()
                for name, value in (("size", medium.sectors), ("device/type", medium.card_type),
                                    ("removable", 0), ("queue/logical_block_size", 512)):
                    (disk/name).write_text(str(value))
                board = replace(BOARD, compatible=media.COMPATIBLE, controller=medium.controller)
                foreign = root/other.controller/"mmcblk0"/"mmcblk0p2"
                (foreign.parent/"device").mkdir(parents=True)
                (foreign.parent/"device/type").write_text(medium.card_type)
                uid = "abcdef01-1234-5678-9abc-def012345678"
                identities = {str(part): "ID_PART_ENTRY_UUID="+uid, str(foreign): "ID_PART_ENTRY_UUID=01234567-02"}
                run = Mock(side_effect=lambda cmd, *args: identities[args[-1]] if cmd == "udevadm"
                           else "/dev/mmcblk7p2")
                with patch.object(linux_disk, "root_node", return_value=(uid, 90, [foreign, part])), \
                        patch.object(linux_disk, "device", side_effect=lambda n: "/dev/"+n.name), \
                        patch.object(Path, "samefile", autospec=True, return_value=True) as link:
                    chosen = media.for_board(board)
                    self.assertEqual(linux_disk.select_root(layout(256), run, chosen), (90, part))
                    link.assert_called_once_with(Path("/dev/disk/by-partuuid")/uid, "/dev/mmcblk7p2")
                    self.assertEqual(run.call_args_list[0].args[1:],
                                     ("-c", "/dev/null", "-t", "PARTUUID="+uid, "-o", "device", "/dev/mmcblk7p2"))
                    link.return_value = False
                    with self.assertRaisesRegex(ValueError, "initrd root mismatch"):
                        linux_disk.select_root(layout(256), run, chosen)
                    link.return_value = True
                    for invalid in ("", "ID_PART_ENTRY_UUID=bad", identities[str(part)]+"\n"+identities[str(foreign)]):
                        with patch.dict(identities, {str(foreign): invalid}), self.assertRaises(ValueError):
                            linux_disk.select_root(layout(256), run, chosen)
                    run.reset_mock()
                    for key, bad in (("device/type", other.card_type), ("size", medium.sectors+1),
                                     ("queue/logical_block_size", 4096), ("removable", 1)):
                        old = (disk/key).read_text()
                        (disk/key).write_text(str(bad))
                        with self.assertRaises(ValueError):
                            linux_disk.select_root(layout(256), run, chosen)
                        (disk/key).write_text(old)
                    with self.assertRaises(ValueError):
                        linux_disk.select_root(layout(256), run, other)
                    for nodes in ([foreign], [part, disk.parent/"mmcblk8"/"mmcblk8p2"]):
                        with patch.object(linux_disk, "root_node", return_value=("id", 90, nodes)), \
                                self.assertRaises(ValueError):
                            linux_disk.select_root(layout(256), run, chosen)
                    run.assert_not_called()
                    for result in ("", "/dev/mmcblk0p2", "/dev/mmcblk7p2 /dev/mmcblk7p2"):
                        with self.assertRaises(ValueError):
                            linux_disk.select_root(layout(256), Mock(return_value=result), chosen)


if __name__ == "__main__":
    unittest.main()
