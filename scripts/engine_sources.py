"""Collect exact Debian sources in a disposable trixie container, then archive offline."""
import argparse
import gzip
import hashlib
import json
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import tempfile
from urllib.parse import quote
from urllib.request import urlopen

import engine_packages as packages

SUMS = "engine-debian-sources.SHA256SUMS.txt"
LIMIT = 1900 << 20
SNAPSHOT = "https://snapshot.debian.org"
ROOT = Path(__file__).resolve().parents[1]


def check(ok, message):
    if not ok:
        raise ValueError(message)


def digest(path, algorithm="sha256"):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, algorithm).hexdigest()


def requirements(metadata):
    data = (metadata / packages.NAME).read_bytes()
    packages.validate(data, data.splitlines()[0].split(b"\t")[-1].decode())
    sources = set()
    for arch, part in zip(packages.ARCHES, data.split(b"# linux/")[1:]):
        base = metadata / arch
        rows = (base / "PACKAGES.tsv").read_bytes()
        check(part.partition(b"\n")[2] == rows, "Architecture inventory differs from OCI image")
        sources.update(platform_sources(rows, base / "os-release", base / "sources.list.d/debian.sources"))
    return sorted(sources)


def platform_sources(rows, release, origins):
    check("VERSION_CODENAME=trixie" in release.read_text().splitlines(), "Unsupported Debian distribution")
    check("Types: deb" in origins.read_text(), "Missing apt origins")
    sources = set()
    for row in rows.decode("ascii").splitlines():
        _, _, name, version = row.split("\t")
        check(re.fullmatch(r"[0-9][A-Za-z0-9.+:~-]*", version), "Invalid source version")
        sources.add((name, version))
    return sorted(sources)


def single_requirements(folder, arch, manifest):
    rows = (folder / "PACKAGES.tsv").read_bytes()
    packages.section(arch, manifest, rows)
    return platform_sources(rows, folder / "os-release", folder / "debian.sources")


def safe_name(name):
    check(re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9.+_~:-]*", name), "Unsafe source filename")
    return name


def verify_source(folder, name, version):
    dsc, = folder.glob("*.dsc")
    check(not dsc.is_symlink() and dsc.stat().st_size <= 4 << 20, "Invalid dsc")
    safe_name(dsc.name)
    text = dsc.read_text(encoding="utf-8").split("-----BEGIN PGP SIGNATURE-----")[0]
    for field, value in (("Source", name), ("Version", version)):
        check(re.findall(rf"(?m)^{field}: (.+)$", text) == [value], "Wrong Debian source identity")

    def listing(field, width):
        block, = re.findall(rf"(?m)^{field}:[ \t]*\n((?:[ \t].+\n?)+)", text)
        result = {}
        for line in block.splitlines():
            code, size, filename = line.split()
            check(re.fullmatch(rf"[a-f0-9]{{{width}}}", code) and size.isdecimal() and
                  filename not in result, "Invalid dsc checksum")
            result[safe_name(filename)] = (code, int(size))
        check(result, "Empty source file list")
        return result

    hashes = listing("Checksums-Sha256", 64)
    files = listing("Files", 32)
    check(files.keys() == hashes.keys(), "Incomplete dsc SHA-256 list")
    for filename, (code, size) in hashes.items():
        path = folder / filename
        check(path.is_file() and not path.is_symlink() and path.stat().st_size == size == files[filename][1]
              and digest(path) == code, "Missing or corrupt Debian source file")
    return [dsc, *(folder / f for f in sorted(hashes))]


def snapshot(folder, name, version):
    # Snapshot indexes source files by SHA-1. Also require the complete
    # SHA-256 list in its .dsc, just as for authenticated apt downloads.
    url = f"{SNAPSHOT}/mr/package/{quote(name, safe='')}/{quote(version, safe='')}/srcfiles?fileinfo=1"
    with urlopen(url, timeout=90) as response:
        doc = json.load(response)
    for item in doc["result"]:
        code = item["hash"]
        check(re.fullmatch("[0-9a-f]{40}", code), "Invalid snapshot object")
        filename = safe_name(doc["fileinfo"][code][0]["name"])
        dest = folder / filename
        with urlopen(f"{SNAPSHOT}/file/{code}", timeout=180) as src, dest.open("xb") as out:
            shutil.copyfileobj(src, out)
        check(digest(dest, "sha1") == code, "Wrong snapshot content")


def download(metadata, spool, *, single=None):
    # Called only in the isolated container. Never install or execute package code.
    apt = Path("/etc/apt/sources.list.d/debian.sources")
    text = apt.read_text()
    check("Types: deb\n" in text, "Missing Debian apt configuration")
    apt.write_text(text.replace("Types: deb\n", "Types: deb deb-src\n"))
    subprocess.run(["apt-get", "-o", "Acquire::Retries=3", "update", "--error-on=any"], check=True)
    for name, version in (requirements(metadata) if single is None else single_requirements(metadata, *single)):
        dest = spool / name / version
        dest.mkdir(parents=True)
        result = subprocess.run(["apt-get", "-o", "Acquire::Retries=3", "source",
                                 "--only-source", "--download-only", name + "=" + version], cwd=dest)
        if result.returncode:
            # Never mix partial files with a historical snapshot.
            with tempfile.TemporaryDirectory(dir=spool) as tmp:
                snapshot(Path(tmp), name, version)
                for path in verify_source(Path(tmp), name, version):
                    path.replace(dest / path.name)
        verify_source(dest, name, version)


