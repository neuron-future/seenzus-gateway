"""Stage Pages, verify pinned public tags and recover private releases."""
import argparse
from contextlib import redirect_stdout
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile

import check_compliance as policy
import ota_release as ota
import engine_packages
import distribution

BASE = "https://neuron-future.github.io/seenzus-gateway-releases/ota"
CHANNEL = "stable"


def public_files(folder, tag, pin):
    release = json.loads((folder / "manifest.json").read_bytes())
    policy.require(tag == "v" + release["version"] and set(release["targets"]) == set(policy.TARGETS),
                   "Unexpected Pages release")
    policy.require(ota.verify(folder, release) == pin, "Signing key differs from the client pin")
    raw = (folder / ota.MANIFEST).read_bytes()
    policy.require(raw == ota.encode(release, BASE, CHANNEL), "Wrong Pages origin or channel")
    directory = f"ota/{CHANNEL}"
    files = {".nojekyll": b""}
    extras = {name: (policy.ROOT / name).read_bytes() for name in policy.LEGAL}
    inventory = folder / engine_packages.NAME
    policy.require(inventory.is_file() and not inventory.is_symlink() and inventory.stat().st_size <= 9 << 20,
                   "Missing, oversized or redirected package inventory")
    extras[engine_packages.NAME] = engine_packages.validate(inventory.read_bytes(), release["engine_image"])
    for name, data in extras.items():
        files[f"{directory}/{name}"] = files[f"{directory}/{tag}/{name}"] = data
    for name in ota.OUTPUTS:
        files[f"{directory}/{name}"] = (folder / name).read_bytes()
    for target, entry in json.loads(raw)["targets"].items():
        name = policy.binary(target)
        path = f"{directory}/{tag}/{entry['sha256']}/{name}"
        policy.require(entry["url"] == f"{BASE}/{path.removeprefix('ota/')}", "Unexpected public URL")
        binary = folder / name
        policy.require(binary.is_file() and not binary.is_symlink(), "Missing native binary")
        data = binary.read_bytes()
        policy.require(len(data) == entry["size"] and policy.sha(data) == entry["sha256"],
                       "Published bytes do not match signed metadata")
        policy.check_embedded(data)
        ota.check_pin(data, pin)
        files[path] = data
    return files


def check_channel(repo, expected, rotation=None):
    """Check the committed channel, never a checkout or untrusted symlink."""
    key = f"ota/{CHANNEL}/{ota.PUBLIC}"
    manifest = f"ota/{CHANNEL}/{ota.MANIFEST}"
    signature = f"ota/{CHANNEL}/{ota.SIGNATURE}"

    def existing(path, limit):
        entry = git_bytes(repo, "ls-tree", "-z", "HEAD", "--", path)
        if not entry:
            return None
        policy.require(entry.startswith(b"100644 blob ") and entry.endswith(b"\t" + path.encode() + b"\0"),
                       "Invalid channel metadata path")
        ref = "HEAD:" + path
        policy.require(int(git_bytes(repo, "cat-file", "-s", ref)) <= limit, "Oversized channel metadata")
        return git_bytes(repo, "cat-file", "blob", ref)

    previous = existing(key, 65)
    raw = existing(manifest, 65536)
    proof = existing(signature, 64)
    if previous is None and raw is None and proof is None:
        policy.require(not git_bytes(repo, "ls-tree", "HEAD", "--", f"ota/{CHANNEL}"),
                       "Existing channel is missing its trust root")
        return
    policy.require(previous and raw and proof and previous.endswith(b"\n"), "Incomplete channel metadata")
    old = ota.parse_pin(previous[:-1].decode("ascii"))
    policy.require(old == expected or rotation == expected, "Channel key rotation requires the exact approved target")
    from cryptography.exceptions import InvalidSignature
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey
    try:
        Ed25519PublicKey.from_public_bytes(bytes.fromhex(old.decode())).verify(proof, raw)
    except InvalidSignature:
        raise ValueError("Invalid existing channel signature") from None
    policy.require(json.loads(raw)["channel"] == CHANNEL, "Unexpected existing channel")
    return json.loads(raw).get("version")


