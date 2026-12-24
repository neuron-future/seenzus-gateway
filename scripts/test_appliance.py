"""Ordinary files only. No Docker daemon, USB, network, gateway or signing files."""
import io
import sqlite3
import tarfile
import tempfile
import unittest
from dataclasses import replace
from pathlib import Path
from struct import pack_into
from unittest.mock import Mock

from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
from cryptography.hazmat.primitives.serialization import Encoding, PublicFormat

from appliance import firstboot as boot, flash, gpt, payload as p
from appliance.journal import BootJournal
from appliance.panther import PantherKit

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
                    **self.inputs)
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
    def test_board(self):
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
        expected = self.image.engine.image_id, self.image.engine.layers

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


if __name__ == "__main__":
    unittest.main()
