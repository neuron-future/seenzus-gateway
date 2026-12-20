"""Rehearse private recovery after destroying the runner's entire workspace."""
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
from test_ota_release import synthetic_release, policy, ota
from test_distribution import PublicFixture
import engine_source_release as public
import release_batch as batch
import engine_sources as sources
import distribution as dist


class MemoryStore:
    def __init__(self):
        self.files = {}

    def create(self):
        if self.files:
            raise ValueError("No replacement")

    def put(self, path):
        if path.name in self.files:
            raise ValueError("Would overwrite")
        self.files[path.name] = path.read_bytes()

    def inventory(self):
        return {n: (n, len(raw)) for n, raw in self.files.items()}

    def read(self, aid, out):
        out.write(self.files[aid])


class Batch(PublicFixture, unittest.TestCase):
    def test_protected_history_is_restore_only(self):
        tag, commit = "v" + policy.version(), "a" * 40
        current, old, header = "b" * 64, "d" * 64, "e" * 64
        approvals = {tag: dict(commit=commit, public_key=old, header_sha256=header)}
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, clear=True), \
                patch.object(batch.subprocess, "check_output", return_value=commit.encode()), \
                patch.object(ota, "signer", side_effect=AssertionError("seed requested")), \
                patch.object(batch, "Draft") as draft:
            env, output = Path(tmp) / "approval", Path(tmp) / "output"
            os.environ.update(GITHUB_REF_NAME=tag, GITHUB_SHA=commit, RUNNER_TEMP=tmp,
                              SEENZUS_GATEWAY_OTA_APPROVED_PUBLIC_KEY_HEX=current,
                              HISTORICAL_KEYS=json.dumps(approvals), GITHUB_ENV=str(env),
                              GITHUB_OUTPUT=str(output), GH_TOKEN="fixture")
            with patch.object(sys, "argv", ["release_batch.py", "trust"]):
                batch.main()
            self.assertEqual(output.read_text().strip(), "historical=true")
            values = dict(line.split("=", 1) for line in env.read_text().splitlines())
            self.assertEqual(values, dict(HISTORICAL="true", ORIGINAL_HEADER_SHA=header,
                                          CHANNEL_PIN=current, OTA_PUBLIC_KEY_HEX=old))
            os.environ.update(values)
            for operation in ("seal", "store"):
                with patch.object(sys, "argv", ["release_batch.py", operation]), \
                        self.assertRaisesRegex(ValueError, "restore-only"):
                    batch.main()
            draft.assert_not_called()
            draft.return_value.record = None
            with patch.object(sys, "argv", ["release_batch.py", "restore"]), \
                    self.assertRaisesRegex(ValueError, "Missing approved historical batch"):
                batch.main()
            os.environ["GH_TOKEN"] = "fixture"
            draft.return_value.record = (123, True)
            with patch.object(sys, "argv", ["release_batch.py", "restore"]), \
                    patch.object(batch, "restore", return_value=("image", "base")) as restore:
                batch.main()
            self.assertEqual(restore.call_args.args[2:], (tag, commit, old.encode()))
            self.assertEqual(restore.call_args.kwargs, {"approved_header": header})
            self.assertIn("restored=true", output.read_text())

    def test_private_draft_identity(self):
        api = Mock()
        tag, commit = "v" + policy.version(), "c" * 40
        api.gh.return_value = json.dumps({"full_name": batch.PRIVATE, "private": False})
        with self.assertRaisesRegex(ValueError, "private source repository"):
            batch.Draft(api, tag, commit)
        api.find.assert_not_called()
        api.gh.return_value = json.dumps({"full_name": batch.PRIVATE, "private": True})
        api.find.return_value = (42, False)
        with self.assertRaisesRegex(ValueError, "remain private"):
            batch.Draft(api, tag, commit)
        api.find.return_value = (42, True)
        draft = batch.Draft(api, tag, commit)
        api.find.assert_called_with("private-batch-" + tag, optional=True)
        with self.assertRaisesRegex(ValueError, "Cannot replace"):
            draft.create()
        api.listing.return_value = [dict(name=batch.HEADER, state="uploaded", id=4, size=32)]
        self.assertEqual(draft.inventory(), {batch.HEADER: (4, 32)})
        api.listing.return_value *= 2
        with self.assertRaisesRegex(ValueError, "Ambiguous"):
            draft.inventory()
        api.find.return_value = (43, True)
        with self.assertRaisesRegex(ValueError, "draft changed"):
            draft.inventory()

    def test_new_runner_original_bytes_only(self):
        tag, commit, base = "v" + policy.version(), "c" * 40, "a" * 40
        key = ota.signer(io.BytesIO(os.urandom(32)))
        pin = ota.public_hex(key).encode()
        store = MemoryStore()
        with tempfile.TemporaryDirectory() as workspace:
            root = Path(workspace)
            paths = batch.layout(root, root / "out")
            raw = b"original engine index"
            digest = policy.sha(raw)
            blobs = paths["oci"] / "blobs/sha256"
            blobs.mkdir(parents=True)
            (blobs / digest).write_bytes(raw)
            (paths["oci"] / "index.json").write_text(json.dumps({"manifests": [{"digest": "sha256:" + digest}]}))
            paths["control"].write_bytes(b"control" * 50000)
            synthetic_release(paths["release"], key, index=digest)
            paths["bin"].parent.mkdir()
            paths["bin"].write_bytes((paths["release"] / policy.binary("windows-amd64")).read_bytes())
            folder = paths["sources"]
            folder.mkdir()
            inventory = sources.packages.NAME
            archive = sources.archive_name(tag)
            (folder / inventory).write_bytes((paths["release"] / inventory).read_bytes())
            (folder / archive).write_bytes(b"source")
            (folder / sources.SUMS).write_bytes("".join(
                f"{sources.digest(folder / name)}  {name}\n" for name in (inventory, archive)).encode())
            dist.sign(paths["release"], tag, folder, paths["proofs"], key)
            header = batch.seal(paths, tag, commit, key, base)
            with patch.object(batch, "LIMIT", 128 << 10):
                batch.save(store, header, paths, tag, commit, pin)
                with self.assertRaisesRegex(ValueError, "No replacement"):
                    batch.save(store, header, paths, tag, commit, pin)
        self.assertFalse(root.exists())
        original = store.files.copy()
        self.tag, self.pin = tag, pin
        self.install_public_api()
        registry, private = {}, {}
        for stage in ("sources", "engine", "control", "private draft", "Pages", "public installers", "next stable"):
            with self.subTest(stage=stage), tempfile.TemporaryDirectory() as workspace, \
                    patch.object(batch, "LIMIT", 128 << 10):
                root = Path(workspace)
                fresh = batch.layout(root, root / "out")
                image, source = batch.restore(store, fresh, tag, commit, pin)
                self.assertEqual(source, base)
                self.assertEqual(image.split("@sha256:")[1], digest)
                self.assertEqual(store.files, original)
                self.assertEqual(fresh["control"].read_bytes(), b"control" * 50000)
                self.assertEqual(batch.seal(fresh, tag, commit, key, base), header)
                with self.assertRaisesRegex(ValueError, "fresh restore"):
                    batch.restore(store, fresh, tag, commit, pin)
                self.release, self.proof = fresh["release"], fresh["proofs"]
                self.source, self.image = fresh["sources"], image
                self.proofs = dist.validate_local(self.release, tag, self.proof, pin)
                if tag not in self.tags:
                    public.check_previous(None)
                    writes = list(self.writes)
                    self.stage()
                    if stage == "sources":
                        continue
                    self.assertEqual(self.writes, writes)
                    for asset in ("engine", "control"):
                        data = (fresh["oci"] / "blobs/sha256" / digest if asset == "engine"
                                else fresh["control"]).read_bytes()
                        self.assertEqual(registry.setdefault(asset, data), data)
                        if stage == asset:
                            break
                    if stage in registry:
                        continue
                    for name in dist.archives(tag):
                        raw = (self.release / name).read_bytes()
                        self.assertEqual(private.setdefault(name, raw), raw)
                    if stage == "private draft":
                        continue
                    self.atomic()
                    self.fail_after = 2
                    with self.assertRaisesRegex(RuntimeError, "interrupted"):
                        self.promote()
                    self.assertIsNone(self.latest)
                    self.fail_after = None
                    continue
                # Recreate the read-only export in a fresh runner, never the tag.
                (self.proof / "public-tag").write_text(self.tags[tag])
                for name in (ota.MANIFEST, inventory):
                    (self.proof / name).write_bytes((self.release / name).read_bytes())
                dist.export(self.release, tag, self.proof / "installers")
                previous = dict(tag=tag, oid=self.tags[tag], assets={
                    **{n: policy.sha(data) for n, data in private.items()},
                    dist.SUMS: policy.sha(self.proofs[dist.ZIP_SUMS])})
                if stage == "public installers":
                    with self.assertRaisesRegex(ValueError, "unfinished"):
                        public.check_previous(previous)
                    self.promote()
                    self.assertEqual(self.latest, tag)
                    public.check_previous(previous)
                else:
                    with patch.dict(os.environ, HISTORICAL="true"):
                        self.latest = None
                        self.promote()
                        self.assertIsNone(self.latest)
                    self.latest = self.stable = "v0.3.3"
                    writes = list(self.writes)
                    self.promote()
                    self.assertEqual(self.latest, "v0.3.3")
                    self.assertEqual(self.writes, writes)
        self.assertEqual(self.assets[2], private | {dist.SUMS: self.proofs[dist.ZIP_SUMS]})
        with self.assertRaisesRegex(ValueError, "different commit"):
            batch.parse(header, tag, "a" * 40, pin)
        with self.assertRaisesRegex(ValueError, "different commit"):
            batch.parse(header, "v3.2.1", commit, pin)
        from cryptography.exceptions import InvalidSignature
        with self.assertRaises(InvalidSignature):
            batch.parse(header, tag, commit, ota.public_hex(ota.signer(io.BytesIO(os.urandom(32)))).encode())
        with patch.object(batch, "CAPACITY", 1024), self.assertRaisesRegex(ValueError, "storage budget"):
            batch.parse(header, tag, commit, pin)
        # A later runner has the new approval, not the old seed or checkout.
        del key
        current = ota.public_hex(ota.signer(io.BytesIO(os.urandom(32))))
        row = dict(commit=commit, public_key=pin.decode(), header_sha256=policy.sha(header))
        approval = json.dumps({tag: row})
        self.assertEqual(batch.trust(tag, commit, current, ""), (current.encode(), None))
        with self.assertRaises(ValueError):
            batch.trust(tag, "e" * 40, current, approval)
        with self.assertRaises(ValueError):
            batch.trust(tag, commit, current, approval[:-1] + "," + approval[1:])
        old, expected = batch.trust(tag, commit, current, approval)
        self.assertEqual(old, pin)
        from cryptography.exceptions import InvalidSignature
        for chosen, digest_pin, error in ((current.encode(), expected, InvalidSignature),
                                           (old, "0" * 64, ValueError), (old, expected, None)):
            with tempfile.TemporaryDirectory() as workspace, patch.object(batch, "LIMIT", 128 << 10), \
                    patch.object(ota, "signer", side_effect=AssertionError("seed requested")):
                root = Path(workspace)
                fresh = batch.layout(root, root / "out")
                if error:
                    with self.assertRaises(error):
                        batch.restore(store, fresh, tag, commit, chosen, approved_header=digest_pin)
                else:
                    self.assertEqual(batch.restore(store, fresh, tag, commit, chosen, approved_header=digest_pin)[1], base)
        for fault in ("missing", "tampered", "incomplete", "extra"):
            with tempfile.TemporaryDirectory() as workspace, patch.object(batch, "LIMIT", 128 << 10):
                root = Path(workspace)
                fresh = batch.layout(root, root / "out")
                store.files = original.copy()
                if fault == "missing":
                    del store.files[batch.HEADER]
                elif fault == "incomplete":
                    del store.files["payload-0001"]
                elif fault == "extra":
                    store.files["unexpected"] = b"unknown"
                else:
                    store.files["payload-0001"] = b"x" * len(store.files["payload-0001"])
                with self.assertRaises(ValueError):
                    batch.restore(store, fresh, tag, commit, old, approved_header=expected)