def stage(repo, files, expected, rotation=None, *, new_release=False):
    # Never check out remote paths, follow their links, or apply clean filters.
    def git(*args, data=None):
        return subprocess.check_output(["git", "-C", str(repo), *args], input=data)

    policy.require(files[f"ota/{CHANNEL}/{ota.PUBLIC}"] == expected + b"\n", "Unapproved channel key")
    check_channel(repo, expected, rotation)
    git("read-tree", "HEAD")
    manifest = f"ota/{CHANNEL}/{ota.MANIFEST}"
    if git("ls-tree", "HEAD", "--", manifest):
        old = git("show", "HEAD:" + manifest)
        previous = tuple(map(int, json.loads(old)["version"].split(".")))
        current = tuple(map(int, json.loads(files[manifest])["version"].split(".")))
        policy.require(current > previous or (not new_release and old == files[manifest]),
                       "Refusing to downgrade or replace an existing version")
    for path, data in files.items():
        blob = git("hash-object", "-w", "--stdin", data=data).strip().decode("ascii")
        git("update-index", "--add", "--cacheinfo", f"100644,{blob},{path}")


def git_bytes(repo, *args):
    return subprocess.check_output(["git", "-C", str(repo), *args])


def verify_tag(repo, tag, pin, proofs=None, *, historical=False):
    """Read only regular blobs from the tag. Never materialize a remote checkout."""
    ref = f"refs/tags/{tag}^{{commit}}"
    directory = f"ota/{CHANNEL}"

    def blob(name, limit):
        path = f"{directory}/{name}"
        entry = git_bytes(repo, "ls-tree", "-z", ref, "--", path)
        policy.require(entry.startswith(b"100644 blob ") and entry.endswith(b"\t" + path.encode() + b"\0"),
                       "Missing or redirected public artifact")
        oid = entry.split(b"\t")[0].split()[-1].decode("ascii")
        policy.require(int(git_bytes(repo, "cat-file", "-s", oid)) <= limit, "Oversized public artifact")
        return git_bytes(repo, "cat-file", "blob", oid)

    files = {name: blob(name, 65536) for name in ota.OUTPUTS}
    policy.require(files[ota.PUBLIC] == pin + b"\n", "Unexpected public tag key")
    from cryptography.exceptions import InvalidSignature
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey
    try:
        Ed25519PublicKey.from_public_bytes(bytes.fromhex(pin.decode())).verify(
            files[ota.SIGNATURE], files[ota.MANIFEST])
    except InvalidSignature:
        raise ValueError("Invalid public tag signature") from None

    doc = json.loads(files[ota.MANIFEST])
    policy.require("v" + doc["version"] == tag and set(doc["targets"]) == set(policy.TARGETS),
                   "Public version or targets differ")
    # Rebuild the canonical document from trusted paths, never follow a signed URL.
    release = {"version": doc["version"], "engine_image": doc["engine_image"], "targets": {}}
    if "engine_version" in doc:
        release["engine_version"] = doc["engine_version"]
    for target, record in doc["targets"].items():
        release["targets"][target] = {"binary": policy.binary(target), "bytes": record["size"],
                                      "sha256": record["sha256"]}
    policy.require(ota.encode(release, BASE, CHANNEL) == files[ota.MANIFEST], "Unexpected public manifest")
    for name in (*policy.LEGAL, engine_packages.NAME):
        data = blob(name, 9 << 20)
        policy.require(data == blob(f"{tag}/{name}", 9 << 20), "Public distribution files differ")
        if name == engine_packages.NAME:
            files[name] = engine_packages.validate(data, release["engine_image"])
        else:
            policy.require(historical or data == (policy.ROOT / name).read_bytes(), "Unexpected public notices")
    for target, record in release["targets"].items():
        name = record["binary"]
        data = blob(f"{tag}/{record['sha256']}/{name}", record["bytes"])
        policy.require(len(data) == record["bytes"] and policy.sha(data) == record["sha256"],
                       "Public binary mismatch")
        if historical:
            for notice in policy.LEGAL:
                text = blob(notice, 9 << 20)
                policy.require(text and text in data, "Historical embedded notice mismatch")
        else:
            policy.check_embedded(data)
        ota.check_pin(data, pin)
        files[name] = data
    if proofs is not None:
        proofs.update({name: blob(f"{tag}/{name}", 128 << 10) for name in distribution.PROOFS})
        distribution.verify(tag, files[ota.MANIFEST], files[engine_packages.NAME], proofs, pin)
    return files


