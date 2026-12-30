"""Offline OCI contract, orchestration and workflow boundary tests."""
import hashlib
import io
import json
from pathlib import Path
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

import yaml

sys.path.insert(0, str(Path(__file__).resolve().parent))
import engine_candidate as oci
import engine_fixture as fixture
import engine_oci
import run_engine_candidate as jobs
import verify_engine_start as start

ROOT = Path(__file__).resolve().parents[1]
ENV = dict(GITHUB_REPOSITORY=jobs.REPO, GITHUB_REF="refs/heads/main", PROTECTED="true",
           SOURCE_SHA="a"*40, SOURCE_TREE="b"*40, GITHUB_SHA="c"*40, WORKFLOW_SHA="c"*40,
           GITHUB_EVENT_NAME="workflow_dispatch", GITHUB_RUN_ID="123", GITHUB_RUN_ATTEMPT="1")
IDS = jobs.identity(ENV)


class GateTests(unittest.TestCase):
    def test_native_builder_must_be_pinned_and_emulator_free(self):
        with patch.object(jobs, "command", return_value="unverified"), self.assertRaises(ValueError):
            jobs.check_builder("amd64")
        self.assertRegex(jobs.BUILDKIT, r"^moby/buildkit@sha256:[0-9a-f]{64}$")
        for found in ["", "/usr/bin/buildkit-qemu-aarch64", "/opt/bin/qemu-arm-static"]:
            with patch.object(jobs, "command", side_effect=[jobs.BUILDKIT, "x86_64", found]) as run:
                if found:
                    with self.assertRaisesRegex(ValueError, "emulator"):
                        jobs.check_builder("amd64")
                else:
                    jobs.check_builder("amd64")
                self.assertIn("buildx_buildkit_native0", run.call_args.args)
                self.assertIn("buildkit-qemu-*", run.call_args.args)

    def test_builder_quarantine_failure_stops_before_first_solve(self):
        with (tempfile.TemporaryDirectory() as tmp, patch.object(jobs, "gate"),
              patch.object(jobs, "native"), patch.object(jobs, "context"),
              patch.object(jobs.subprocess, "run") as run, patch.object(jobs, "build_once") as solve,
              patch.object(jobs, "check_builder", side_effect=ValueError("emulator"))):
            with self.assertRaisesRegex(ValueError, "emulator"):
                jobs.build(Path(tmp), IDS, "arm64")
            self.assertIn("image=" + jobs.BUILDKIT, run.call_args_list[0].args[0])
            self.assertIn("/usr/bin/buildkit-qemu-*", run.call_args_list[1].args[0][-1])
            solve.assert_not_called()

    def test_invalid_dispatch(self):
        for k, v in [("GITHUB_REF", "refs/heads/topic"), ("GITHUB_REPOSITORY", "fork/repo"),
                     ("GITHUB_EVENT_NAME", "push"), ("PROTECTED", "false"), ("WORKFLOW_SHA", "d"*40),
                     ("SOURCE_SHA", "a"*39), ("SOURCE_SHA", "a"*41), ("SOURCE_SHA", "g"*40),
                     ("SOURCE_SHA", "a"*40+"\n"), ("SOURCE_TREE", "main"), ("GITHUB_RUN_ATTEMPT", "0")]:
            with self.subTest(k=k, v=v), self.assertRaises(ValueError):
                jobs.identity(dict(ENV, **{k: v}))

    def test_history_and_reviewed_tree(self):
        answers = [IDS["main"], IDS["main"] + "\n" + IDS["source"], IDS["tree"]]
        with patch.object(jobs, "command", side_effect=answers) as run:
            jobs.gate(IDS)
            self.assertIn("--first-parent", run.call_args_list[1].args)
        for pos in range(3):
            invalid = answers.copy()
            invalid[pos] = "d"*40
            with patch.object(jobs, "command", side_effect=invalid), self.assertRaises(ValueError):
                jobs.gate(IDS)

    def test_host_daemon_and_qemu(self):
        for arch, machine in zip(oci.ARCHES, ["x86_64", "aarch64"]):
            for host, docker, emulators in [(machine, arch, []), ("wrong", arch, []),
                                            (machine, "wrong", []), (machine, arch, ["qemu-aarch64"])]:
                with (patch.dict(jobs.os.environ, DOCKER_HOST="", DOCKER_CONTEXT=""),
                      patch.object(jobs, "command", side_effect=["default", host, "linux/" + docker]),
                      patch.object(Path, "glob", return_value=emulators)):
                    if host == machine and docker == arch and not emulators:
                        jobs.native(arch)
                    else:
                        with self.assertRaises(ValueError):
                            jobs.native(arch)
        with patch.dict(jobs.os.environ, DOCKER_HOST="remote"), self.assertRaises(ValueError):
            jobs.native("amd64")

    def test_metrics_and_native_export_options(self):
        with patch.object(jobs.subprocess, "Popen") as popen:
            proc = popen.return_value.__enter__.return_value
            proc.stdout = ["#1 CACHED\n", "#2 DONE 0.2s\n", "#3 1.2 CACHED\n"]
            proc.wait.return_value = 0
            timing = jobs.build_once("arm64", Path("src"), Path("out"))
            args = popen.call_args.args[0]
            self.assertEqual(args[args.index("--platform") + 1], "linux/arm64")
            self.assertIn("type=oci,", args[args.index("--output") + 1])
            self.assertFalse({"--push", "--cache-from", "--cache-to"}.intersection(args))
            self.assertEqual(timing["cached_steps"], 1)
            proc.wait.return_value = 1
            with self.assertRaises(RuntimeError):
                jobs.build_once("arm64", Path("src"), Path("out"))
        with patch.object(jobs.time, "time", return_value=123):
            metric = jobs.upload_metrics(dict(ARTIFACT_DIGEST="f"*64, UPLOAD_START="120"))
            self.assertEqual(metric["upload_seconds"], 3)
            with self.assertRaises(ValueError):
                jobs.upload_metrics(dict(ARTIFACT_DIGEST=""))

    def test_smoke_uses_same_volume_and_checks_readiness_twice(self):
        cid = "f"*64
        with (patch.object(start, "docker", side_effect=["linux/amd64", "0:0 755\n0:0 644",
                                                        "", "", cid, "", "", "", "", "", ""]) as docker,
              patch.object(start, "ready") as ready):
            times = start.smoke("local", "amd64", 10, restart=True)
        calls = [c.args for c in docker.call_args_list]
        for args in calls:
            if args[0] == "run":
                self.assertIn("--network=none", args)
                self.assertIn("--pull=never", args)
        self.assertEqual(ready.call_count, 2)
        self.assertIn(("restart", "--time", "30", cid), calls)
        self.assertIn(("exec", cid, "test", "-f", "/config/.restart-check"), calls)
        self.assertEqual(set(times), {"first_seconds", "restart_seconds"})


