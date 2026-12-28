"""Build an offline, reproducible Panther X2 kit from the local tree and image store."""
import argparse
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile
import tempfile

import check_compliance as policy
import engine_packages
import ota_release
from appliance import oci, payload as image_proof

ROOT = policy.ROOT
OUT = ROOT / "output/m4/panther-x2"
ENGINE = f"seenzus-gateway-engine-{policy.ENGINE}-arm64.tar.gz"
BINARY = "seenzus-gateway-linux-arm64"
SUMS = "SHA256SUMS.txt"
require = policy.require


def digest(file):
    with file.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def checksums(values):
    return "".join(f"{values[name]}  {name}\n" for name in sorted(values)).encode()


def run(*args, **kwargs):
    return subprocess.check_output(args, cwd=ROOT, **kwargs).decode().strip()


def compile_binary(path, version, *, trial=False, release=None):
    prefix = "internal-xiaomi-trial" if trial else "seenzus-gateway"
    build_id = f"{prefix}-v{version}-linux-arm64"
    flags = f"-s -w -buildid={build_id} -X github.com/neuron-future/seenzus-gateway/internal/config.BuildVersion={version}"
    pin = ota_release.expected_pin() if "OTA_PUBLIC_KEY_HEX" in os.environ else None
    if release is not None:
        oci.stage_name(release)
        require(trial and pin and policy.sha(bytes.fromhex(pin.decode())) == image_proof.OTA_PIN,
                "Trial appliance requires the approved public pin")
        flags += " -X github.com/neuron-future/seenzus-gateway/internal/engine.ReleaseEngine=" + release
    else:
        require(not (trial and pin), "No OTA key in trial kits")
    if pin:
        flags += " -X github.com/neuron-future/seenzus-gateway/internal/updater.publicKeyHex=" + pin.decode()
    env = dict(os.environ, CGO_ENABLED="0", GOOS="linux", GOARCH="arm64", GOARM64="v8.0",
               GOFLAGS="", GOENV="off", GOWORK="off", GOPROXY="off", GOTOOLCHAIN="local")
    env.pop(image_proof.TRIAL_MARKER.decode(), None)
    tags = ["-tags", "xiaomi_home_trial"] if trial else []
    run("go", "build", *tags, "-trimpath", "-mod=readonly", "-buildvcs=false", "-ldflags", flags,
        "-o", str(path), "./cmd/seenzus-gateway", env=env)
    data = path.read_bytes()
    require(data[:6] == b"\x7fELF\x02\x01" and data[18:20] == b"\xb7\x00", "Not ELF64 AArch64")
    settings = run("go", "version", "-m", str(path), env=env).split()
    require({"GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0"} <= set(settings), "Wrong Go target")
    require(run("go", "tool", "buildid", str(path), env=env) == build_id and version.encode() in data,
            "Build version mismatch")
    require([s for s in settings if s.startswith("-tags=")] ==
            (["-tags=xiaomi_home_trial"] if trial else []) and
            (image_proof.TRIAL_MARKER in data) == trial, "Wrong trial mode")
    if release is not None:
        require(release.encode() + b"\0" in data, "Missing engine pin")
    policy.check_embedded(data)
    if pin:
        ota_release.check_pin(data, pin)
    return data


def add(archive, name, content, mode=0o644):
    info = tarfile.TarInfo(name)
    info.mode = mode
    if isinstance(content, bytes):
        info.size = len(content)
        archive.addfile(info, io.BytesIO(content))
    else:
        info.size = content.stat().st_size
        with content.open("rb") as f:
            archive.addfile(info, f)


def pack(path, entries):
    with path.open("xb") as f, gzip.GzipFile(filename="", fileobj=f, mode="wb", mtime=0, compresslevel=6) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.USTAR_FORMAT) as archive:
            for name, item in sorted(entries.items()):
                add(archive, name, item, 0o755 if name == "seenzus-gateway" or name.endswith(".sh") else 0o644)
    with tarfile.open(path, "r:gz") as archive:
        require(archive.getnames() == sorted(entries), "Unexpected tar members")
        for member in archive:
            require(member.isfile() and not any((member.uid, member.gid, member.mtime)), "Bad tar metadata")
            value = entries[member.name]
            expected = policy.sha(value) if isinstance(value, bytes) else digest(value)
            with archive.extractfile(member) as f:
                require(hashlib.file_digest(f, "sha256").hexdigest() == expected, "Bad tar content")