def previous_release(repo):
    root = f"ota/{CHANNEL}/"
    if not git_bytes(repo, "ls-tree", "HEAD", "--", root + ota.MANIFEST):
        return None
    raw = git_bytes(repo, "show", "HEAD:" + root + ota.MANIFEST)
    pin = ota.parse_pin(git_bytes(repo, "show", "HEAD:" + root + ota.PUBLIC).decode().strip())
    tag = "v" + json.loads(raw)["version"]
    policy.require(configured_version(tag), "Invalid previous version")
    ref = "refs/tags/" + tag
    git_bytes(repo, "fetch", "--depth=1", "--no-tags", "origin", ref + ":" + ref)
    proofs = {}
    public = verify_tag(repo, tag, pin, proofs, historical=True)
    policy.require(public[ota.MANIFEST] == raw, "Previous stable manifest differs from tag")
    sums = proofs[distribution.ZIP_SUMS]
    rows = [line.split("  ") for line in sums.decode().splitlines()]
    policy.require([name for code, name in rows] == distribution.archives(tag), "Wrong previous ZIP list")
    assets = {name: code for code, name in rows}
    assets[distribution.SUMS] = policy.sha(sums)
    return dict(tag=tag, oid=git_bytes(repo, "rev-parse", ref).decode().strip(), assets=assets)


def configured_version(tag):
    import re
    return re.fullmatch(r"v(0|[1-9]\d*)(\.(0|[1-9]\d*)){2}", tag, re.ASCII)


def asset_names(tag):
    return {engine_packages.NAME, "manifest.json", "SHA256SUMS.txt", *ota.OUTPUTS,
            *(policy.binary(t) for t in policy.TARGETS),
            *(f"seenzus-gateway-{tag[1:]}-{t}.zip" for t in policy.TARGETS)}


def verify_private(folder, tag, public):
    names = asset_names(tag)
    policy.require({p.name for p in folder.iterdir()} == names and
                   all(not p.is_symlink() and p.is_file() for p in folder.iterdir()),
                   "Unexpected private asset set")
    for name, data in public.items():
        policy.require((folder / name).read_bytes() == data, "Private asset differs from public tag: " + name)
    # check_compliance expects the Windows trial copy beside the release folder.
    # This is a new temporary download, never the installed or built release.
    trial = folder.parent / "bin"
    trial.mkdir()
    (trial / "seenzus-gateway.exe").write_bytes(public[policy.binary("windows-amd64")])
    with redirect_stdout(sys.stderr):
        policy.check(folder)  # exact SHA256SUMS, all archives and their contents


API = "repos/neuron-future/seenzus-gateway/releases"


class Releases:
    def __init__(self, token):
        self.token = token

    def gh(self, *args, output=subprocess.PIPE):
        env = dict(os.environ, GH_TOKEN=self.token, GH_REPO="neuron-future/seenzus-gateway")
        for key in ("GIT_SSH_COMMAND", "SEENZUS_GATEWAY_SSH_DIR"):
            env.pop(key, None)
        return subprocess.run(["gh", *args], env=env, check=True, stdout=output).stdout

    def listing(self, path):
        pages = json.loads(self.gh("api", "--paginate", "--slurp", path))
        policy.require(isinstance(pages, list) and pages and all(isinstance(p, list) for p in pages),
                       "Invalid GitHub pagination")
        return [item for page in pages for item in page]

    def find(self, tag, *, optional=False):
        matches = [r for r in self.listing(API) if r["tag_name"] == tag]
        if not matches and optional:
            return None
        policy.require(len(matches) == 1, "Expected exactly one private release for this tag")
        r = matches[0]
        policy.require(type(r["id"]) is int and r["id"] > 0 and type(r["draft"]) is bool,
                       "Invalid release identity")
        return r["id"], r["draft"]

    def assets(self, tag, rid):
        items = self.listing(f"{API}/{rid}/assets")
        names = asset_names(tag)
        policy.require(len(items) == len(names) and {a["name"] for a in items} == names and
                       all(a["state"] == "uploaded" and type(a["id"]) is int and a["id"] > 0 for a in items),
                       "Missing, duplicate, extra or incomplete private assets")
        return {a["name"]: (a["id"], a["size"]) for a in items}

    def verify(self, tag, record, public, local=None, *, export=None, proofs=None):
        rid, _ = record
        assets = self.assets(tag, rid)
        with tempfile.TemporaryDirectory(prefix="seenzus-gateway-download-") as tmp:
            folder = Path(tmp) / "release"
            folder.mkdir()
            for name, (aid, size) in assets.items():
                path = folder / name
                with path.open("xb") as out:
                    self.gh("api", "-H", "Accept: application/octet-stream", f"{API}/assets/{aid}", output=out)
                policy.require(path.stat().st_size == size, "Incomplete asset download")
                if local is not None:
                    policy.require(path.read_bytes() == (local / name).read_bytes(), "Draft upload mismatch")
            verify_private(folder, tag, public)
            if export is not None:
                policy.require(distribution.checksum(folder, tag) == proofs[distribution.ZIP_SUMS],
                               "Verified private ZIPs differ from signed distribution")
                export.parent.mkdir(exist_ok=True)
                distribution.export(folder, tag, export)
        policy.require(self.assets(tag, rid) == assets and self.find(tag) == record,
                       "Private release changed during verification")


