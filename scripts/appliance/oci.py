"""Digest-preserving offline transport for the signed dual-platform release."""
import gzip
import hashlib
import json
import tarfile

from .engine_identity import check_config, checked_members
from .gpt import require
from .payload import Engine, digest, engine_packages, hashes, unique

REPO = "ghcr.io/neuron-future/seenzus-gateway-engine"
OCI = "application/vnd.oci.image."


class LayerReader:
    """Hash uncompressed bytes during the tar scan, including trailing padding."""
    def __init__(self, data):
        self.data = data
        self.digest = hashlib.sha256()

    def read(self, size):
        block = self.data.read(size)
        self.digest.update(block)
        return block


def stage_name(pin):
    repo, sep, code = pin.partition("@")
    require(repo == REPO and sep and engine_packages.digest(code), "release reference")
    return repo + ":offline-" + code[7:]


def wrapper(pin, size):
    """Wrap existing blobs without rewriting the signed index or platform manifests."""
    tag = stage_name(pin)
    return {"schemaVersion": 2, "manifests": [{
        "mediaType": OCI + "index.v1+json", "digest": pin.split("@")[1], "size": size,
        "annotations": {"io.containerd.image.name": tag,
                        "org.opencontainers.image.ref.name": tag.split(":")[1]}}]}


def inspect_release(archive, packages, platform_manifest, arch, pin):
    """Accept only a complete uncompressed OCI tar. Reject alternate load roots."""
    stage_name(pin)
    engine_packages.validate(packages, pin)
    size = archive.seek(0, 2)
    checksum, _ = hashes(archive, 0, size)
    archive.seek(0)
    with tarfile.open(fileobj=archive, mode="r:") as tar:
        members = tar.getmembers()
        names = {m.name for m in members}
        require(len(names) == len(members) and all(m.isfile() for m in members),
                "archive members")
        expected = {"index.json", "oci-layout"}

        def metadata(name):
            require(name in names and tar.getmember(name).size <= 4 << 20, "OCI metadata")
            return tar.extractfile(name).read()

        def blob(desc, media):
            code = engine_packages.digest(desc["digest"])
            name = "blobs/sha256/" + code[7:]
            require(desc["mediaType"] == OCI + media and name in names and
                    tar.getmember(name).size == desc["size"] and
                    not {"urls", "data"}.intersection(desc), "OCI descriptor")
            expected.add(name)
            with tar.extractfile(name) as f:
                require(hashlib.file_digest(f, "sha256").hexdigest() == code[7:], "OCI digest")
            return name

        def decode(data):
            return json.loads(data, object_pairs_hook=unique)

        require(decode(metadata("oci-layout")) == {"imageLayoutVersion": "1.0.0"}, "OCI layout")
        outer = decode(metadata("index.json"))
        root, = outer["manifests"]
        require(outer == wrapper(pin, root["size"]), "OCI root")
        index = decode(metadata(blob(root, "index.v1+json")))
        require(index["schemaVersion"] == 2 and index["mediaType"] == OCI+"index.v1+json"
                and len(index["manifests"]) == 2, "release index")
        selected = None
        for platform in engine_packages.ARCHES:
            desc, = [d for d in index["manifests"] if d["platform"]["os"] == "linux"
                     and d["platform"]["architecture"] == platform]
            header = f"# linux/{platform}\t{desc['digest']}\n".encode()
            require(header in packages, "platform inventory")
            raw = metadata(blob(desc, "manifest.v1+json"))
            manifest = decode(raw)
            require(manifest["schemaVersion"] == 2, "manifest version")
            config = decode(metadata(blob(manifest["config"], "config.v1+json")))
            require((config["os"], config["architecture"]) == ("linux", platform)
                    and config["rootfs"]["type"] == "layers", "platform config")
            check_config(config)
            layers = tuple(config["rootfs"]["diff_ids"])
            require(len(layers) == len(manifest["layers"]) == 1, "layer count")
            path = blob(manifest["layers"][0], "layer.v1.tar+gzip")
            with tar.extractfile(path) as f, gzip.GzipFile(fileobj=f) as data:
                reader = LayerReader(data)
                with tarfile.open(fileobj=reader, mode="r|", bufsize=256 * 1024) as archive_layer:
                    for _ in checked_members(archive_layer):
                        pass
                while reader.read(256 * 1024):
                    pass
                require("sha256:" + reader.digest.hexdigest() == layers[0], "DiffID")
            if platform == arch:
                require(raw == platform_manifest, "selected manifest")
                selected = Engine(manifest["config"]["digest"], layers, checksum,
                                  digest(packages), digest(raw), pin)
        require(selected is not None and names == expected, "unexpected content")
        return selected