def check_config(stream, image_id, code, arch="arm64"):
    # Classic Docker IDs hash the config directly. With the containerd
    # store the ID may hash the OCI index or platform manifest instead.
    if image_id == "sha256:" + code:
        return

    def blob(digest):
        require(re.fullmatch(r"sha256:[0-9a-f]{64}", digest), "Invalid OCI digest")
        raw = stream("blobs/sha256/" + digest[7:]).read()
        require("sha256:" + policy.sha(raw) == digest, "Saved OCI descriptor mismatch")
        return json.loads(raw)

    manifest = blob(image_id)
    if "manifests" in manifest:
        matches = [entry for entry in manifest["manifests"]
                   if entry.get("platform", {}).get("os") == "linux"
                   and entry["platform"].get("architecture") == arch]
        require(len(matches) == 1, "Expected one matching platform descriptor")
        manifest = blob(matches[0]["digest"])
    require(manifest["config"]["digest"] == "sha256:" + code, "Saved image config mismatch")


def export_engine(folder, image_id, meta, arch="arm64", output=ENGINE, tag=None):
    # Strip all source tags and alternate manifests. Retain one Docker save
    # manifest, the original config and its verified uncompressed layer bytes.
    raw = folder / "source.tar"
    run("docker", "image", "save", "-o", str(raw), image_id)
    with tarfile.open(raw, "r:") as archive:
        def stream(name):
            require(re.fullmatch(r"(blobs/sha256/[0-9a-f]{64}|[0-9a-f]{64}(\.json|/layer.tar)|manifest.json)", name)
                    and archive.getmember(name).isfile(), "Unsafe docker save member")
            return archive.extractfile(name)

        records = json.load(stream("manifest.json"))
        require(len(records) == 1, "Expected exactly one image")
        record = records[0]
        config = stream(record["Config"]).read()
        image = json.loads(config)
        require((image["os"], image["architecture"]) == ("linux", arch), "Wrong saved platform")
        ids = image["rootfs"]["diff_ids"]
        require(ids and ids == meta["RootFS"]["Layers"] and len(ids) == len(record["Layers"]),
                "Saved layer list mismatch")
        code = policy.sha(config)
        check_config(stream, image_id, code, arch)
        config_name = code + ".json"
        entries = {config_name: config}
        layers = []
        for index, (source, expected) in enumerate(zip(record["Layers"], ids)):
            require(re.fullmatch(r"sha256:[0-9a-f]{64}", expected), "Invalid layer id")
            name = expected[7:] + "/layer.tar"
            file = folder / f"layer-{index}"
            with stream(source) as f, file.open("xb") as out:
                compressed = f.read(2) == b"\x1f\x8b"
                f.seek(0)
                shutil.copyfileobj(gzip.GzipFile(fileobj=f) if compressed else f, out, 1024 * 1024)
            require(digest(file) == expected[7:], "Layer content mismatch")
            entries[name] = file
            layers.append(name)
        manifest = [{"Config": config_name, "Layers": layers,
                     "RepoTags": [tag or "seenzus-gateway-panther-stage:" + code]}]
        entries["manifest.json"] = json.dumps(manifest, sort_keys=True).encode()
    pack(folder / output, entries)
    return code, ids


def kit_files():
    for name in ["LICENSE", "NOTICE", "THIRD_PARTY_NOTICES.txt", "SKILL.md", *policy.PANTHER]:
        path = ROOT / name
        require(path.resolve() == path and path.is_file(), f"Unsafe kit input: {name}")
        yield name, path.read_bytes().replace(b"\r\n", b"\n")


