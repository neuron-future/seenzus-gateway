"""Offline, in-memory release API tests. No GitHub client, network or real keys."""
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
from test_ota_release import synthetic_release, policy, ota
import distribution as dist
import engine_source_release as public
import engine_sources as sources


class LatestReadback(unittest.TestCase):
    def test_first_release_or_transport_error(self):
        for response in (b"HTTP/2 404\r\nX-Request: test\r\n\r\n{}", b"HTTP/1.1 404 Not Found\n\n{}"):
            with patch.object(public.subprocess, "run") as run:
                run.return_value.returncode = 1
                run.return_value.stdout = response
                self.assertIsNone(public.latest())
        with patch.object(public.subprocess, "run") as run:
            run.return_value.returncode = 1
            run.return_value.stdout = b"HTTP/2 403\n\n{}"
            with self.assertRaisesRegex(ValueError, "Unable to read latest"):
                public.latest()
            run.return_value.returncode = 0
            run.return_value.stdout = b'HTTP/2 200\n\n{"draft":false,"prerelease":false,"tag_name":"v0.3.2"}'
            self.assertEqual(public.latest(), "v0.3.2")


class PublicFixture:
    def install_public_api(self):
        self.main = "a" * 40
        self.tag_oid = "b" * 40
        self.tags, self.records, self.assets, self.writes = {}, {}, {}, []
        self.fail_after = None
        self.latest = None
        self.stable = self.tag
        self.downloads = []
        self.engine_checks = []
        for name, fn in (("check_engine", self.engine_checks.append), ("gh", self.api), ("listing", self.listing), ("latest", lambda: self.latest),
                         ("stable_tag", lambda: self.stable), ("build_opener", lambda *a: self)):
            replacement = patch.object(public, name, fn)
            replacement.start()
            self.addCleanup(replacement.stop)

    def listing(self, path):
        if path == public.RELEASES:
            return list(self.records.values())
        return [dict(name=n, state="uploaded", digest="sha256:" + policy.sha(data))
                for n, data in self.assets[int(path.split("/")[-2])].items()]

    def api(self, *args):
        if args[0] != "-X":
            path = args[0].removeprefix(public.API + "/git/")
            if path == "ref/heads/main":
                return json.dumps({"object": {"sha": self.main}})
            if path.startswith("matching-refs/"):
                return json.dumps([{"ref": "refs/tags/" + t} for t in self.tags])
            if path.startswith("ref/tags/"):
                return json.dumps({"ref": "refs/" + path[4:], "object": {"sha": self.tags[path[9:]]}})
            if path == "tags/" + self.tag_oid:
                return json.dumps({"object": {"type": "commit", "sha": self.main}})
            if path == "commits/" + self.main:
                return json.dumps({"parents": [{"sha": "a" * 40}]})
            self.fail(path)
        self.writes.append(args)
        fields = dict(a.split("=", 1) for a in args if "=" in a)
        if args[2] == public.API + "/git/refs":
            tag = fields["ref"].removeprefix("refs/tags/")
            self.assertNotIn(tag, self.tags)
            self.tags[tag] = fields["sha"]
        elif args[2] == public.RELEASES:
            tag = fields["tag_name"]
            self.assertIn(tag, self.tags)
            self.assertNotIn(tag, self.records)
            rid = len(self.records) + 1
            self.records[tag] = dict(id=rid, tag_name=tag, draft=True)
            self.assets[rid] = {}
            return json.dumps(self.records[tag])
        elif "--input" in args:
            rid = int(args[-1].split("/")[-2])
            path = Path(args[args.index("--input")+1])
            assert self.records[list(self.records)[rid-1]]["draft"]
            self.assertNotIn(path.name, self.assets[rid])
            if self.fail_after == len(self.assets[rid]):
                raise RuntimeError("interrupted")
            self.assets[rid][path.name] = path.read_bytes()
        else:
            self.assertEqual(args[1], "PATCH")
            record = list(self.records.values())[int(args[2].split("/")[-1])-1]
            if fields["make_latest"] == "true":
                self.assertFalse(record["draft"])
                self.assertTrue({(record["tag_name"], n) for n in self.assets[record["id"]]} <= set(self.downloads))
                self.latest = record["tag_name"]
            else:
                self.assertTrue(record["draft"])
                self.assertEqual(fields["make_latest"], "false")
                record["draft"] = False
            return json.dumps(record)

    def open(self, url, timeout):
        tag, name = url.split("/")[-2:]
        record = self.records[tag]
        self.assertFalse(record["draft"])
        self.downloads.append((tag, name))
        stream = io.BytesIO(self.assets[record["id"]][name])
        stream.status = 200
        return stream

    def stage(self):
        public.stage(self.tag, self.source, self.main, self.proofs, self.image, "a"*40)

    def atomic(self):
        self.tags[self.tag] = self.tag_oid
        self.main = "c" * 40
        (self.proof / "public-tag").write_text(self.tag_oid)
        for name in (ota.MANIFEST, sources.packages.NAME):
            (self.proof / name).write_bytes((self.release / name).read_bytes())
        dist.export(self.release, self.tag, self.proof / "installers")

    def promote(self):
        public.promote(self.tag, self.proof, self.pin, "a"*40)


