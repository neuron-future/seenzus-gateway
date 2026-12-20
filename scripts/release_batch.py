"""Write-once signed recovery set in a separate draft of the private repository.

Only the signed, fixed file inventory is restored. No checkout, archive
extraction, credentials, user directories or public batch uploads.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import shutil
import subprocess
import sys
import tempfile

from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey

import check_compliance as policy
import distribution as dist
import engine_sources as sources
import ota_pages as pages
import ota_release as ota

require = policy.require
HEADER = "recovery-v1.json"
CAPACITY = 32 << 30
LIMIT = sources.LIMIT
PRIVATE = "neuron-future/seenzus-gateway"


def layout(tmp, out):
    return {"oci": tmp / "oci", "control": tmp / "control.tar", "sources": tmp / "sources",
            "proofs": tmp / "proofs", "release": out / "release", "bin": out / "bin" / "seenzus-gateway.exe"}


def destination(roots, name):
    top, _, suffix = name.partition("/")
    require(top in roots and re.fullmatch(r"[a-zA-Z0-9_./-]+", name) and
            name == PurePosixPath(name).as_posix() and ".." not in name.split("/") and
            (not suffix) == (top in ("bin", "control")), "Unsafe recovery path")
    path = roots[top] / suffix
    require(path.resolve() == path.absolute(), "Redirected recovery path")
    return path


def content(roots, tag, pin):
    release = roots["release"]
    policy.check_artifacts(release, tag[1:])
    require(roots["bin"].read_bytes() == (release / policy.binary("windows-amd64")).read_bytes(), "Trial differs")
    pages.public_files(release, tag, pin)
    proofs = dist.validate_local(release, tag, roots["proofs"], pin)
    require(set(p.name for p in roots["proofs"].iterdir()) == set(dist.PROOFS), "Unexpected proof")
    sources.verify_assets(roots["sources"], tag)
    require((roots["sources"] / sources.SUMS).read_bytes() == proofs[sources.SUMS], "Source mapping differs")
    image = json.loads((release / ota.MANIFEST).read_bytes())["engine_image"]
    index, = json.loads((roots["oci"] / "index.json").read_bytes())["manifests"]
    require(image.split("@")[1] == index["digest"] and
            sources.digest(roots["oci"] / "blobs/sha256" / index["digest"][7:]) == index["digest"][7:],
            "Engine OCI index differs")
    return image


def seal(roots, tag, commit, key, public_base):
    pin = ota.public_hex(key)
    image = content(roots, tag, pin.encode())
    files = {}
    for top, base in roots.items():
        paths = [base] if top in ("bin", "control") else sorted(base.rglob("*"))
        for path in paths:
            require(not path.is_symlink(), "Unexpected link")
            if path.is_dir():
                continue
            name = top if path == base else top + "/" + path.relative_to(base).as_posix()
            require(path.is_file() and destination(roots, name) == path, "Unexpected batch member")
            files[name] = [path.stat().st_size, sources.digest(path)]
    raw = json.dumps(dict(schema="gateway-recovery-v1", tag=tag, commit=commit, public_base=public_base, pin=pin, image=image, files=files),
                     sort_keys=True, separators=(",", ":")).encode("ascii")
    return json.dumps([raw.decode(), key.sign(raw).hex()], separators=(",", ":")).encode("ascii")


def parse(header, tag, commit, pin):
    require(len(header) <= 2 << 20, "Oversized batch header")
    raw, signature = json.loads(header)
    Ed25519PublicKey.from_public_bytes(bytes.fromhex(pin.decode())).verify(bytes.fromhex(signature), raw.encode())
    doc = json.loads(raw)
    require(re.fullmatch("[0-9a-f]{40}", doc["public_base"]) and doc["schema"] == "gateway-recovery-v1" and doc["tag"] == tag and
            re.fullmatch("[0-9a-f]{40}", commit) and doc["commit"] == commit and doc["pin"] == pin.decode(),
            "Batch belongs to a different commit, version or signer")
    require(all(type(size) is int and size > 0 and re.fullmatch("[a-f0-9]{64}", sha)
                for size, sha in doc["files"].values()), "Invalid batch inventory")
    require(sum(n for n, _ in doc["files"].values()) <= CAPACITY, "Batch exceeds private storage budget")
    return doc


def parts(doc):
    result = []
    for name, (size, _) in doc["files"].items():
        for offset in range(0, size, LIMIT):
            result.append((f"payload-{len(result):04d}", name, offset, min(size-offset, LIMIT)))
    require(0 < len(result) < 1000, "Too many private recovery assets")
    return result


class Draft:
    def __init__(self, api, tag, commit):
        repo = json.loads(api.gh("api", "repos/" + PRIVATE))
        require(repo["private"] is True and repo["full_name"] == PRIVATE, "Recovery requires the private source repository")
        self.api, self.tag, self.commit = api, "private-batch-" + tag, commit
        self.record = api.find(self.tag, optional=True)
        require(not self.record or self.record[1], "Recovery set must remain private and unpublished")

    def check(self):
        require(self.record and self.api.find(self.tag) == self.record, "Recovery draft changed")

    def create(self):
        require(self.record is None, "Cannot replace a recovery set")
        obj = json.loads(self.api.gh("api", "-X", "POST", pages.API, "-f", "tag_name=" + self.tag,
                                    "-f", "target_commitish=" + self.commit, "-F", "draft=true",
                                    "-f", "name=PRIVATE RECOVERY ONLY " + self.tag))
        self.record = (obj["id"], True)
        self.check()

    def inventory(self):
        self.check()
        files = {}
        for item in self.api.listing(f"{pages.API}/{self.record[0]}/assets"):
            require(item["name"] not in files and item["state"] == "uploaded" and type(item["id"]) is int
                    and item["id"] > 0, "Ambiguous or unfinished recovery asset")
            files[item["name"]] = (item["id"], item["size"])
        return files

    def put(self, path):
        self.check()
        self.api.gh("api", "-X", "POST", "-H", "Content-Type: application/octet-stream",
                    "--input", str(path), f"https://uploads.github.com/{pages.API}/{self.record[0]}/assets?name={path.name}")

    def read(self, aid, out):
        self.api.gh("api", "-H", "Accept: application/octet-stream", f"{pages.API}/assets/{aid}", output=out)


def save(store, header, roots, tag, commit, pin):
    doc = parse(header, tag, commit, pin)
    payload = parts(doc)
    store.create()
    with tempfile.TemporaryDirectory() as scratch:
        folder = Path(scratch)
        for asset, name, offset, length in payload:
            path = folder / asset
            with destination(roots, name).open("rb") as src, path.open("xb") as out:
                src.seek(offset)
                copy_n(src, out, length)
            store.put(path)
            path.unlink()
        # Completion marker last. Incomplete storage never permits public I/O.
        (folder / HEADER).write_bytes(header)
        store.put(folder / HEADER)
        restore(store, roots, tag, commit, pin, compare=header)


def copy_n(src, out, left):
    while left:
        chunk = src.read(min(left, 1 << 20))
        require(chunk, "Short recovery file")
        out.write(chunk)
        left -= len(chunk)


def trust(tag, commit, current, history):
    """Only protected approvals can select an old key. Never read it from a draft."""
    def unique(pairs):
        result = dict(pairs)
        require(len(result) == len(pairs), "Ambiguous historical approval")
        return result

    pin = ota.parse_pin(current)
    approvals = json.loads(history or "{}", object_pairs_hook=unique)
    require(isinstance(approvals, dict), "Invalid approval map")
    for version, row in approvals.items():
        require(re.fullmatch(r"v(?:0|[1-9][0-9]*)(?:\.(?:0|[1-9][0-9]*)){2}", version) and
                isinstance(row, dict) and set(row) == {"commit", "public_key", "header_sha256"} and
                re.fullmatch("[0-9a-f]{40}", row["commit"]) and
                re.fullmatch("[0-9a-f]{64}", row["header_sha256"]), "Invalid historical approval")
        ota.parse_pin(row["public_key"])
    if tag not in approvals:
        return pin, None
    approval = approvals[tag]
    require(approval["commit"] == commit, "Wrong historical revision")
    return ota.parse_pin(approval["public_key"]), approval["header_sha256"]


def restore(store, roots, tag, commit, pin, compare=None, *, approved_header=None):
    assets = store.inventory()
    require(HEADER in assets and assets[HEADER][1] <= 2 << 20, "Missing sealed original batch")
    with tempfile.TemporaryFile() as stream:
        store.read(assets[HEADER][0], stream)
        stream.seek(0)
        header = stream.read()
    require(compare is None or header == compare, "Different batch header")
    require(not approved_header or hashlib.sha256(header).hexdigest() == approved_header,
            "Different historical header")
    doc = parse(header, tag, commit, pin)
    payload = parts(doc)
    require(set(assets) == {HEADER, *(part[0] for part in payload)}, "Incomplete private recovery set")
    if compare is None:
        require(all(not p.exists() for p in roots.values()), "Require fresh restore paths")
        required = sum(size for size, _ in doc["files"].values()) + LIMIT
        require(shutil.disk_usage(roots["oci"].parent).free > required, "Insufficient recovery disk space")
    digests = {}
    for asset, name, offset, length in payload:
        path = destination(roots, name)
        aid, size = assets[asset]
        require(size == length, "Recovery part has wrong length")
        with tempfile.TemporaryFile() as stream:
            store.read(aid, stream)
            require(stream.tell() == size, "Short recovery download")
            stream.seek(0)
            h = digests.setdefault(name, hashlib.sha256())
            while chunk := stream.read(1 << 20):
                h.update(chunk)
            if compare is None:
                path.parent.mkdir(parents=True, exist_ok=True)
                stream.seek(0)
                with path.open("ab" if offset else "xb") as out:
                    require(out.tell() == offset, "Wrong part sequence")
                    copy_n(stream, out, size)
    for name, h in digests.items():
        require(h.hexdigest() == doc["files"][name][1] == sources.digest(destination(roots, name)),
                "Recovered bytes differ from the signed original")
    require(assets == store.inventory() and content(roots, tag, pin) == doc["image"], "Batch changed")
    return doc["image"], doc["public_base"]


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("mode", choices=("trust", "seal", "store", "restore", "compare"))
    args = parser.parse_args()
    tag, tmp = os.environ["GITHUB_REF_NAME"], Path(os.environ["RUNNER_TEMP"])
    commit = subprocess.check_output(["git", "rev-parse", "HEAD"]).decode().strip()
    require(commit == os.environ["GITHUB_SHA"] and tag == "v" + policy.version(), "Wrong source revision")
    if args.mode == "trust":
        current = os.environ["SEENZUS_GATEWAY_OTA_APPROVED_PUBLIC_KEY_HEX"]
        pin, digest = trust(tag, commit, current, os.environ.get("HISTORICAL_KEYS"))
        historical = "true" if digest else "false"
        with open(os.environ["GITHUB_ENV"], "a") as env:
            print("CHANNEL_PIN=" + current, file=env)
            print("OTA_PUBLIC_KEY_HEX=" + pin.decode(), file=env)
            print("ORIGINAL_HEADER_SHA=" + (digest or ""), file=env)
            print("HISTORICAL=" + historical, file=env)
        with open(os.environ["GITHUB_OUTPUT"], "a") as output:
            print("historical=" + historical, file=output)
        return
    pin = ota.expected_pin()
    historical = os.environ["HISTORICAL"] == "true"
    approved_header = os.environ["ORIGINAL_HEADER_SHA"]
    require(os.environ["HISTORICAL"] in ("true", "false") and historical == bool(approved_header) and
            (not historical or args.mode in ("restore", "compare")), "Historical batches are restore-only")
    roots = layout(tmp, policy.OUTPUT)
    marker = tmp / HEADER
    if args.mode == "seal":
        key = ota.signer(sys.stdin.buffer)
        require(ota.public_hex(key).encode() == pin, "Unapproved batch signer")
        with marker.open("xb") as out:
            out.write(seal(roots, tag, commit, key, os.environ["PUBLIC_COMMIT"]))
        with open(os.environ["GITHUB_ENV"], "a") as env:
            print("SOURCE_BASE=" + os.environ["PUBLIC_COMMIT"], file=env)
        return
    store = Draft(pages.Releases(os.environ.pop("GH_TOKEN")), tag, commit)
    if args.mode == "store":
        save(store, marker.read_bytes(), roots, tag, commit, pin)
    elif args.mode == "restore":
        if not store.record:
            require(not historical, "Missing approved historical batch")
            require(not store.api.find(tag, optional=True), "Private release exists without sealed batch")
        else:
            image, base = restore(store, roots, tag, commit, pin, approved_header=approved_header)
            with open(os.environ["GITHUB_ENV"], "a") as env:
                print("ENGINE_REF=" + image, file=env)
                print("SOURCE_BASE=" + base, file=env)
        with open(os.environ["GITHUB_OUTPUT"], "a") as output:
            print("restored=" + ("true" if store.record else "false"), file=output)
    else:
        # Private readback must match the original even on post-Pages recovery.
        public = tmp / "verified"
        for name in dist.PROOFS:
            require((roots["proofs"] / name).read_bytes() == (public / name).read_bytes(), "Batch proofs differ")
        for name in dist.archives(tag):
            require((roots["release"] / name).read_bytes() == (public / "installers" / name).read_bytes(),
                    "Batch ZIP differs")


if __name__ == "__main__":
    main()