def archive_name(tag):
    check(re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", tag), "Invalid release tag")
    return f"seenzus-gateway-engine-debian-sources-{tag}.tar.gz"


def part_name(name, index):
    check(0 <= index < 676, "Too many parts")
    return name + ".part-" + chr(97 + index // 26) + chr(97 + index % 26)


def split_archive(path, limit):
    check(0 < limit <= LIMIT, "Invalid asset limit")
    if path.stat().st_size <= limit:
        return [path]
    original = digest(path)
    parts = []
    with path.open("rb") as stream:
        while stream.tell() < path.stat().st_size:
            part = path.with_name(part_name(path.name, len(parts)))
            with part.open("xb") as out:
                left = limit
                while left and (block := stream.read(min(left, 1 << 20))):
                    out.write(block)
                    left -= len(block)
            parts.append(part)
    restored = hashlib.sha256()
    for part in parts:
        with part.open("rb") as stream:
            while block := stream.read(1 << 20):
                restored.update(block)
    check(restored.hexdigest() == original, "Split archive differs from verified original")
    path.unlink()
    return parts


def verify_assets(folder, tag):
    name = archive_name(tag)
    lines = (folder / SUMS).read_text("ascii").splitlines()
    entries = [line.split("  ") for line in lines]
    names = [filename for _, filename in entries]
    check(len(names) >= 2 and names[0] == packages.NAME and
          (names[1:] == [name] or names[1:] == [part_name(name, i) for i in range(len(names)-1)]),
          "Incomplete archive or part sequence")
    check({p.name for p in folder.iterdir()} == {*names, SUMS}, "Unexpected source assets")
    for code, filename in entries:
        path = folder / filename
        check(not path.is_symlink() and 0 < path.stat().st_size <= LIMIT and digest(path) == code,
              "Source asset checksum mismatch")
    return names


def source_entries(spool, sources):
    entries = {}
    for name, version in sources:
        for path in verify_source(spool / name / version, name, version):
            entries["sources/" + path.relative_to(spool).as_posix()] = path
    return entries


def build(metadata, spool, dest, tag, limit=LIMIT):
    entries = source_entries(spool, requirements(metadata))
    for arch in packages.ARCHES:
        for name in ("os-release", "PACKAGES.tsv", "sources.list.d/debian.sources"):
            entries[f"metadata/{arch}/{name}"] = metadata / arch / name
    # Never include untracked build output, credentials or a Git checkout.
    tracked = set(subprocess.check_output(["git", "ls-files", "-z"], cwd=ROOT).decode().split("\0"))
    for name in ["engine/Dockerfile", "engine/configuration.yaml.tmpl", "engine/entrypoint.sh",
            "engine/extract_base_reqs.py", "engine/prepare_image.py", "engine/trim_arm64.py",
            "engine/constraints-2026.12.2.txt",
            ".dockerignore", "LICENSE", "NOTICE", "THIRD_PARTY_NOTICES.txt",
            "scripts/engine_sources.py", "scripts/engine_packages.py", "scripts/engine_oci.py",
            "scripts/appliance/engine_identity.py"]:
        check(name in tracked and (ROOT / name).resolve() == ROOT / name, "Untracked or redirected build input")
        entries[name] = ROOT / name
    entries[packages.NAME] = metadata / packages.NAME
    check("engine/Dockerfile" in entries, "Missing engine build inputs")
    archive = dest / archive_name(tag)
    dest.mkdir(parents=True)
    verified_archive(entries, archive)
    inv = dest / packages.NAME
    shutil.copyfile(metadata / packages.NAME, inv)
    assets = [inv, *split_archive(archive, limit)]
    (dest / SUMS).write_bytes("".join(f"{digest(p)}  {p.name}\n" for p in assets).encode())
    verify_assets(dest, tag)


def verified_archive(entries, archive):
    # Repeating a build from identical inputs must not change published checksums.
    def normalize(info):
        info.mtime = info.uid = info.gid = 0
        info.uname = info.gname = ""
        info.mode = 0o755 if info.name.endswith(".sh") else 0o644
        return info

    with archive.open("xb") as raw, gzip.GzipFile(filename="", mode="wb", fileobj=raw,
            compresslevel=1, mtime=0) as compressed, tarfile.open(fileobj=compressed, mode="w|") as output:
        for filename, path in sorted(entries.items()):
            check(path.is_file() and not path.is_symlink(), "Unexpected source path")
            output.add(path, arcname=filename, recursive=False, filter=normalize)
    # Read the finished archive back before allowing any registry writes.
    with tarfile.open(archive, "r|gz") as contents:
        for member in contents:
            original = entries.pop(member.name)
            check(member.isfile() and hashlib.file_digest(contents.extractfile(member), "sha256").hexdigest()
                  == digest(original), "Source archive verification failed")
    check(not entries, "Incomplete source archive")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    fetch = commands.add_parser("download", help="Only inside a disposable Debian trixie container")
    fetch.add_argument("metadata", type=Path)
    fetch.add_argument("spool", type=Path)
    fetch.add_argument("--single", nargs=2, metavar=("ARCH", "MANIFEST"))
    bundle = commands.add_parser("build")
    bundle.add_argument("metadata", type=Path)
    bundle.add_argument("spool", type=Path)
    bundle.add_argument("dest", type=Path)
    bundle.add_argument("tag")
    verify = commands.add_parser("verify")
    verify.add_argument("dest", type=Path)
    verify.add_argument("tag")
    args = parser.parse_args()
    if args.command == "download":
        check(Path("/.dockerenv").exists(), "Use the isolated source collector container")
        download(args.metadata, args.spool, single=args.single)
    elif args.command == "build":
        build(args.metadata, args.spool, args.dest, args.tag)
    else:
        verify_assets(args.dest, args.tag)
