"""Export local engine images as checksummed files for installation without a registry."""
import argparse
import json
from pathlib import Path
import re
import tarfile
import tempfile

import build_panther_x2 as kit
import check_compliance as policy
import engine_packages

TAG = f"seenzus-gateway-engine:{policy.ENGINE}"


def filename(arch):
    policy.require(arch in engine_packages.ARCHES, "Unknown engine architecture")
    return f"seenzus-gateway-engine-{policy.ENGINE}-{arch}.tar.gz"


def check_notices(layer):
    expected = {"usr/local/share/licenses/seenzus-gateway/" + name:
                (policy.ROOT / name).read_bytes() for name in policy.LEGAL}
    seen = set()
    with tarfile.open(layer, "r|") as archive:
        for item in archive:
            name = item.name.removeprefix("./")
            if name in expected:
                policy.require(name not in seen and item.isfile() and item.size == len(expected[name])
                               and archive.extractfile(item).read() == expected[name],
                               f"Invalid engine notice: {name}")
                seen.add(name)
    policy.require(seen == expected.keys(), "Missing engine notices")


def export(ref, arch, dest):
    policy.require(re.fullmatch("[a-z0-9][a-z0-9./_:@-]*", ref), "Invalid engine reference")
    meta, = json.loads(kit.run("docker", "image", "inspect", ref))
    image = engine_packages.digest(meta["Id"])
    policy.require((meta["Os"], meta["Architecture"]) == ("linux", arch), f"Expected a linux/{arch} engine")
    policy.require(len(meta["RootFS"]["Layers"]) == 1, "Expected the single-layer engine image")
    labels = meta["Config"].get("Labels") or {}
    policy.require(labels.get("org.opencontainers.image.documentation") ==
                   "https://github.com/neuron-future/seenzus-gateway-releases/releases",
                   "Rebuild the engine using the current release location")
    rows = engine_packages.extract(arch, image).partition(b"\n")[2]
    with tempfile.TemporaryDirectory(dir=dest, prefix=".engine-") as tmp:
        folder = Path(tmp)
        name = filename(arch)
        config, layers = kit.export_engine(folder, image, meta, arch, name, TAG)
        check_notices(folder / "layer-0")
        record = {"archive": name, "bytes": (folder / name).stat().st_size, "config": "sha256:" + config,
                  "layer": layers[0], "sha256": kit.digest(folder / name),
                  "packages": engine_packages.section(arch, "sha256:" + config, rows).decode("ascii")}
        (folder / "record").write_text(json.dumps(record, indent=2, sort_keys=True) + "\n", encoding="utf-8")
        (folder / name).replace(dest / name)
        (folder / "record").replace(dest / f"engine-{arch}.json")
    return record


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path, help="Existing directory outside the source tree")
    parser.add_argument("--arch", choices=engine_packages.ARCHES, action="append")
    args = parser.parse_args()
    out = args.output.resolve(strict=True)
    policy.require(not out.is_relative_to(policy.ROOT), "Keep engine archives outside the source tree")
    for arch in args.arch or engine_packages.ARCHES:
        done = export(f"{TAG}-{arch}", arch, out)
        print(done["sha256"], done["bytes"], done["archive"], flush=True)
