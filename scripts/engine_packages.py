"""Read the Debian inventory from immutable images without starting a container."""
import argparse
import io
import json
from pathlib import Path
import re
import subprocess
import tarfile

NAME = "engine-debian-packages.tsv"
PATH = "/usr/share/licenses/debian/PACKAGES.tsv"
ARCHES = ("amd64", "arm64")


def digest(value):
    if not re.fullmatch(r"sha256:[a-f0-9]{64}", value):
        raise ValueError("Invalid image digest")
    return value


def section(arch, image, data):
    if arch not in ARCHES or not data or not data.endswith(b"\n") or len(data) > 4 << 20:
        raise ValueError("Missing or invalid package inventory")
    for line in data.splitlines():
        if not re.fullmatch(rb"[a-z0-9][a-z0-9.+:-]*\t[!-~]+\t[a-z0-9][a-z0-9.+-]*\t[!-~]+", line):
            raise ValueError("Invalid binary/source package row")
    return f"# linux/{arch}\t{digest(image)}\n".encode() + data


def validate(data, ref):
    prefix = f"# index\t{digest(ref.split('@')[-1])}\n".encode()
    if not data.startswith(prefix):
        raise ValueError("Package inventory belongs to another image")
    parts = data[len(prefix):].split(b"# linux/")
    if len(parts) != 3 or parts[0]:
        raise ValueError("Expected both release architectures")
    for arch, part in zip(ARCHES, parts[1:]):
        header, _, rows = part.partition(b"\n")
        if b"# linux/" + part != section(arch, header.decode().split("\t")[-1], rows):
            raise ValueError("Unexpected package inventory header")
    return data


def docker(*args):
    return subprocess.check_output(["docker", *args])


def extract(arch, image, repository=None):
    ref = digest(image) if repository is None else repository + "@" + digest(image)
    mode = "never" if repository is None else "always"
    cid = docker("create", "--pull", mode, "--platform", "linux/" + arch, ref).decode().strip()
    if not re.fullmatch("[a-f0-9]{64}", cid):
        raise ValueError("Unexpected container ID")
    try:
        raw = docker("cp", cid + ":" + PATH, "-")
        with tarfile.open(fileobj=io.BytesIO(raw), mode="r:") as archive:
            item, = archive.getmembers()
            if not item.isfile() or item.name not in ("PACKAGES.tsv", "./PACKAGES.tsv") or item.size > 4 << 20:
                raise ValueError("Unexpected inventory member")
            return section(arch, image, archive.extractfile(item).read())
    finally:
        docker("rm", "-v", cid)


def collect(ref):
    repo, index = ref.split("@")
    result = f"# index\t{digest(index)}\n".encode()
    manifests = json.loads(docker("buildx", "imagetools", "inspect", "--raw", ref))["manifests"]
    for arch in ARCHES:
        entry, = [m for m in manifests if m.get("platform", {}).get("os") == "linux"
                  and m["platform"].get("architecture") == arch]
        result += extract(arch, entry["digest"], repo)
    return validate(result, ref)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("ref")
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    args.output.write_bytes(collect(args.ref))