def fixture_layout(layout, arch):
    blobs = layout / "blobs/sha256"
    blobs.mkdir(parents=True)

    def blob(raw, media):
        code = hashlib.sha256(raw).hexdigest()
        (blobs / code).write_bytes(raw)
        return {"digest": "sha256:" + code, "size": len(raw), "mediaType": media}

    layer = io.BytesIO()
    with tarfile.open(mode="w:gz", fileobj=layer) as tar:
        parent = tarfile.TarInfo("usr/local/share/seenzus-gateway")
        parent.type = tarfile.DIRTYPE
        parent.mode = 0o755
        tar.addfile(parent)
        fixture.add_files(tar, fixture.files() + [
            (parent.name + "/configuration.yaml", b"test"),
            (engine_oci.ROOT + "PACKAGES.tsv", f"demo:{arch}\t1\tdemo\t1\n".encode()),
            (engine_oci.ROOT + "os-release", b"VERSION_CODENAME=trixie\n"),
            (engine_oci.ROOT + "sources.list.d/debian.sources", b"Types: deb\n")])
    platform = {"os": "linux", "architecture": arch}
    config = blob(oci.encode(dict(platform, config=fixture.runtime())), oci.CONFIG)
    doc = dict(mediaType=oci.MANIFEST, schemaVersion=2, config=config, layers=[blob(layer.getvalue(), oci.LAYER)])
    entry = blob(oci.encode(doc), oci.MANIFEST)
    if arch == "arm64":
        entry["platform"] = platform
    oci.write_index(layout, [entry])
    return config["digest"]


class TransferTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.base = Path(tmp.name)
        self.pins, self.configs, self.evidence = {}, {}, {}
        self.merged = self.base / "merged"
        self.spool = self.base / "spool"
        deb = self.spool / "demo/1"
        deb.mkdir(parents=True)
        self.payload = deb / "demo.tar.xz"
        self.payload.write_bytes(b"demo")
        (deb / "demo.dsc").write_text("Source: demo\nVersion: 1\n"
                                      f"Checksums-Sha256:\n {oci.digest(self.payload)} 4 demo.tar.xz\n"
                                      f"Files:\n {'a'*32} 4 demo.tar.xz\n")
        self.inputs = {"build/engine/Dockerfile": ROOT / "engine/Dockerfile"}
        for arch in oci.ARCHES:
            layout = self.base / ("layout-" + arch)
            self.configs[arch] = fixture_layout(layout, arch)
            folder = self.base / arch
            manifest = oci.export(layout, folder, arch)
            sources = oci.bundle_sources(folder, self.spool, IDS, arch, manifest, self.inputs)
            self.evidence[arch] = {"manifest": manifest, "sources_sha256": sources}
            self.pins[arch] = oci.seal(folder, IDS, arch, self.evidence[arch])

    def merge(self):
        return oci.merge(self.base, self.merged, IDS, self.pins)

    def test_missing_source_blocks_first_upload(self):
        folder = self.base / "amd64"
        (folder / oci.RECORD).rename(self.base / "saved-record")
        bundle = folder / "engine-sources.tar.gz"
        if bundle.exists():
            bundle.rename(self.base / "saved-bundle")
        with self.assertRaises(ValueError):
            oci.seal(folder, IDS, "amd64", self.evidence["amd64"])
        self.assertFalse((folder / oci.RECORD).exists())

    def test_corrupt_source_rejected_at_collection(self):
        self.payload.write_bytes(b"oops")
        folder = self.base / "amd64"
        (folder / oci.SOURCE).rename(self.base / "saved-source")
        with self.assertRaisesRegex(ValueError, "corrupt Debian source"):
            oci.bundle_sources(folder, self.spool, IDS, "amd64", self.evidence["amd64"]["manifest"], self.inputs)
        self.assertFalse((folder / oci.SOURCE).exists())

    def test_swapped_source_rejected_even_if_rehashed(self):
        folder = self.base / "amd64"
        (folder / oci.SOURCE).write_bytes((self.base / "arm64" / oci.SOURCE).read_bytes())
        self.reseal("amd64")
        with self.assertRaisesRegex(ValueError, "Source archive digest"):
            self.merge()
        path = folder / oci.RECORD
        record = json.loads(path.read_bytes())
        record["evidence"]["sources_sha256"] = oci.digest(folder / oci.SOURCE)
        path.write_bytes(oci.encode(record))
        self.pins["amd64"] = oci.digest(path)
        with self.assertRaisesRegex(ValueError, "Source archive identity"):
            self.merge()
        self.assertFalse(self.merged.exists())

    def test_round_trip(self):
        pin = self.merge()
        evidence = oci.verify(self.merged, IDS, "merged", pin)
        self.assertEqual(evidence["debian_sources"], 1)
        for arch in oci.ARCHES:
            self.assertEqual(oci.inspect_merged(self.merged, self.base / ("inspect-" + arch),
                                                evidence, arch), self.configs[arch])
            self.assertIn(("demo:" + arch).encode(), (self.merged / oci.NAME).read_bytes())
        receipts = {a: dict(platform=a, merged=pin, first_seconds=3, restart_seconds=4, seconds=10)
                    for a in oci.ARCHES}
        final = self.base / "candidate"
        for bad in [dict(merged="0"*64), dict(restart_seconds=0), dict(platform="amd64")]:
            invalid = dict(receipts, arm64=dict(receipts["arm64"], **bad))
            with self.assertRaises(ValueError):
                jobs.finalize(self.base, IDS, pin, invalid, {})
            self.assertFalse(final.exists())
        code = jobs.finalize(self.base, IDS, pin, receipts, {})
        self.assertEqual(oci.verify(final, IDS, "candidate", code)["index"], evidence["index"])
        for arch in oci.ARCHES:
            archive = final / oci.SOURCES[arch]
            self.assertEqual(oci.digest(archive), oci.digest(self.base / arch / oci.SOURCE))
            with tarfile.open(archive) as tar:
                binding = json.load(tar.extractfile("SOURCE.json"))
                self.assertEqual(binding["identity"], IDS)
                self.assertEqual(binding["manifest"], self.evidence[arch]["manifest"])
                self.assertEqual(tar.extractfile("sources/demo/1/demo.tar.xz").read(), b"demo")
                self.assertEqual(tar.extractfile("build/engine/Dockerfile").read(),
                                 (ROOT / "engine/Dockerfile").read_bytes())

    def test_run_attempt_source_arch_and_pin(self):
        for field in IDS:
            with self.subTest(field=field), self.assertRaises(ValueError):
                oci.verify(self.base / "amd64", dict(IDS, **{field: "other"}), "amd64", self.pins["amd64"])
        with self.assertRaises(ValueError):
            oci.verify(self.base / "arm64", IDS, "amd64", self.pins["arm64"])
        self.pins["arm64"] = "0"*64
        with self.assertRaisesRegex(ValueError, "record SHA"):
            self.merge()
        self.assertFalse(self.merged.exists())

    def test_unapproved_file(self):
        (self.base / "amd64" / ".unexpected").write_bytes(b"")
        with self.assertRaisesRegex(ValueError, "Unexpected candidate"):
            self.merge()
        self.assertFalse(self.merged.exists())

    def test_tampered_blob_even_with_updated_transport_hashes(self):
        folder = self.base / "arm64"
        path = folder / oci.IMAGE
        with tarfile.open(path) as tar:
            offset = tar.getmember("blobs/sha256/" + self.configs["arm64"][7:]).offset_data
        data = bytearray(path.read_bytes())
        data[offset] ^= 1
        path.write_bytes(data)
        with self.assertRaisesRegex(ValueError, "file SHA"):
            self.merge()
        self.reseal("arm64")
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            self.merge()
        self.assertFalse(self.merged.exists())

    def reseal(self, arch):
        folder = self.base / arch
        record = json.loads((folder / oci.RECORD).read_bytes())
        record["files"] = oci.hashes(folder, oci.SINGLE)
        (folder / oci.RECORD).write_bytes(oci.encode(record))
        self.pins[arch] = oci.digest(folder / oci.RECORD)

    def test_debian_bytes_must_match_export(self):
        (self.base / "amd64" / "PACKAGES.tsv").write_bytes(b"demo\t2\tdemo\t1\n")
        self.reseal("amd64")
        with self.assertRaisesRegex(ValueError, "Source archive identity"):
            self.merge()
        # Even if the source bundle agrees with the modified sidecar, the OCI
        # layer still has to match independently.
        folder = self.base / "amd64"
        (folder / oci.RECORD).rename(self.base / "old-record")
        (folder / oci.SOURCE).rename(self.base / "old-source")
        entry = self.evidence["amd64"]
        entry["sources_sha256"] = oci.bundle_sources(folder, self.spool, IDS, "amd64",
                                                   entry["manifest"], self.inputs)
        self.pins["amd64"] = oci.seal(folder, IDS, "amd64", entry)
        with self.assertRaisesRegex(ValueError, "metadata differs"):
            self.merge()
        self.assertFalse(self.merged.exists())

    def test_bad_tar_paths_and_links(self):
        for i, name in enumerate(("../other", "debug.log", "index.json")):
            with tarfile.open(self.base / "bad.tar", "w:") as tar:
                item = tarfile.TarInfo(name)
                if i == 2:
                    item.type = tarfile.SYMTYPE
                    item.linkname = "other"
                tar.addfile(item)
            with self.assertRaisesRegex(ValueError, "archive member"):
                oci.unpack(self.base / "bad.tar", self.base / str(i))

    def test_failure_after_merge_does_not_leave_candidate(self):
        pin = self.merge()
        (self.merged / oci.NAME).write_bytes(b"altered")
        with self.assertRaisesRegex(ValueError, "file SHA"):
            jobs.finalize(self.base, IDS, pin, {}, {})
        self.assertFalse((self.base / "candidate").exists())


