"""Build and verify offline seenzus-gateway archives. This script never publishes artifacts."""
import argparse
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
from zipfile import ZIP_DEFLATED, ZipFile, ZipInfo

import check_compliance as policy
import ota_release
import engine_packages
import distribution
import platform_runtimes


def add_file(archive, name, data, executable=False):
    info = ZipInfo(name, date_time=(1980, 1, 1, 0, 0, 0))
    info.create_system = 3
    info.external_attr = (0o100755 if executable else 0o100644) << 16
    archive.writestr(info, data, compress_type=ZIP_DEFLATED, compresslevel=9)


def build(folder, version, engine_image=None, *, key=None, base=None, channel="stable", inventory=None, include_engine_version=False, runtimes=None):
    manifest = {"version": version, "engine": policy.ENGINE, "targets": {}}
    if runtimes is not None:
        manifest["runtimes"] = platform_runtimes.validate(runtimes, policy.TARGETS, engine_image)
    if include_engine_version:
        policy.require(key is not None and engine_image, "Engine version requires signed OTA with a pinned engine")
        manifest["engine_version"] = policy.ENGINE
    files = policy.inputs(engine_image)
    if engine_image:
        manifest["engine_image"] = engine_image
        policy.require(inventory is not None, "Provide the engine package inventory")
        (folder / engine_packages.NAME).write_bytes(engine_packages.validate(inventory, engine_image))
    for target in policy.TARGETS:
        system, arch = target.split("-")
        executable = policy.binary(target)
        archive = (platform_runtimes.archive(version, target) if runtimes is not None
                   else f"seenzus-gateway-{version}-{target}.zip")
        output = folder / executable
        flags = (f"-s -w -buildid=seenzus-gateway-v{version}-{target} "
                 f"-X github.com/neuron-future/seenzus-gateway/internal/config.BuildVersion={version}")
        if engine_image:
            flags += " -X github.com/neuron-future/seenzus-gateway/internal/engine.ReleaseEngine=" + engine_image
        if runtimes is not None:
            flags += platform_runtimes.flags(runtimes[target])
        if key is not None:
            flags += " -X github.com/neuron-future/seenzus-gateway/internal/updater.publicKeyHex=" + ota_release.public_hex(key)
        env = dict(os.environ, CGO_ENABLED="0", GOOS=system, GOARCH=arch, GOFLAGS="")
        subprocess.run(["go", "build", "-buildvcs=false", "-trimpath", "-mod=readonly",
                        "-ldflags", flags, "-o", output, "./cmd/seenzus-gateway"], cwd=policy.ROOT, env=env, stdin=subprocess.DEVNULL, check=True)
        data = output.read_bytes()
        digest = policy.sha(data)
        manifest["targets"][target] = {
            "binary": executable, "archive": archive, "sha256": digest, "bytes": len(data),
        }
        inner = "seenzus-gateway.exe" if system == "windows" else "seenzus-gateway"
        with ZipFile(folder / archive, "w") as bundle:
            add_file(bundle, inner, data, executable=True)
            if runtimes is not None:
                add_file(bundle, "runtime-manifest.json", platform_runtimes.metadata(target, runtimes[target]))
            if engine_image:
                add_file(bundle, engine_packages.NAME, inventory)
                add_file(bundle, "engine-image.txt", (engine_image + "\n").encode())
            add_file(bundle, "SHA256SUMS.txt", f"{digest}  {inner}\n".encode())
            for name in files:
                add_file(bundle, name, (policy.ROOT / name).read_bytes(), name.endswith(".sh"))
        print(target, digest, flush=True)
    (folder / "manifest.json").write_bytes((json.dumps(manifest, indent=2, sort_keys=True) + "\n").encode())
    if key is not None and runtimes is None:
        ota_release.sign(folder, manifest, base, channel, key)
    sums = "".join(f"{policy.sha(p.read_bytes())}  {p.name}\n" for p in sorted(folder.iterdir()))
    (folder / "SHA256SUMS.txt").write_bytes(sums.encode())


def native_companion(out, version, image, inventory, runtimes, key, tag):
    # Keep native installers out of Docker release promotion, Pages and
    # recovery batches. Bind their entire checksums file to the approved key.
    dest = out / "native"
    policy.require(not dest.exists() and not dest.is_symlink(), "Native output already exists")
    with tempfile.TemporaryDirectory(prefix=".native-", dir=out) as tmp:
        folder = Path(tmp) / "release"
        folder.mkdir()
        build(folder, version, image, inventory=inventory, runtimes=runtimes, key=key)
        policy.check_artifacts(folder, version)
        pin = ota_release.expected_pin()
        for target in policy.TARGETS:
            ota_release.check_pin((folder / policy.binary(target)).read_bytes(), pin)
        from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey
        signature = Path(tmp) / "native-SHA256SUMS.sig"
        signature.write_bytes(key.sign(platform_runtimes.attestation(folder, tag)))
        Ed25519PublicKey.from_public_bytes(bytes.fromhex(pin.decode())).verify(
            signature.read_bytes(), platform_runtimes.attestation(folder, tag))
        dest.mkdir()
        folder.rename(dest / "release")
        signature.rename(dest / signature.name)


