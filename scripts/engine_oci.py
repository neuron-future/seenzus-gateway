"""Prepare a single, immutable multi-platform OCI layout for skopeo copy."""
import argparse
import hashlib
import json
from pathlib import Path
import tarfile
import tempfile

import engine_packages as packages
from appliance.engine_identity import check_config, checked_members

INDEX = "application/vnd.oci.image.index.v1+json"
ROOT = "usr/share/licenses/debian/"
FILES = {"PACKAGES.tsv", "os-release", "sources.list.d/debian.sources"}


def decode(raw):
    def unique(pairs):
        if len({key.casefold() for key, _ in pairs}) != len(pairs):
            raise ValueError("Ambiguous OCI key")
        return dict(pairs)
    return json.loads(raw, object_pairs_hook=unique)


def blob(layout, descriptor):
    value = packages.digest(descriptor["digest"])
    path = layout / "blobs/sha256" / value[7:]
    if path.is_symlink() or not path.is_file():
        raise ValueError("Expected a regular OCI blob")
    with path.open("rb") as f:
        if (path.stat().st_size != descriptor["size"] or
                hashlib.file_digest(f, "sha256").hexdigest() != value[7:]):
            raise ValueError("OCI blob size or digest mismatch")
    return path


def metadata(layer, dest):
    # The final scratch image is a single COPY. Reject layout changes instead
    # of guessing which layer overrides a Debian metadata file.
    # Check the exported bytes on both platforms, even if the context was
    # unpacked with umask 077. Compose runs this image as the installing user.
    parent = "usr/local/share/seenzus-gateway"
    modes = {parent: 0o755,
             "usr/local/share/seenzus-gateway/configuration.yaml": 0o644}
    checked = set()
    found = set()
    with tarfile.open(layer, "r|gz") as archive:
        for path, member in checked_members(archive):
            if path in modes:
                valid = member.isdir() if path == parent else member.isfile() and member.size > 0
                if (path in checked or not valid or
                        (member.uid, member.gid, member.mode) != (0, 0, modes[path])):
                    raise ValueError(f"Invalid engine file or permissions: {path}")
                checked.add(path)
            if not path.startswith(ROOT) or path[len(ROOT):] not in FILES:
                continue
            name = path[len(ROOT):]
            if name in found or not member.isfile() or not 0 < member.size <= 4 << 20:
                raise ValueError("Invalid Debian metadata member")
            target = dest / name
            target.parent.mkdir(exist_ok=True, parents=True)
            target.write_bytes(archive.extractfile(member).read())
            found.add(name)
    if checked != modes.keys():
        raise ValueError("Missing engine file")
    if found != FILES:
        raise ValueError("Missing Debian metadata")


def prepare(layout, dest):
    path = layout / "index.json"
    if any(p.is_symlink() for p in (path, layout / "blobs", layout / "blobs/sha256")):
        raise ValueError("Redirected OCI layout")
    raw = path.read_bytes()
    index = decode(raw)
    # BuildKit exports either a wrapper index or the multi-arch index itself.
    if len(index["manifests"]) == 1:
        desc, = index["manifests"]
        if desc["mediaType"] != INDEX:
            raise ValueError("Missing multi-platform index")
        raw = blob(layout, desc).read_bytes()
        index = decode(raw)
    elif index.get("mediaType") is None:
        index["mediaType"] = INDEX
        raw = json.dumps(index, separators=(",", ":")).encode()
    if index["mediaType"] != INDEX or len(index["manifests"]) != 2:
        raise ValueError("Expected exactly two OCI platforms")
    code = hashlib.sha256(raw).hexdigest()
    # BuildKit exports existing content-addressed blobs as 0444. Never
    # truncate a digest path, including when normalizing a direct index.
    target = layout / "blobs/sha256" / code
    try:
        with target.open("xb") as out:
            out.write(raw)
    except FileExistsError:
        blob(layout, {"digest": "sha256:" + code, "size": len(raw)})
    ref = "sha256:" + code
    inventory = f"# index\t{ref}\n".encode()
    for arch in packages.ARCHES:
        entry, = [x for x in index["manifests"] if x["platform"]["os"] == "linux"
                  and x["platform"]["architecture"] == arch]
        manifest = decode(blob(layout, entry).read_bytes())
        config = decode(blob(layout, manifest["config"]).read_bytes())
        if (config["os"], config["architecture"]) != ("linux", arch):
            raise ValueError("Platform config mismatch")
        check_config(config)
        layer, = manifest["layers"]
        metadata(blob(layout, layer), dest / arch)
        inventory += packages.section(arch, entry["digest"], (dest / arch / "PACKAGES.tsv").read_bytes())
    (dest / packages.NAME).write_bytes(packages.validate(inventory, ref))
    # One unambiguous root descriptor for skopeo. Its digest is the one
    # recorded in the inventory, signed manifest and registry verification.
    wrapper = json.dumps({"schemaVersion": 2, "manifests": [
        {"mediaType": INDEX, "digest": ref, "size": len(raw)}]}).encode()
    if path.read_bytes() != wrapper:
        # A direct index may be a hard link to the verified digest blob.
        # Replace only the directory entry, never the shared file contents.
        tmp = tempfile.NamedTemporaryFile(dir=layout, delete=False)
        replacement = Path(tmp.name)
        try:
            with tmp:
                tmp.write(wrapper)
            replacement.replace(path)
        finally:
            replacement.unlink(missing_ok=True)
    return ref


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("layout", type=Path)
    parser.add_argument("metadata", type=Path)
    args = parser.parse_args()
    print(prepare(args.layout, args.metadata))
