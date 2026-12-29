"""Bind installer ZIPs and corresponding source to the approved OTA signing identity."""
import json
import re
import shutil

import check_compliance as policy
import engine_packages
import engine_sources
import platform_runtimes
import ota_release as ota

SUMS = "SHA256SUMS.txt"
ZIP_SUMS = "installer-SHA256SUMS.txt"
SIGNATURE = "distribution-v1.sig"
PROOFS = (ZIP_SUMS, engine_sources.SUMS, SIGNATURE)


def archives(tag, native=False):
    engine_sources.archive_name(tag)
    if native:
        return sorted(platform_runtimes.archive(tag[1:], target) for target in policy.TARGETS)
    return sorted(f"seenzus-gateway-{tag[1:]}-{target}.zip" for target in policy.TARGETS)


def checksum(folder, tag, native=False):
    lines = []
    for name in archives(tag, native):
        path = folder / name
        policy.require(path.is_file() and not path.is_symlink(), "Missing or redirected installer")
        lines.append(f"{engine_sources.digest(path)}  {name}\n")
    return "".join(lines).encode("ascii")


def export(folder, tag, dest, *, native=False):
    # Copy only after the complete release has passed the artifact gate.
    sums = checksum(folder, tag, native)
    dest.mkdir()
    for name in archives(tag, native):
        shutil.copyfile(folder / name, dest / name)
    policy.require(checksum(dest, tag, native) == sums, "Installer copy differs")
    (dest / SUMS).write_bytes(sums)


def source_files(tag, sums):
    archive = engine_sources.archive_name(tag)
    rows = [line.split("  ") for line in sums.decode("ascii").splitlines()]
    names = [name for code, name in rows]
    policy.require(len(rows) >= 2 and names[0] == engine_packages.NAME and
                   (names[1:] == [archive] or names[1:] == [
                       engine_sources.part_name(archive, i) for i in range(len(rows)-1)]) and
                   all(re.fullmatch("[a-f0-9]{64}", code) for code, _ in rows) and
                   sums == "".join(f"{code}  {name}\n" for code, name in rows).encode(),
                   "Invalid source asset list")
    return {name: code for code, name in rows} | {engine_sources.SUMS: policy.sha(sums)}


def message(tag, manifest, inventory, proofs):
    doc = json.loads(manifest)
    policy.require(doc["channel"] == "stable" and "v" + doc["version"] == tag and
                   set(doc["targets"]) == set(policy.TARGETS), "Wrong distribution version")
    engine_packages.validate(inventory, doc["engine_image"])
    source = source_files(tag, proofs[engine_sources.SUMS])
    policy.require(source[engine_packages.NAME] == policy.sha(inventory), "Wrong source inventory")
    return (json.dumps({"schema": "seenzus-gateway/distribution/v1", "tag": tag,
                        "engine": doc["engine_image"], "manifest": policy.sha(manifest),
                        "sources": source[engine_sources.SUMS], "installers": policy.sha(proofs[ZIP_SUMS])},
                       sort_keys=True, separators=(",", ":")) + "\n").encode("ascii")


def sign(folder, tag, sources, dest, key):
    engine_sources.verify_assets(sources, tag)
    proofs = {ZIP_SUMS: checksum(folder, tag),
              engine_sources.SUMS: (sources / engine_sources.SUMS).read_bytes()}
    data = message(tag, (folder / ota.MANIFEST).read_bytes(), (folder / engine_packages.NAME).read_bytes(), proofs)
    proofs[SIGNATURE] = key.sign(data)
    dest.mkdir()
    for name, raw in proofs.items():
        (dest / name).write_bytes(raw)


def verify(tag, manifest, inventory, proofs, pin):
    from cryptography.exceptions import InvalidSignature
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey
    try:
        key = Ed25519PublicKey.from_public_bytes(bytes.fromhex(pin.decode()))
        key.verify(proofs[SIGNATURE], message(tag, manifest, inventory, proofs))
    except InvalidSignature:
        raise ValueError("Invalid distribution signature") from None


def validate_local(folder, tag, proof_dir, pin):
    proofs = {name: (proof_dir / name).read_bytes() for name in PROOFS}
    verify(tag, (folder / ota.MANIFEST).read_bytes(), (folder / engine_packages.NAME).read_bytes(), proofs, pin)
    policy.require(proofs[ZIP_SUMS] == checksum(folder, tag), "Installer digest differs")
    return proofs