def build_trial(source, ref, appliance):
    # Keep both kinds of internal output outside the public transfer tree.
    suffix = "-internal-appliance" if appliance else "-internal-only"
    dest = OUT.with_name(OUT.name + suffix)
    for part in (ROOT / "output", OUT.parent, dest):
        require(not part.is_symlink() and part.resolve() == part, "Redirected output directory")
    require(not dest.exists(), "Trial destination already exists")
    require(source.is_dir() and source.absolute() == source.resolve(), "Redirected trial input")
    if appliance:
        oci.stage_name(ref)
    else:
        engine_packages.digest(ref)
    OUT.parent.mkdir(parents=True, exist_ok=True)
    version = policy.version()
    with tempfile.TemporaryDirectory(dir=OUT.parent, prefix=".internal-") as tmp:
        folder = Path(tmp)/"stage"
        folder.mkdir()
        engine = "engine.oci.tar" if appliance else ENGINE
        for name in (engine, engine_packages.NAME, "platform.json"):
            path = source/name
            require(path.is_file() and not path.is_symlink(), "Missing or redirected trial input")
            shutil.copyfile(path, folder/name)
        inventory = (folder/engine_packages.NAME).read_bytes()
        with (folder/engine).open("rb") as archive:
            selected = image_proof.inspect_engine(archive, inventory, (folder/"platform.json").read_bytes(),
                                                  "arm64", ref if appliance else "")
        require(selected.runtime_id == ref.split("@")[-1], "Wrong offline engine")
        if appliance:
            compile_binary(folder/"seenzus-gateway", version, trial=True, release=ref)
            for name, data in kit_files():
                (folder/name).parent.mkdir(parents=True, exist_ok=True)
                (folder/name).write_bytes(data)
        else:
            (folder/"platform.json").unlink()
            entries = dict(kit_files())
            entries["seenzus-gateway"] = compile_binary(folder/BINARY, version, trial=True)
            entries[engine_packages.NAME] = inventory
            entries[SUMS] = checksums({**{n: policy.sha(v) for n, v in entries.items()},
                                       engine: selected.archive})
            pack(folder/f"seenzus-gateway-panther-x2-{version}-internal-xiaomi-trial-linux-arm64.tar.gz",
                 entries)
        sums = checksums({f.relative_to(folder).as_posix(): digest(f)
                          for f in folder.rglob("*") if f.is_file()})
        (folder/SUMS).write_bytes(sums)
        folder.rename(dest)
    print(dest, "INTERNAL ONLY - noncommercial, instance approval required", ref,
          sums.decode(), sep="\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--xiaomi-home-trial", action="store_true",
                        help="Internal noncommercial kit only. Instance approval still required.")
    parser.add_argument("--appliance", action="store_true", help="Stage internal OCI inputs only")
    parser.add_argument("--trial-input", type=Path, help="Offline ARM64 engine, inventory and platform.json")
    parser.add_argument("--engine-ref", default=f"seenzus-gateway-engine:{policy.ENGINE}-arm64")
    parser.add_argument("--skip-engine-export", action="store_true")
    args = parser.parse_args()
    trial = args.xiaomi_home_trial
    require(trial == bool(args.trial_input) and not (trial and args.skip_engine_export),
            "Trial requires explicit mode and offline inputs")
    if trial:
        return build_trial(args.trial_input, args.engine_ref, args.appliance)
    require(not args.appliance, "Appliance staging requires internal trial mode")
    image_id = None
    if not args.skip_engine_export:
        require(re.fullmatch("[a-z0-9][a-z0-9./_:@-]*", args.engine_ref), "Invalid engine reference")
        meta, = json.loads(run("docker", "image", "inspect", args.engine_ref))
        image_id = meta["Id"]
        require(re.fullmatch(r"sha256:[0-9a-f]{64}", image_id), "Invalid engine ID")
        meta, = json.loads(run("docker", "image", "inspect", image_id))
        require(meta["Id"] == image_id and (meta["Os"], meta["Architecture"]) == ("linux", "arm64"), "Expected linux/arm64 engine")
    version = policy.version()
    archive = f"seenzus-gateway-panther-x2-{version}-linux-arm64.tar.gz"
    names = [archive, BINARY] + ([] if args.skip_engine_export else [ENGINE, engine_packages.NAME])
    dest = OUT / "light" if args.skip_engine_export else OUT
    for part in (ROOT / "output", OUT.parent, OUT, dest):
        require(not part.is_symlink() and part.resolve() == part, "Redirected output directory")
        part.mkdir(exist_ok=True)
    if args.skip_engine_export:
        require(not (dest / engine_packages.NAME).exists() and not (dest / ENGINE).exists(),
                "Use a clean light directory without stale engine files")
    for name in names + [SUMS]:
        path = dest / name
        require(not path.is_symlink() and path.resolve() == path and (not path.exists() or path.is_file()),
                "Unsafe artifact destination")
    with tempfile.TemporaryDirectory(dir=dest, prefix=".kit-") as tmp:
        folder = Path(tmp)
        payload = {"seenzus-gateway": compile_binary(folder / BINARY, version)}
        if image_id:
            # Never attribute the build host's inventory to a later online pull.
            payload[engine_packages.NAME] = engine_packages.extract("arm64", image_id)
            (folder / engine_packages.NAME).write_bytes(payload[engine_packages.NAME])
        payload.update(kit_files())
        hashes = {name: policy.sha(data) for name, data in payload.items()}
        if not args.skip_engine_export:
            export_engine(folder, image_id, meta)
            hashes[ENGINE] = digest(folder / ENGINE)
        payload[SUMS] = checksums(hashes)
        pack(folder / archive, payload)
        sums = checksums({name: digest(folder / name) for name in names})
        (folder / SUMS).write_bytes(sums)
        for name in names + [SUMS]:
            (folder / name).replace(dest / name)
        require(checksums({name: digest(dest / name) for name in names}) == (dest / SUMS).read_bytes(),
                "Published checksum mismatch")
        print(dest, image_id or "online pull", sums.decode(), sep="\n")


if __name__ == "__main__":
    main()
