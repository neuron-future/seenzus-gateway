"""Local-only, unsigned engine candidate transfer and OCI verification."""
import hashlib
import json
from pathlib import Path
import re
import shutil
import tarfile
import tempfile

import engine_oci as oci
import engine_sources as sources
from engine_packages import ARCHES, NAME, section, validate
from engine_sources import check, digest, requirements

IMAGE = "engine.oci.tar"
RECORD = "record.json"
SOURCE = "engine-sources.tar.gz"
SOURCES = {a: f"engine-sources-{a}.tar.gz" for a in ARCHES}
SINGLE = {IMAGE, SOURCE, "PACKAGES.tsv", "os-release", "debian.sources"}
DUAL = {IMAGE, NAME, *SOURCES.values()}
MANIFEST = "application/vnd.oci.image.manifest.v1+json"
CONFIG = "application/vnd.oci.image.config.v1+json"
LAYER = "application/vnd.oci.image.layer.v1.tar+gzip"


def encode(obj):
    return json.dumps(obj, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()


def exact_files(folder, names):
    check(not folder.is_symlink() and {p.name for p in folder.iterdir()} == names,
          "Unexpected candidate files")
    for name in names:
        path = folder / name
        check(path.is_file() and not path.is_symlink() and path.stat().st_nlink == 1,
              "Expected independent regular file")


def hashes(folder, names):
    return {k: {"bytes": (folder / k).stat().st_size, "sha256": digest(folder / k)} for k in names}


def source_identity(identity, arch, manifest, rows):
    return encode(dict(identity=identity, architecture=arch, manifest=manifest,
                       packages_sha256=hashlib.sha256(rows).hexdigest()))


def bundle_sources(folder, spool, identity, arch, manifest, context):
    # Use the exact build context of the selected tree, not the workflow checkout.
    required = sources.single_requirements(folder, arch, manifest)
    entries = sources.source_entries(spool, required)
    entries.update(context)
    for name in oci.FILES:
        entries["metadata/" + name] = folder / Path(name).name
    with tempfile.TemporaryDirectory(dir=folder.parent) as tmp:
        binding = Path(tmp) / "SOURCE.json"
        binding.write_bytes(source_identity(identity, arch, manifest, (folder / "PACKAGES.tsv").read_bytes()))
        entries["SOURCE.json"] = binding
        sources.verified_archive(entries, folder / SOURCE)
    return digest(folder / SOURCE)


def check_sources(folder, identity, kind, evidence, files):
    if kind in ARCHES:
        platforms = [(kind, SOURCE, evidence, (folder / "PACKAGES.tsv").read_bytes())]
    else:
        data = validate((folder / NAME).read_bytes(), evidence["index"])
        platforms = []
        for arch, part in zip(ARCHES, data.split(b"# linux/")[1:]):
            item = evidence["platforms"][arch]
            header, _, rows = part.partition(b"\n")
            check(header == f"{arch}\t{item['manifest']}".encode(), "Source manifest mismatch")
            platforms.append((arch, SOURCES[arch], item, rows))
    for arch, name, item, rows in platforms:
        check(item["sources_sha256"] == files[name]["sha256"], "Source archive digest mismatch")
        expected = source_identity(identity, arch, item["manifest"], rows)
        with tarfile.open(folder / name, "r|gz") as tar:
            binding = tar.next()
            check(binding and binding.name == "SOURCE.json" and binding.isfile() and
                  binding.size == len(expected) and tar.extractfile(binding).read() == expected,
                  "Source archive identity mismatch")


def seal(folder, identity, kind, evidence):
    names = SINGLE if kind in ARCHES else DUAL
    exact_files(folder, names)
    record = {"identity": identity, "kind": kind, "files": hashes(folder, names), "evidence": evidence}
    check_sources(folder, identity, kind, evidence, record["files"])
    (folder / RECORD).write_bytes(encode(record))
    return digest(folder / RECORD)


def verify(folder, identity, kind, expected):
    # The pin travels separately as a job output, never inside the download.
    names = SINGLE if kind in ARCHES else DUAL
    exact_files(folder, names | {RECORD})
    path = folder / RECORD
    check(digest(path) == expected, "Wrong record SHA-256")
    record = oci.decode(path.read_bytes())
    check(record["identity"] == identity and record["kind"] == kind, "Wrong candidate identity")
    check(record["files"] == hashes(folder, names), "Wrong candidate file SHA-256 or size")
    check_sources(folder, identity, kind, record["evidence"], record["files"])
    return record["evidence"]


def descriptor(layout, desc, media):
    check(desc["mediaType"] == media and set(desc) <= {"mediaType", "digest", "size", "platform", "annotations"},
          "Unexpected OCI descriptor")
    return oci.blob(layout, desc)


def platform_files(layout, entry, arch):
    manifest = descriptor(layout, entry, MANIFEST)
    doc = oci.decode(manifest.read_bytes())
    check(doc["schemaVersion"] == 2 and doc["mediaType"] == MANIFEST and
          set(doc) <= {"schemaVersion", "mediaType", "config", "layers", "annotations"},
          "Unexpected engine manifest")
    config = descriptor(layout, doc["config"], CONFIG)
    data = oci.decode(config.read_bytes())
    check((data["os"], data["architecture"]) == ("linux", arch), "Wrong engine config platform")
    oci.check_config(data)
    layer, = doc["layers"]
    return manifest, config, descriptor(layout, layer, LAYER)


def write_index(layout, entries):
    (layout / "oci-layout").write_bytes(encode({"imageLayoutVersion": "1.0.0"}))
    (layout / "index.json").write_bytes(encode({"schemaVersion": 2, "mediaType": oci.INDEX,
                                               "manifests": entries}))


def read_index(layout):
    obj = oci.decode((layout / "index.json").read_bytes())
    check(obj["schemaVersion"] == 2 and obj.get("mediaType", oci.INDEX) == oci.INDEX, "Invalid index")
    return obj["manifests"]


def pack(layout, paths, target):
    # Never archive the build directory, BuildKit history or unrelated blobs.
    with tarfile.open(target, "x:") as tar:
        for p in sorted({layout / "index.json", layout / "oci-layout", *paths}):
            name = p.relative_to(layout).as_posix()
            item = tarfile.TarInfo(name)
            item.size = p.stat().st_size
            with p.open("rb") as stream:
                tar.addfile(item, stream)


def unpack(path, layout):
    (layout / "blobs/sha256").mkdir(parents=True)
    seen = set()
    with tarfile.open(path, "r:") as tar:
        for item in tar:
            name = item.name
            check(item.isfile() and name not in seen and
                  re.fullmatch(r"index\.json|oci-layout|blobs/sha256/[0-9a-f]{64}", name),
                  "Invalid OCI archive member")
            seen.add(name)
            with (layout / name).open("xb") as stream:
                shutil.copyfileobj(tar.extractfile(item), stream)
    check(oci.decode((layout / "oci-layout").read_bytes()) == {"imageLayoutVersion": "1.0.0"},
          "Unexpected layout version")
    return {p.name for p in (layout / "blobs/sha256").iterdir()}


def export(layout, folder, arch):
    """Normalize a single BuildKit OCI directory, retaining the exact descriptor chain."""
    check(arch in ARCHES, "Invalid architecture")
    entry, = read_index(layout)
    if entry["mediaType"] == oci.INDEX:
        entry, = oci.decode(descriptor(layout, entry, oci.INDEX).read_bytes())["manifests"]
    platform = {"os": "linux", "architecture": arch}
    actual = entry.get("platform", platform)
    check(all(actual.get(k) == v for k, v in platform.items()), "Wrong platform")
    files = platform_files(layout, entry, arch)
    normalized = {k: entry[k] for k in ("mediaType", "digest", "size")}
    normalized["platform"] = platform
    write_index(layout, [normalized])
    folder.mkdir()
    with tempfile.TemporaryDirectory(dir=folder.parent) as tmp:
        oci.metadata(files[-1], Path(tmp))
        for name in oci.FILES:
            shutil.copyfile(Path(tmp) / name, folder / Path(name).name)
    section(arch, entry["digest"], (folder / "PACKAGES.tsv").read_bytes())
    pack(layout, files, folder / IMAGE)
    return entry["digest"]


def merge(inputs, dest, identity, pins):
    """Validate both independent records, then re-read metadata through the merged index."""
    with tempfile.TemporaryDirectory(dir=dest.parent) as tmp:
        base = Path(tmp)
        layout, meta, out = base / "merged", base / "metadata", base / "out"
        blobs = layout / "blobs/sha256"
        blobs.mkdir(parents=True)
        entries, evidence = [], {}
        for arch in ARCHES:
            folder = inputs / arch
            evidence[arch] = verify(folder, identity, arch, pins[arch])
            single = base / arch
            seen = unpack(folder / IMAGE, single)
            entry, = read_index(single)
            check(entry["platform"] == {"os": "linux", "architecture": arch} and
                  entry["digest"] == evidence[arch]["manifest"], "Wrong single manifest")
            files = platform_files(single, entry, arch)
            check(seen == {p.name for p in files}, "Unreferenced OCI blob")
            for path in files:
                if not (blobs / path.name).exists():
                    path.rename(blobs / path.name)
            entries.append(entry)
        write_index(layout, entries)
        ref = oci.prepare(layout, meta)
        source_list = requirements(meta)
        for arch in ARCHES:
            for name in oci.FILES:
                check((meta / arch / name).read_bytes() == (inputs / arch / Path(name).name).read_bytes(),
                      "Merged Debian metadata differs from single export")
        out.mkdir()
        pack(layout, blobs.iterdir(), out / IMAGE)
        shutil.copyfile(meta / NAME, out / NAME)
        for arch in ARCHES:
            shutil.copyfile(inputs / arch / SOURCE, out / SOURCES[arch])
        pin = seal(out, identity, "merged", {"index": ref, "platforms": evidence,
                                             "debian_sources": len(source_list), "input_records": pins})
        out.rename(dest)
        return pin


def inspect_merged(folder, layout, evidence, arch):
    seen = unpack(folder / IMAGE, layout)
    wrapper, = read_index(layout)
    check(wrapper["digest"] == evidence["index"], "Unexpected merged digest")
    index = descriptor(layout, wrapper, oci.INDEX)
    entries = oci.decode(index.read_bytes())["manifests"]
    check(len(entries) == 2, "Missing platform")
    referenced = {index.name}
    configs = {}
    for expected, entry in zip(ARCHES, entries):
        check(entry["platform"] == {"os": "linux", "architecture": expected} and
              entry["digest"] == evidence["platforms"][expected]["manifest"], "Wrong merged platform")
        files = platform_files(layout, entry, expected)
        referenced.update(p.name for p in files)
        configs[expected] = "sha256:" + files[1].name
    check(seen == referenced, "Unexpected merged blobs")
    return configs[arch]
