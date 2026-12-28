"""Detached image proof. No private key handling or production board entries."""
from dataclasses import asdict, dataclass
from hashlib import sha256
import json
import re
import tarfile

if __package__ == "scripts.appliance":
    from .. import engine_packages
else:
    import engine_packages

from .gpt import Layout, parse, require
from . import media

OTA_PIN = "72a543d5ac7ee8b880074f3a5edefbd7818804c168b609f3ef956f51be0bec7d"
TRIAL_MARKER = b"SEENZUS_GATEWAY_XIAOMI_HOME_TRIAL"
DOMAIN = b"seenzus-image-v1\0"
CHUNK = 1024 * 1024
PRODUCTION = ()


def digest(data):
    return sha256(data).hexdigest()


def canonical(data):
    return json.dumps(data, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()


def hashes(file, start, length):
    file.seek(start)
    total = sha256()
    chunks = []
    while length:
        block = file.read(min(length, CHUNK))
        require(len(block) == min(length, CHUNK), "short input")
        total.update(block)
        chunks.append(digest(block))
        length -= len(block)
    return total.hexdigest(), tuple(chunks)


@dataclass(frozen=True)
class Board:
    compatible: tuple[str, ...]
    pcb: str
    ddr: str
    emmc: str
    controller: str
    arch: str
    sector: int
    boot_evidence: str  # approved inventory incl. offsets, loader, power and tool


@dataclass(frozen=True)
class PantherApproval:
    board: Board
    medium: media.Medium
    independent_boot: str
    maskrom_restore: str


# Reviewed evidence digests for this exact revision and medium only. Never
# populated from a candidate, a test allowlist or operator-supplied switches.
PANTHER_APPROVALS: tuple[PantherApproval, ...] = ()


def lock(observed, approved=PRODUCTION):
    require(observed in approved and observed.compatible and
            all(asdict(observed).values()) and observed.arch in ("arm64", "amd64")
            and observed.sector in (512, 4096) and
            re.fullmatch("[a-f0-9]{64}", observed.boot_evidence), "board not approved")
    target = media.for_board(observed)
    if target:
        require(observed in PRODUCTION, "Panther board not approved")
        matches = [entry for entry in PANTHER_APPROVALS
                   if entry.board == observed and entry.medium == target]
        require(len(matches) == 1, "missing or ambiguous Panther qualification")
        proof, = matches
        evidence = {proof.independent_boot, proof.maskrom_restore, observed.boot_evidence}
        require(len(evidence) == 3 and all(re.fullmatch("[a-f0-9]{64}", value)
                and value != "0"*64 for value in evidence), "missing Panther evidence")
    return observed


def unique(pairs):
    require(len({k.casefold() for k, _ in pairs}) == len(pairs), "duplicate key")
    return dict(pairs)


@dataclass(frozen=True)
class Engine:
    image_id: str
    layers: tuple[str, ...]
    archive: str
    packages: str
    platform_manifest: str
    release: str = ""

    @property
    def runtime_id(self):
        # Docker's containerd store reports the target index, not the config blob.
        return self.release.split("@")[1] if self.release else self.image_id


def inspect_engine(archive, packages, platform_manifest, arch, release=""):
    if release:
        from .oci import inspect_release
        return inspect_release(archive, packages, platform_manifest, arch, release)
    size = archive.seek(0, 2)
    checksum, _ = hashes(archive, 0, size)
    archive.seek(0)
    with tarfile.open(fileobj=archive, mode="r:gz") as tar:
        members = tar.getmembers()
        names = {m.name for m in members}
        require(len(names) == len(members) and all(m.isfile() for m in members),
                "invalid archive members")

        def metadata(name):
            require(name in names and tar.getmember(name).size <= 4194304, "metadata")
            return tar.extractfile(name).read()

        record, = json.loads(metadata("manifest.json"), object_pairs_hook=unique)
        require(set(record) == {"Config", "Layers", "RepoTags"}, "archive manifest")
        config = metadata(record["Config"])
        code = digest(config)
        require(record["Config"] == code + ".json" and
                record["RepoTags"] == ["seenzus-gateway-panther-stage:" + code], "tag")
        image = json.loads(config, object_pairs_hook=unique)
        require((image["os"], image["architecture"]) == ("linux", arch), "platform")
        layers = tuple(image["rootfs"]["diff_ids"])
        require(layers and all(re.fullmatch("sha256:[0-9a-f]{64}", v) for v in layers),
                "DiffIDs")
        paths = [v[7:] + "/layer.tar" for v in layers]
        require(record["Layers"] == paths and names == {"manifest.json", code+".json", *paths},
                "unexpected layer")
        for name, expected in zip(paths, layers):
            with tar.extractfile(name) as layer:
                require(hashes(layer, 0, tar.getmember(name).size)[0] == expected[7:], "layer")
    manifest = json.loads(platform_manifest, object_pairs_hook=unique)
    _, _, rows = packages.partition(b"\n")
    require(packages == engine_packages.section(arch, "sha256:" + code, rows),
            "package inventory")
    for layer in manifest["layers"]:
        engine_packages.digest(layer["digest"])
    require(packages and manifest["schemaVersion"] == 2 and
            manifest["config"]["digest"] == "sha256:" + code and
            len(manifest["layers"]) == len(layers), "platform manifest")
    return Engine("sha256:" + code, layers, checksum, digest(packages), digest(platform_manifest))


@dataclass(frozen=True)
class Seed:
    version: str
    binary: bytes
    ota_key: bytes
    base_proof: str
    release_proof: str
    engine: Engine
    root_partuuid: bytes  # GUID in GPT on-disk byte order, from the boot configuration


def assemble(board, raw, seed):
    """Canonical signing request. Assembly of the OS itself belongs to the builder."""
    # Trial staging is not a production signing channel. Binary authentication
    # by release_check remains mandatory even when this sanity check passes.
    require(TRIAL_MARKER not in seed.binary, "internal trial binary")
    if media.for_board(board):
        lock(board)
    n = raw.seek(0, 2)
    layout = parse(raw, board.sector, n // board.sector)
    require(layout.partitions()[-1][2] == seed.root_partuuid, "root is not last")
    total, chunks = hashes(raw, 0, n)
    require(seed.binary and seed.version and all(re.fullmatch("[a-f0-9]{64}", p)
            for p in (seed.base_proof, seed.release_proof)), "release inputs")
    return DOMAIN + canonical(dict(board=asdict(board), version=seed.version,
        binary=digest(seed.binary), ota=digest(seed.ota_key), base=seed.base_proof,
        release=seed.release_proof, engine=asdict(seed.engine), raw=total, chunks=chunks,
        bytes=n, writes=[[0, n]], geometry="gpt-v1", root=seed.root_partuuid.hex()))


@dataclass(frozen=True)
class Verified:
    board: Board
    layout: Layout
    raw_hash: str
    proof: str
    engine: Engine
    binary: str


def verify(board, raw, seed, signature, image_key, release_check, *,
           archive, packages, platform_manifest, approved=PRODUCTION, fixture=False):
    """image_key and release_check are independent trusted policy inputs.

    release_check must authenticate base, distribution, OTA binary and the
    engine mapping. It must not take a trust root from the image.
    """
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey
    lock(board, approved)
    require(digest(seed.ota_key) == OTA_PIN, "OTA pin")
    if seed.engine.release:
        # Same linker-string sanity check as the package builder. The signed
        # release_check remains mandatory and authenticates the whole binary.
        require(seed.engine.release.encode("ascii") + b"\0" in seed.binary and
                seed.ota_key.hex().encode("ascii") + b"\0" in seed.binary, "binary pins")
    else:
        require(fixture is True and board not in PRODUCTION, "release OCI archive required")
    message = assemble(board, raw, seed)
    Ed25519PublicKey.from_public_bytes(image_key).verify(signature, message)
    require(inspect_engine(archive, packages, platform_manifest, board.arch,
                           seed.engine.release) == seed.engine,
            "engine proof")
    require(release_check(board, seed) is True, "release proofs")
    data = json.loads(message[len(DOMAIN):])
    layout = parse(raw, board.sector, data["bytes"] // board.sector)
    return Verified(board, layout, data["raw"], digest(message + signature), seed.engine,
                    data["binary"])
