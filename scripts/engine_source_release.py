"""Stage verified public source assets, then promote only against an existing OTA tag."""
import argparse
import json
from pathlib import Path
import subprocess
import tempfile

import engine_sources as sources

REPO = "neuron-future/seenzus-gateway-releases"
API = "repos/" + REPO
RELEASES = API + "/releases"
check = sources.check


def gh(*args, out=subprocess.PIPE):
    return subprocess.run(["gh", "api", *args], stdout=out, check=True).stdout


def listing(path):
    return [item for page in json.loads(gh("--paginate", "--slurp", path)) for item in page]


def release(tag):
    matches = [item for item in listing(RELEASES) if item["tag_name"] == tag]
    check(len(matches) <= 1, "Ambiguous source release")
    return matches[0] if matches else None


def check_assets(record, sums):
    assets = listing(f"{RELEASES}/{record['id']}/assets")
    expected = {sources.SUMS: sources.digest(sums)}
    for line in sums.read_text("ascii").splitlines():
        code, name = line.split("  ")
        check(name not in expected, "Duplicate source asset")
        expected[name] = code
    check(len(assets) == len(expected) and {a["name"] for a in assets} == set(expected),
          "Incomplete public source release")
    for asset in assets:
        check(asset["state"] == "uploaded", "Source upload incomplete")
        code = expected[asset["name"]]
        if asset.get("digest"):
            check(asset["digest"] == "sha256:" + code, "Source upload digest differs")
        else:
            with tempfile.TemporaryDirectory() as tmp:
                path = Path(tmp) / "asset"
                with path.open("xb") as out:
                    gh("-H", "Accept: application/octet-stream", f"{RELEASES}/assets/{asset['id']}", out=out)
                check(sources.digest(path) == code, "Source upload differs")


def stage(tag, folder):
    sources.verify_assets(folder, tag)
    old = release(tag)
    if old:
        check(old["draft"] and old["name"] == "Engine sources " + tag, "Refusing to replace source release")
        # Only an interrupted draft of this job may be replaced.
        gh("-X", "DELETE", f"{RELEASES}/{old['id']}")
    index = (folder / sources.packages.NAME).read_text("ascii").splitlines()[0].split("\t")[1]
    body = ("Debian corresponding source for seenzus-gateway-engine@" + index +
            ". Verify engine-debian-sources.SHA256SUMS.txt, then concatenate any .part-* files in order.")
    subprocess.run(["gh", "release", "create", tag, "--repo", REPO, "--draft", "--title",
                    "Engine sources " + tag, "--notes", body, *map(str, sorted(folder.iterdir()))], check=True)
    record = release(tag)
    check(record and record["draft"], "Missing public source draft")
    check_assets(record, folder / sources.SUMS)


def promote(tag):
    record = release(tag)
    check(record, "Missing staged source assets")
    with tempfile.TemporaryDirectory() as tmp:
        sums = Path(tmp) / sources.SUMS
        # The atomic Pages push must have created this exact release tag.
        path = f"{API}/contents/ota/stable/{tag}/{sources.SUMS}?ref={tag}"
        sums.write_bytes(gh("-H", "Accept: application/vnd.github.raw+json", path))
        check_assets(record, sums)
        if record["draft"]:
            result = json.loads(gh("-X", "PATCH", f"{RELEASES}/{record['id']}", "-F", "draft=false"))
            check(result["tag_name"] == tag and not result["draft"], "Source publication failed")
        public = json.loads(gh(f"{RELEASES}/tags/{tag}"))
        check(public["id"] == record["id"] and not public["draft"], "Wrong published source release")
        check_assets(public, sums)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("tag")
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--stage", type=Path)
    mode.add_argument("--promote", action="store_true")
    args = parser.parse_args()
    sources.archive_name(args.tag)
    repo = json.loads(gh(API))
    check(repo["visibility"] == "public" and repo["has_issues"], "Require public source and support access")
    if args.stage:
        stage(args.tag, args.stage)
    else:
        promote(args.tag)