def prepare(api, repo, tag, folder, pin):
    proofs = {}
    public = verify_tag(repo, tag, pin, proofs)
    base = git_bytes(repo, "rev-parse", "refs/remotes/origin/main").strip()

    def unpublished():
        refs = git_bytes(repo, "ls-remote", "--refs", "origin", "refs/heads/main", "refs/tags/" + tag)
        policy.require(refs == base + b"\trefs/heads/main\n", "Public main changed or tag already exists")

    unpublished()
    old = api.find(tag, optional=True)
    if old:
        rid, draft = old
        policy.require(draft, "Refusing to replace a published private release")
    policy.require(distribution.checksum(folder, tag) == proofs[distribution.ZIP_SUMS],
                   "Private ZIPs differ from the signed distribution")
    if old:
        current = json.loads(api.gh("api", f"{API}/{rid}"))
        policy.require(current["id"] == rid and current["draft"] is True and current["tag_name"] == tag,
                       "Draft changed before recovery")
        pending = asset_names(tag)
        for asset in api.listing(f"{API}/{rid}/assets"):
            name, aid = asset["name"], asset["id"]
            policy.require(name in pending and type(aid) is int and aid > 0 and asset["state"] == "uploaded",
                           "Unexpected private draft asset")
            pending.remove(name)
            raw = api.gh("api", "-H", "Accept: application/octet-stream", f"{API}/assets/{aid}")
            policy.require(raw == (folder / name).read_bytes(), "Private draft differs from original batch")
        for name in sorted(pending):
            unpublished()
            policy.require(api.find(tag) == old, "Private draft changed")
            api.gh("api", "-X", "POST", "-H", "Content-Type: application/octet-stream",
                   "--input", str(folder / name), f"https://uploads.github.com/{API}/{rid}/assets?name={name}")
    else:
        unpublished()
        api.gh("release", "create", tag, "--draft", "--verify-tag", "--generate-notes",
               *(str(folder / name) for name in sorted(asset_names(tag))))
    record = api.find(tag)
    policy.require(record[1], "Expected an unpublished draft")
    api.verify(tag, record, public, folder)
    unpublished()
    return record[0]