class WorkflowTests(unittest.TestCase):
    def setUp(self):
        self.doc = yaml.load((ROOT / ".github/workflows/engine-oci-candidate.yml").read_text(),
                             Loader=yaml.BaseLoader)

    def test_upload_is_last(self):
        steps = self.doc["jobs"]["candidate"]["steps"]
        self.assertEqual(steps[-1].get("id"), "send")
        self.assertIn("upload-artifact@", steps[-1]["uses"])
        self.assertTrue(any("summary" in s.get("run", "") for s in steps[:-1]))

    def test_item_approval_is_external(self):
        inputs = self.doc["on"]["workflow_dispatch"]["inputs"]
        self.assertIn("Item", inputs["source_sha"]["description"])
        self.assertIn("same", inputs["source_tree"]["description"])

    def test_whole_run_retry_notice(self):
        self.assertIn("Re-run all jobs", str(self.doc["on"]["workflow_dispatch"]["inputs"]))

    def test_sources_accompany_every_oci(self):
        for name in ("amd64", "arm64", "merge", "candidate"):
            step, = [s for s in self.doc["jobs"][name]["steps"] if s.get("id") == "send"]
            paths = step["with"]["path"]
            for suffix in ([""] if name in oci.ARCHES else ["-amd64", "-arm64"]):
                self.assertIn("engine-sources" + suffix + ".tar.gz", paths)

    def test_manual_and_readonly(self):
        text = (ROOT / ".github/workflows/engine-oci-candidate.yml").read_text()
        doc = yaml.load(text, Loader=yaml.BaseLoader)
        self.assertEqual(list(doc["on"]), ["workflow_dispatch"])
        self.assertEqual(doc["permissions"], {"contents": "read"})
        self.assertIn("github.ref == 'refs/heads/main'", text)
        self.assertIn("github.ref_protected", text)
        self.assertNotRegex(text.lower(), r"secrets|self-hosted|ghcr|release\.yml|github-token|setup-qemu|always\(")
        allowed = {"actions/checkout@11d5960a326750d5838078e36cf38b85af677262",
                   "actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9",
                   "actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333"}
        runs = doc["jobs"]
        self.assertEqual(set(runs["candidate"]["needs"]), set(runs) - {"candidate"})
        self.assertEqual(set(runs["merge"]["needs"]), set(oci.ARCHES))
        for name, job in runs.items():
            self.assertNotIn("permissions", job)
            runner = "ubuntu-24.04-arm" if name.endswith("arm64") else "ubuntu-24.04"
            self.assertEqual(job["runs-on"], runner)
            for step in job["steps"]:
                if "uses" not in step:
                    continue
                self.assertIn(step["uses"], allowed)
                inputs = step["with"]
                if "checkout@" in step["uses"]:
                    self.assertEqual(inputs["persist-credentials"], "false")
                    self.assertEqual(inputs["ref"], "$" + "{{ github.sha }}")
                else:
                    self.assertIn("github.run_id", inputs["name"])
                    self.assertIn("github.run_attempt", inputs["name"])
                    if "download-" in step["uses"]:
                        self.assertEqual(inputs["digest-mismatch"], "error")
                        self.assertEqual(set(inputs), {"name", "path", "digest-mismatch"})
                    else:
                        names = {Path(p).name for p in inputs["path"].splitlines()}
                        expected = oci.SINGLE if name in oci.ARCHES else oci.DUAL
                        self.assertEqual(names, expected | {oci.RECORD})


if __name__ == "__main__":
    unittest.main()
