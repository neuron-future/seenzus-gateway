"""Publish only verified source or installer assets in the public repository."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
from urllib.request import build_opener, HTTPRedirectHandler, ProxyHandler
from urllib.parse import urlsplit

import distribution as dist
import engine_sources as sources
import ota_release as ota

REPO = "neuron-future/seenzus-gateway-releases"
API = "repos/" + REPO
RELEASES = API + "/releases"
check = sources.check


def gh(*args):
    return subprocess.check_output(["gh", "api", *args])


def listing(path):
    pages = json.loads(gh("--paginate", "--slurp", path))
    check(isinstance(pages, list) and pages and all(isinstance(page, list) for page in pages),
          "Invalid public listing")
    return [item for page in pages for item in page]


def release(tag):
    records = [item for item in listing(RELEASES) if item["tag_name"] == tag]
    check(len(records) <= 1, "Ambiguous public release")
    if not records:
        return None
    record = records[0]
    check(type(record["id"]) is int and record["id"] > 0 and type(record["draft"]) is bool,
          "Invalid public release identity")
    return record


class GitHubRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        parsed = urlsplit(newurl)
        check(parsed.scheme == "https" and parsed.netloc in {
            "github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com"},
            "Unexpected asset redirect")
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def anonymous(tag, expected):
    # Never send a token. Verify the served bytes even if the API returned a digest.
    opener = build_opener(ProxyHandler({}), GitHubRedirect())
    for name, digest in expected.items():
        url = f"https://github.com/{REPO}/releases/download/{tag}/{name}"
        h = hashlib.sha256()
        total = 0
        try:
            with opener.open(url, timeout=90) as response:
                check(response.status == 200, "Anonymous asset unavailable")
                while block := response.read(1 << 20):
                    total += len(block)
                    check(total <= sources.LIMIT, "Oversized public asset")
                    h.update(block)
        except OSError:
            raise ValueError("Anonymous download failed: " + name) from None
        check(total and h.hexdigest() == digest, "Anonymous download differs: " + name)


def check_assets(record, expected, *, partial=False):
    assets = listing(f"{RELEASES}/{record['id']}/assets")
    names = set()
    for asset in assets:
        name = asset["name"]
        check(name in expected and name not in names and asset["state"] == "uploaded",
              "Unexpected, duplicate or unfinished asset")
        names.add(name)
        if asset.get("digest"):
            check(asset["digest"] == "sha256:" + expected[name], "Public asset digest differs")
        else:
            aid = asset["id"]
            check(type(aid) is int and aid > 0, "Invalid asset ID")
            cmd = ["gh", "api", "-H", "Accept: application/octet-stream", f"{RELEASES}/assets/{aid}"]
            with subprocess.Popen(cmd, stdout=subprocess.PIPE) as process:
                digest = hashlib.file_digest(process.stdout, "sha256").hexdigest()
                check(process.wait() == 0 and digest == expected[name], "Public asset differs")
    missing = set(expected) - names
    check(not missing or partial and record["draft"], "Incomplete public release")
    return sorted(missing)


def ref(tag):
    obj = json.loads(gh(f"{API}/git/ref/tags/{tag}"))
    check(obj["ref"] == "refs/tags/" + tag, "Wrong public tag")
    return obj["object"]["sha"]


def validate_release(tag, oid, expected):
    record = release(tag)
    check(record and record["draft"] is False and ref(tag) == oid, "Missing or moved public release")
    check_assets(record, expected)
    anonymous(tag, expected)
    again = release(tag)
    check(again and again["id"] == record["id"] and not again["draft"] and ref(tag) == oid,
          "Public release changed during verification")
    check_assets(again, expected)


def check_engine(image):
    subprocess.run([sys.executable, "-I", "-S", "-B", str(Path(__file__).with_name("anonymous_engine.py")), image],
                   env={}, stdin=subprocess.DEVNULL, check=True)


def publish(tag, folder, expected, oid, notes, *, source, image=None):
    if not source:
        check(bool(image), "Missing verified engine pin")
        check_engine(image)
    check(ref(tag) == oid, "Unexpected public tag object")
    record = release(tag)
    if not record:
        created = json.loads(gh("-X", "POST", RELEASES, "-f", "tag_name=" + tag,
                                "-f", "name=" + tag, "-f", "body=" + notes, "-F", "draft=true",
                                "-f", "make_latest=false"))
        record = release(tag)
        check(record and record["draft"] and record["id"] == created["id"], "Draft creation failed")
    if record["draft"]:
        rid = record["id"]
        missing = check_assets(record, expected, partial=True)
        for name in missing:
            path = folder / name
            check(path.is_file() and not path.is_symlink() and sources.digest(path) == expected[name],
                  "Local upload changed")
            live = release(tag)
            check(live and live["id"] == rid and live["draft"] and ref(tag) == oid, "Draft changed")
            # No --clobber, no replacement, and uploads are scoped to the checked draft ID.
            gh("-X", "POST", "-H", "Content-Type: application/octet-stream", "--input", str(path),
               f"https://uploads.github.com/{RELEASES}/{rid}/assets?name={name}")
        check_assets(record, expected)
        if not source:
            # Uploads can outlive public pull access. Recheck even for historical
            # repairs, then refresh the draft evidence after the slow pull.
            check_engine(image)
            check_assets(record, expected)
        live = release(tag)
        check(live and live["id"] == rid and live["draft"] and ref(tag) == oid, "Draft changed")
        result = json.loads(gh("-X", "PATCH", f"{RELEASES}/{rid}", "-F", "draft=false",
                               "-f", "make_latest=false"))
        check(result["id"] == rid and result["tag_name"] == tag and result["draft"] is False,
              "Public promotion failed")
    validate_release(tag, oid, expected)
    if not source and os.environ.get("HISTORICAL") != "true":
        current = latest()
        if current is not None and version(current) >= version(tag):
            check(current != tag or ref(tag) == oid, "Latest tag changed")
            return
        # Only promote the current stable, never an older repair.
        if stable_tag() != tag:
            return
        check_engine(image)
        live = release(tag)
        check(live and not live["draft"] and live["id"] == record["id"] and ref(tag) == oid,
              "Installer changed after anonymous verification")
        gh("-X", "PATCH", f"{RELEASES}/{live['id']}", "-f", "make_latest=true")
        check(latest() == tag and ref(tag) == oid, "Latest promotion not confirmed")


def version(tag):
    sources.archive_name(tag)
    return tuple(map(int, tag[1:].split(".")))


def latest():
    # A first release has no latest. Do not confuse transport errors with HTTP 404.
    r = subprocess.run(["gh", "api", "-i", RELEASES + "/latest"], capture_output=True)
    status, _, body = r.stdout.replace(b"\r\n", b"\n").partition(b"\n\n")
    if r.returncode and re.match(rb"HTTP/[0-9.]+ 404(?:\s|$)", status):
        return None
    check(r.returncode == 0, "Unable to read latest")
    item = json.loads(body)
    check(not item["draft"] and not item["prerelease"], "Latest is not stable")
    return item["tag_name"]


def stable_tag():
    path = API + "/contents/ota/stable/" + ota.MANIFEST + "?ref=main"
    manifest = json.loads(gh("-H", "Accept: application/vnd.github.raw+json", path))
    return "v" + manifest["version"]


def check_previous(previous):
    if not previous:
        check(latest() is None, "Untracked prior release")
        return
    tag = previous["tag"]
    check(latest() == tag and stable_tag() == tag, "Previous stable transaction unfinished")
    validate_release(tag, previous["oid"], previous["assets"])
    check(latest() == tag, "Previous latest changed")


def check_fresh(tag):
    for name in (tag, "engine-sources-" + tag):
        refs = json.loads(gh(f"{API}/git/matching-refs/tags/{name}"))
        check(not any(r["ref"] == "refs/tags/" + name for r in refs) and not release(name),
              "Public side effects exist without the sealed private batch")


def source_base(tag, head, expected):
    base = ref(tag)
    check(base == expected, "Unexpected source tag object")
    if base != head:
        check(json.loads(gh(f"{API}/compare/{base}...{head}"))["status"] == "ahead",
              "Source tag is outside the verified public history")
    return base


def stage(tag, folder, commit, proofs, image, base):
    sources.verify_assets(folder, tag)
    check((folder / sources.SUMS).read_bytes() == proofs[sources.SUMS], "Source sums differ")
    expected = dist.source_files(tag, proofs[sources.SUMS])
    source_tag = "engine-sources-" + tag
    check(re.fullmatch("[0-9a-f]{40}", commit) and
          json.loads(gh(API + "/git/ref/heads/main"))["object"]["sha"] == commit,
          "Public main changed since stable preflight")
    if commit != base:
        check(json.loads(gh(f"{API}/compare/{base}...{commit}"))["status"] == "ahead",
              "Original public base no longer in main")
    matches = json.loads(gh(f"{API}/git/matching-refs/tags/{source_tag}"))
    if not any(item["ref"] == "refs/tags/" + source_tag for item in matches):
        check(release(source_tag) is None, "Existing release lacks source tag")
        gh("-X", "POST", API + "/git/refs", "-f", "ref=refs/tags/" + source_tag, "-f", "sha=" + base)
    publish(source_tag, folder, expected, source_base(source_tag, commit, base),
            f"Corresponding Debian sources for {image}. Verify {sources.SUMS} before joining parts in order.",
            source=True)


def promote(tag, root, pin, base):
    proofs = {name: (root / name).read_bytes() for name in dist.PROOFS}
    manifest = (root / ota.MANIFEST).read_bytes()
    dist.verify(tag, manifest, (root / sources.packages.NAME).read_bytes(), proofs, pin)
    folder = root / "installers"
    sums = dist.checksum(folder, tag)
    check(sums == proofs[dist.ZIP_SUMS] == (folder / dist.SUMS).read_bytes(), "Installer list differs")
    expected = {name: sources.digest(folder / name) for name in dist.archives(tag)}
    expected[dist.SUMS] = hashlib.sha256(sums).hexdigest()
    check({p.name for p in folder.iterdir()} == set(expected), "Unexpected installer assets")
    source = "engine-sources-" + tag
    oid = (root / "public-tag").read_text("ascii")
    check(re.fullmatch("[0-9a-f]{40}", oid), "Missing verified public tag")
    current = json.loads(gh(f"{API}/git/tags/{oid}"))["object"]
    check(current["type"] == "commit" and ref(tag) == oid, "Installer tag changed")
    parents = json.loads(gh(API + "/git/commits/" + current["sha"]))["parents"]
    check(len(parents) == 1, "Unexpected public commit ancestry")
    validate_release(source, source_base(source, parents[0]["sha"], base), dist.source_files(tag, proofs[sources.SUMS]))
    image = json.loads(manifest)["engine_image"]
    links = "\n".join(f"- [{name}](https://github.com/{REPO}/releases/download/{tag}/{name})"
                      for name in sorted(dist.archives(tag)))
    notes = (f"Verify your ZIP against {dist.SUMS} before extraction. Docker and Compose required. "
             "For replacement, follow docs/INSTALL.md inside the ZIP. Keep the verified current ZIP as well. "
             "换装请先校验并保留当前版和目标版压缩包，按目标 ZIP 内 docs/INSTALL.md 预检后再停机。"
             f"\n\n{links}\n\nEngine: {image}. "
             f"Corresponding sources: https://github.com/{REPO}/releases/tag/{source}")
    publish(tag, folder, expected, oid, notes, source=False, image=image)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("tag")
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--stage", type=Path)
    mode.add_argument("--promote", type=Path)
    mode.add_argument("--fresh", action="store_true")
    parser.add_argument("--previous", type=Path)
    parser.add_argument("--proof-dir", type=Path)
    parser.add_argument("--public-commit")
    parser.add_argument("--source-base")
    args = parser.parse_args()
    sources.archive_name(args.tag)
    pin = ota.expected_pin()
    repo = json.loads(gh(API))
    check(repo["visibility"] == "public" and repo["has_issues"] and repo["full_name"] == REPO,
          "Require public source and support access")
    if args.fresh:
        check_fresh(args.tag)
        return
    check(args.source_base and re.fullmatch("[0-9a-f]{40}", args.source_base), "Missing verified public base")
    if args.stage:
        check_previous(json.loads(args.previous.read_bytes()))
        folder = dist.policy.OUTPUT / "release"
        proofs = dist.validate_local(folder, args.tag, args.proof_dir, pin)
        image = json.loads((folder / ota.MANIFEST).read_bytes())["engine_image"]
        stage(args.tag, args.stage, args.public_commit, proofs, image, args.source_base)
    else:
        promote(args.tag, args.promote, pin, args.source_base)


if __name__ == "__main__":
    main()