def recover(api, repo, tag, pin, original, expected_id=None, export=None):
    policy.require(export is not None, "Recovery requires a verified distribution export")
    proofs = {}
    public = verify_tag(repo, tag, pin, proofs)
    record = api.find(tag)
    rid, draft = record
    policy.require(expected_id is None or expected_id == rid, "Private release ID changed")
    api.verify(tag, record, public, export=export, proofs=proofs)
    policy.require(original and all((original / name).read_bytes() == raw for name, raw in proofs.items()),
                   "Published mapping differs from original batch")
    ref = "refs/tags/" + tag
    oid = git_bytes(repo, "rev-parse", ref).strip()
    policy.require(git_bytes(repo, "ls-remote", "--refs", "origin", ref) == oid + b"\t" + ref.encode() + b"\n",
                   "Public tag changed during verification")
    if export is not None:
        current = git_bytes(repo, "ls-remote", "--refs", "origin", "refs/heads/main")
        commit = git_bytes(repo, "rev-parse", ref + "^{commit}").strip()
        if current != commit + b"\trefs/heads/main\n":
            # Documentation and subsequent releases can advance main. The
            # immutable tag must remain in its ancestry; never rewrite it.
            fetch = ["fetch", "--no-tags"]
            if git_bytes(repo, "rev-parse", "--is-shallow-repository").strip() == b"true":
                fetch.append("--unshallow")
            git_bytes(repo, *fetch, "origin", "refs/heads/main")
            git_bytes(repo, "merge-base", "--is-ancestor", commit.decode(), "FETCH_HEAD")
    if draft:
        # -F sends a JSON boolean. Never re-upload assets on the recovery path.
        result = json.loads(api.gh("api", "-X", "PATCH", f"{API}/{rid}", "-F", "draft=false"))
        policy.require(result["id"] == rid and result["tag_name"] == tag and result["draft"] is False,
                       "Draft promotion not confirmed")
    if export is not None:
        # This handoff stays in the runner, separate from the five public files.
        (export.parent / "public-tag").write_bytes(oid)
        for name, raw in {**proofs, ota.MANIFEST: public[ota.MANIFEST],
                          engine_packages.NAME: public[engine_packages.NAME]}.items():
            (export.parent / name).write_bytes(raw)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("tag")
    parser.add_argument("repo", type=Path, nargs="?")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--prepare", type=Path)
    mode.add_argument("--recover", type=Path)
    mode.add_argument("--verify-tag", type=Path)
    mode.add_argument("--check-channel", type=Path)
    parser.add_argument("--previous", type=Path)
    parser.add_argument("--source-sums", type=Path)
    parser.add_argument("--proof-dir", type=Path)
    parser.add_argument("--export", type=Path)
    parser.add_argument("--expected-public-key", required=True)
    parser.add_argument("--allow-key-rotation-to")
    parser.add_argument("--release-id", type=int)
    args = parser.parse_args()
    policy.require(args.tag == "v" + policy.version(), "Wrong source version")
    pin = ota.parse_pin(args.expected_public_key)
    if "OTA_PUBLIC_KEY_HEX" in os.environ:
        policy.require(ota.expected_pin() == pin, "Expected pin differs from preflight")
    rotation = ota.parse_pin(args.allow_key_rotation_to) if args.allow_key_rotation_to else None
    if rotation:
        policy.require(rotation == pin, "Wrong key rotation target")
    if args.check_channel:
        current = check_channel(args.check_channel, pin, rotation)
        if os.environ.get("HISTORICAL") == "true":
            policy.require(not rotation and pin == ota.parse_pin(os.environ["CHANNEL_PIN"]) and
                           isinstance(current, str) and re.fullmatch(r"(?:0|[1-9][0-9]*)(?:\.(?:0|[1-9][0-9]*)){2}", current) and
                           tuple(map(int, current.split("."))) > tuple(map(int, args.tag[1:].split("."))),
                           "Historical recovery requires a newer independently verified stable channel")
        return
    folder = policy.OUTPUT / "release"
    if args.prepare or args.recover:
        api = Releases(os.environ.pop("GH_TOKEN"))
        if args.prepare:
            print(prepare(api, args.prepare, args.tag, folder, pin))
        else:
            recover(api, args.recover, args.tag, pin, args.proof_dir, args.release_id, args.export)
    elif args.verify_tag:
        verify_tag(args.verify_tag, args.tag, pin)
    else:
        payload = public_files(folder, args.tag, pin)
        if args.source_sums:
            import engine_sources
            engine_sources.verify_assets(args.source_sums.parent, args.tag)
            policy.require(args.source_sums.name == engine_sources.SUMS and
                           (args.source_sums.parent / engine_packages.NAME).read_bytes() ==
                           (folder / engine_packages.NAME).read_bytes(), "Source inventory mismatch")
            policy.require(args.proof_dir, "Missing signed distribution")
            proofs = distribution.validate_local(folder, args.tag, args.proof_dir, pin)
            policy.require(proofs[engine_sources.SUMS] == args.source_sums.read_bytes(), "Source checksums changed")
            for name, raw in proofs.items():
                payload[f"ota/{CHANNEL}/{args.tag}/{name}"] = raw
        if args.repo:
            policy.require(args.source_sums and args.proof_dir, "Staging requires verified distribution proofs")
            stage(args.repo, payload, pin, rotation, new_release=True)
            if args.previous:
                with args.previous.open("x") as out:
                    json.dump(previous_release(args.repo), out)


if __name__ == "__main__":
    main()