class Distribution(PublicFixture, unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.tag = "v" + policy.version()
        for image in (None, "ghcr.io/neuron-future/seenzus-gateway-engine@sha256:" + "a"*64):
            paths = policy.inputs(image)
            self.assertFalse(set(paths) & {"docs/INSTALL_TEST.md", "docs/DEVELOPMENT.md",
                                           "deploy/templates.go", "deploy/Dockerfile.seenzus-gateway"})
            self.assertFalse(any(name.endswith(".go") for name in paths))
            self.assertTrue(set(policy.WRAPPERS + policy.LEGAL) <= set(paths))
        self.release = self.root / "release"
        key = ota.signer(io.BytesIO(os.urandom(32)))
        self.pin = ota.public_hex(key).encode()
        synthetic_release(self.release, key)
        self.source = self.root / "source"
        self.source.mkdir()
        self.proof = self.root / "proof"
        inventory = sources.packages.NAME
        (self.source / inventory).write_bytes((self.release / inventory).read_bytes())
        archive = self.source / sources.archive_name(self.tag)
        archive.write_bytes(b"synthetic source parts")
        paths = [self.source / inventory, *sources.split_archive(archive, 10)]
        (self.source / sources.SUMS).write_bytes("".join(
            f"{sources.digest(p)}  {p.name}\n" for p in paths).encode())
        dist.sign(self.release, self.tag, self.source, self.proof, key)
        self.proofs = dist.validate_local(self.release, self.tag, self.proof, self.pin)
        self.image = json.loads((self.release / ota.MANIFEST).read_bytes())["engine_image"]
        self.install_public_api()

    def test_anonymous_engine_gates_installer_and_latest_retries(self):
        self.stage()
        self.atomic()
        writes = self.writes.copy()
        with patch.object(public, "check_engine", side_effect=RuntimeError("denied")):
            with self.assertRaisesRegex(RuntimeError, "denied"):
                self.promote()
        self.assertEqual(writes, self.writes)
        with patch.object(public, "check_engine", side_effect=[None, RuntimeError("denied")]):
            with self.assertRaisesRegex(RuntimeError, "denied"):
                self.promote()
        self.assertIsNone(self.latest)
        self.assertFalse(self.records[self.tag]["draft"])
        create = next(w for w in self.writes if "tag_name=" + self.tag in w)
        notes = next(arg for arg in create if arg.startswith("body="))
        self.assertIn("docs/INSTALL.md", notes)
        for name in dist.archives(self.tag):
            self.assertIn(f"/releases/download/{self.tag}/{name}", notes)
        writes = self.writes.copy()
        self.promote()
        self.assertEqual(self.engine_checks, [self.image, self.image])
        self.assertEqual(self.latest, self.tag)
        self.assertEqual(self.writes[:-1], writes)
        with patch.dict(public.os.environ, HISTORICAL="true"):
            with patch.object(public, "check_engine", side_effect=RuntimeError("denied")) as gate:
                with self.assertRaisesRegex(RuntimeError, "denied"):
                    self.promote()
                gate.assert_called_once_with(self.image)
        self.assertEqual(self.writes[:-1], writes)

    def test_initial_release_and_restart_before_registry(self):
        self.stage()
        self.assertIsNone(self.latest)
        self.assertEqual({name for _, name in self.downloads}, {p.name for p in self.source.iterdir()})
        writes = self.writes.copy()
        self.stage()
        self.assertEqual(writes, self.writes)
        self.atomic()
        self.promote()
        self.assertEqual(self.latest, self.tag)
        files = self.assets[2]
        self.assertEqual(set(files), {*dist.archives(self.tag), dist.SUMS})
        self.assertEqual(files[dist.SUMS], dist.checksum(self.release, self.tag))
        for name in dist.archives(self.tag):
            self.assertEqual(files[name], (self.release / name).read_bytes())
        writes = self.writes.copy()
        self.promote()
        self.assertEqual(writes, self.writes)
        files.pop(dist.SUMS)
        with self.assertRaisesRegex(ValueError, "Incomplete"):
            self.promote()
        self.assertEqual(writes, self.writes)

    def test_interrupted_draft_resume_and_changed_digest(self):
        self.stage()
        self.atomic()
        self.fail_after = 2
        with self.assertRaisesRegex(RuntimeError, "interrupted"):
            self.promote()
        self.assertIsNone(self.latest)
        self.fail_after = None
        self.promote()
        writes = self.writes.copy()
        self.assets[2][dist.SUMS] = b"wrong"
        with self.assertRaisesRegex(ValueError, "digest differs"):
            self.promote()
        self.assertEqual(writes, self.writes)

    def test_untrusted_public_or_local_bytes(self):
        with patch.object(self, "open", return_value=io.BytesIO(b"bad")) as request:
            request.return_value.status = 200
            with self.assertRaisesRegex(ValueError, "Anonymous download differs"):
                self.stage()
        self.assertIsNone(self.latest)
        self.stage()
        self.atomic()
        writes = self.writes.copy()
        path = self.proof / "installers" / dist.archives(self.tag)[0]
        path.write_bytes(b"changed")
        with self.assertRaisesRegex(ValueError, "Installer list differs"):
            self.promote()
        for name in dist.PROOFS:
            bad = dict(self.proofs)
            bad[name] = bad[name][::-1]
            with self.assertRaises(ValueError):
                dist.verify(self.tag, (self.release / ota.MANIFEST).read_bytes(),
                            (self.release / sources.packages.NAME).read_bytes(), bad, self.pin)
        self.assertEqual(writes, self.writes)

    def test_anonymous_failure_before_latest_and_next_stable(self):
        public.check_previous(None)
        public.check_fresh(self.tag)
        self.stage()
        with self.assertRaisesRegex(ValueError, "without the sealed"):
            public.check_fresh(self.tag)
        self.atomic()
        original = self.open
        def fail(url, timeout):
            if "/download/" + self.tag + "/" in url:
                raise OSError("CDN down")
            return original(url, timeout)
        with patch.object(self, "open", side_effect=fail), self.assertRaisesRegex(ValueError, "Anonymous"):
            self.promote()
        self.assertIsNone(self.latest)
        previous = dict(tag=self.tag, oid=self.tag_oid,
                        assets={name: policy.sha(data) for name, data in self.assets[2].items()})
        with self.assertRaisesRegex(ValueError, "unfinished"):
            public.check_previous(previous)
        self.promote()
        public.check_previous(previous)
        self.stable = self.latest = "v0.3.3"
        writes = self.writes.copy()
        self.promote()
        self.assertEqual(self.latest, "v0.3.3")
        self.assertEqual(self.writes, writes)

    def test_existing_source_tag_must_match(self):
        self.tags["engine-sources-" + self.tag] = "f" * 40
        with self.assertRaisesRegex(ValueError, "tag object"):
            self.stage()
        self.assertEqual(self.writes, [])