def publish_local(out, folder):
    release, win_dir = out / "release", out / "bin"
    win = win_dir / "seenzus-gateway.exe"
    for path in (out, release, win_dir, win):
        policy.require(path.resolve() == path, f"Refusing redirected release path: {path}")
    if release.exists():
        known = {engine_packages.NAME, "manifest.json", "SHA256SUMS.txt", *ota_release.OUTPUTS, *(policy.binary(t) for t in policy.TARGETS)}
        for p in release.iterdir():
            policy.require(p.resolve() == p and p.is_file() and
                           (p.name in known or any(p.name.endswith("-" + t + ".zip")
                                                   and p.name.startswith("seenzus-gateway-") for t in policy.TARGETS)),
                           f"Unexpected artifact in existing release: {p.name}")
    win_dir.mkdir(exist_ok=True)
    temp = folder.parent / "seenzus-gateway.exe"
    temp.write_bytes((folder / policy.binary("windows-amd64")).read_bytes())
    previous = folder.parent / "previous"
    if release.exists():
        release.rename(previous)
    try:
        folder.rename(release)
        temp.replace(win)
    except BaseException:
        if not folder.exists():
            release.rename(folder)
        if previous.exists():
            previous.rename(release)
        raise
    policy.require(policy.sha(win.read_bytes()) == policy.sha((release / policy.binary("windows-amd64")).read_bytes()),
                   "Mismatched Windows trial binary")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, default=policy.OUTPUT, help="Destination inside output/m3")
    parser.add_argument("--installer-output", type=Path, help="Fresh five-file directory below --output")
    parser.add_argument("--proof-dir", type=Path, help="Fresh signed distribution metadata directory for CI")
    parser.add_argument("--tag", help="Require a matching vX.Y.Z tag for a hosted release")
    parser.add_argument("--include-engine-version", action="store_true",
                        help="Include signed Core version on an isolated compatible OTA channel")
    parser.add_argument("--engine-image", help="Immutable GHCR digest from the multi-platform build")
    parser.add_argument("--engine-packages", type=Path, help="Debian package inventory for --engine-image")
    parser.add_argument("--runtime-manifest", type=Path, help="Native runtime metadata for each release target")
    parser.add_argument("--runtime-manifest-sha256", help="Independently approved digest, required for signing")
    parser.add_argument("--ota-sign-stdin", action="store_true", help="Read a 32-byte Ed25519 seed from binary stdin")
    parser.add_argument("--ota-base-url", help="Direct HTTPS artifact root without a trailing slash")
    parser.add_argument("--ota-channel", choices=("stable", "beta"), help="Signed release channel (default stable)")
    args = parser.parse_args()
    if args.include_engine_version and (not args.ota_sign_stdin or not args.engine_image or args.tag or args.proof_dir):
        parser.error("Engine version requires isolated signed OTA with a pinned engine")
    key = None
    if args.ota_sign_stdin:
        ota_release.validate_base(args.ota_base_url)
        key = ota_release.signer(sys.stdin.buffer)
        if args.tag or "OTA_PUBLIC_KEY_HEX" in os.environ:
            policy.require(ota_release.public_hex(key).encode() == ota_release.expected_pin(),
                           "Signing key changed since preflight")
    elif args.ota_base_url is not None or args.ota_channel is not None:
        parser.error("Update options require --ota-sign-stdin")
    out = args.output.resolve()
    runtimes = None
    if args.runtime_manifest_sha256 is not None and not args.runtime_manifest:
        parser.error("Missing runtime manifest")
    if args.runtime_manifest:
        if key is not None:
            policy.require(args.tag and args.runtime_manifest_sha256,
                           "Native signing requires a protected tag and approved manifest digest")
        else:
            policy.require(out != policy.OUTPUT and not (out / "release").exists(),
                           "Use a fresh dedicated output for native packages")
        records = platform_runtimes.load(args.runtime_manifest, args.runtime_manifest_sha256)
        runtimes = platform_runtimes.validate(records, policy.TARGETS, args.engine_image)
    policy.require(out.is_relative_to(policy.OUTPUT) and policy.OUTPUT.resolve() == policy.OUTPUT,
                   "Output must be inside output/m3")
    if args.installer_output:
        dest = args.installer_output.absolute()
        policy.require(dest == dest.resolve() and dest.parent == out and not dest.exists() and
                       dest.name.lower() not in {"release", "bin"}, "Expected a fresh installer output")
    if args.tag or args.proof_dir:
        policy.require(args.tag and args.proof_dir and args.engine_image and args.engine_packages and
                       key is not None and args.ota_channel == "stable" and
                       args.ota_base_url == "https://neuron-future.github.io/seenzus-gateway-releases/ota",
                       "Hosted builds require approved stable signing, sources and distribution proofs")
    policy.check()
    version = policy.version()
    if args.tag is not None:
        policy.require(args.tag == "v" + version, "Tag does not match the seenzus-gateway CLI build version")
    out.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix=".build-", dir=out) as tmp:
        folder = Path(tmp) / "release"
        folder.mkdir()
        inventory = args.engine_packages.read_bytes() if args.engine_packages else None
        if args.tag and runtimes is not None:
            native_companion(out, version, args.engine_image, inventory, runtimes, key, args.tag)
            runtimes = None  # The ordinary Docker build follows unchanged.
        build(folder, version, args.engine_image, key=key, base=args.ota_base_url,
              channel=args.ota_channel or "stable", include_engine_version=args.include_engine_version,
              inventory=inventory, runtimes=runtimes)
        policy.check_artifacts(folder, version)
        if args.proof_dir:
            distribution.sign(folder, args.tag, args.engine_packages.parent, args.proof_dir, key)
            distribution.validate_local(folder, args.tag, args.proof_dir, ota_release.expected_pin())
        publish_local(out, folder)
    if args.installer_output:
        distribution.export(out / "release", "v" + version, dest, native=runtimes is not None)
    print("Verified release:", out / "release")


if __name__ == "__main__":
    main()
