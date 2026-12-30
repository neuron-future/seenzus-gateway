"""Build unsigned desktop installers locally. Never run an installer or publish."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import plistlib
import re
import shutil
import subprocess
import tempfile
from zipfile import ZIP_DEFLATED, ZipFile, ZipInfo

import check_compliance as policy
import desktop_runtime
import platform_runtimes
from release import add_file

BACKENDS = {"windows-amd64": "wsl2", "darwin-arm64": "lima-vz"}
TARGETS = tuple(BACKENDS)
APP = "seenzus Gateway Installer.app/Contents/"
MAC = APP + "MacOS/SeenzusGatewaySetup"
WIN = "SeenzusGatewaySetup.exe"
REPOSITORY = "ghcr.io/neuron-future/seenzus-gateway-engine"
# Multi-platform index from the 0.3.4 internal candidate. Fail closed on
# version changes until a new release input is explicitly selected.
DEFAULT_ENGINE = {("0.3.4", "2026.12.2"): REPOSITORY +
                  "@sha256:9a6ace7c0d58927a37b0f7992b10b589129174c69c5b016186c4a736dd554fbe"}


def engine_image(version, supplied):
    ref = DEFAULT_ENGINE.get((version, policy.ENGINE)) if supplied is None else supplied
    policy.require(isinstance(ref, str) and re.fullmatch(re.escape(REPOSITORY) + r"@sha256:[0-9a-f]{64}", ref),
                   "Supply --engine-image with an immutable gateway engine digest")
    return ref


def check_programs(data, gateway, raw, ref, entry=None, archive=None):
    before, embedded, after = data.partition(gateway)
    policy.require(embedded and raw in data, "Missing or modified gateway or manifest")
    pins = [ref]
    if archive:
        pins.append(archive)
    if entry:
        pins.extend([entry["sha256"], str(entry["bytes"])])
        if entry["sources"]:
            pins.append(",".join(entry["sources"]))
    for value in pins:
        pin = value.encode("ascii") + b"\0"
        policy.require(pin in gateway and (pin in before or pin in after),
                       "Missing release metadata in the gateway or graphical launcher")


def file_sha(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def runtime_spec(spec, sidecar, target, ref):
    if spec is None:
        policy.require(sidecar is None, "Supply immutable metadata for the offline runtime")
        return None
    policy.require(type(spec) is dict and set(spec) == {"backend", "size", "sha256", "sources"},
                   "Unexpected runtime fields")
    name, size, digest, sources = (spec[k] for k in ("backend", "size", "sha256", "sources"))
    policy.require(name == BACKENDS[target], "Runtime backend does not match this target")
    policy.require(type(size) is int and 0 < size <= 32 << 30 and isinstance(digest, str)
                   and re.fullmatch("[0-9a-f]{64}", digest), "Invalid runtime pin")
    policy.require(type(sources) is list and bool(sources) == (sidecar is None),
                   "Select HTTPS mirrors or one offline file")
    if sources:
        platform_runtimes.validate({target: runtime_entry(spec)}, [target], ref)
    if sidecar is not None:
        policy.require(not sidecar.is_symlink() and sidecar.is_file() and sidecar.stat().st_size == size and file_sha(sidecar) == digest,
                       "Wrong offline runtime")
    return dict(spec, offline=sidecar is not None)


def runtime_entry(spec):
    return {"sha256": spec["sha256"], "bytes": spec["size"], "sources": spec["sources"]}


def manifest_spec(path, expected, target, ref, sidecar):
    policy.require(expected, "Supply the approved --runtime-manifest-sha256")
    records = platform_runtimes.load(path, expected)
    targets = [target] if isinstance(records, dict) and set(records) == {target} else policy.TARGETS
    record = platform_runtimes.validate(records, targets, ref)[target]
    return runtime_spec(dict(backend=BACKENDS[target], size=record["bytes"], sha256=record["sha256"],
                             sources=[] if sidecar else record["sources"]), sidecar, target, ref)


def plist(version):
    return plistlib.dumps(dict(CFBundleExecutable="SeenzusGatewaySetup",
                               CFBundleDisplayName="seenzus Gateway Installer",
                               CFBundleName="seenzus Gateway Installer",
                               CFBundleIdentifier="ai.seenzus.gateway.installer",
                               CFBundlePackageType="APPL", CFBundleInfoDictionaryVersion="6.0",
                               CFBundleShortVersionString=version, CFBundleVersion=version,
                               LSUIElement=True,
                               NSLocalNetworkUsageDescription="仅在你允许后访问本地网络以发现和连接设备。"))


def compile_package(temp, target, spec, version, image=None, archive=None):
    system, arch = target.split("-")
    env = dict(os.environ, GOOS=system, GOARCH=arch, CGO_ENABLED="0", GOFLAGS="")
    ref = engine_image(version, image)
    common = f"-s -w -X github.com/neuron-future/seenzus-gateway/internal/engine.ReleaseEngine={ref}"
    entry = runtime_entry(spec) if spec else None
    if entry:
        common += platform_runtimes.flags(entry)
    if archive is not None:
        policy.require(entry and spec["offline"] and desktop_runtime.digest(archive), "Invalid engine archive")
        common += f" -X github.com/neuron-future/seenzus-gateway/internal/engine.ReleaseEngineArchive={archive}"
    flags = (f"{common} -buildid=seenzus-gateway-v{version}-{target} "
             f"-X github.com/neuron-future/seenzus-gateway/internal/config.BuildVersion={version}")

    def build(source, output, ldflags):
        subprocess.run(["go", "build", "-trimpath", "-buildvcs=false", "-mod=readonly",
                        "-ldflags", ldflags, "-o", output, source],
                       cwd=policy.ROOT, check=True, env=env, stdin=subprocess.DEVNULL)

    build("./cmd/seenzus-gateway", temp / "gateway.bin", flags)
    gateway = (temp / "gateway.bin").read_bytes()
    policy.check_embedded(gateway)
    manifest = dict(target=target, gateway=policy.sha(gateway), runtime=spec)
    raw = json.dumps(manifest, sort_keys=True).encode()
    (temp / "package.json").write_bytes(raw)
    (temp / "main.go").write_bytes((policy.ROOT / "scripts/desktop/main.go.in").read_bytes())
    build(temp / "main.go", temp / "setup", common + (" -H=windowsgui" if system == "windows" else ""))
    data = (temp / "setup").read_bytes()
    check_programs(data, gateway, raw, ref, entry, archive)
    if system == "windows":
        pe = int.from_bytes(data[60:64], "little")
        policy.require(data[:2] == b"MZ" and data[pe:pe+6] == b"PE\0\0\x64\x86"
                       and data[pe+92:pe+94] == b"\x02\0", "Expected an x64 Windows GUI")
    else:
        policy.require(data[:8] == bytes.fromhex("cffaedfe0c000001"), "Expected an arm64 Mach-O")
    return data


def package(out, target, version, data, sidecar=None, pin=None, notices=None):
    mac = target == "darwin-arm64"
    name = f"seenzus-gateway-{version}-{target}-setup"
    exe = MAC if mac else WIN
    files = {exe: data}
    if mac:
        files[APP + "Info.plist"] = plist(version)
    for legal in policy.LEGAL:
        files[legal] = (policy.ROOT / legal).read_bytes()
    if notices is not None:
        files["RUNTIME_NOTICES.txt"] = notices
    sums = {k: policy.sha(v) for k, v in files.items()}
    runtime = (APP + "Resources/" if mac else "") + "runtime.bin"
    if sidecar is not None:
        sums[runtime] = pin
    checksum_data = "".join(f"{v}  {k}\n" for k, v in sums.items()).encode()
    sums["SHA256SUMS.txt"] = policy.sha(checksum_data)
    archive = out / (name + ".zip")
    with ZipFile(archive, "x") as z:
        for path, contents in files.items():
            add_file(z, path, contents, executable=path == exe)
        if sidecar is not None:
            info = ZipInfo(runtime)
            info.compress_type = ZIP_DEFLATED
            info.external_attr = 0o100644 << 16
            with sidecar.open("rb") as source, z.open(info, "w", force_zip64=True) as dest:
                shutil.copyfileobj(source, dest, 1024 * 1024)
        add_file(z, "SHA256SUMS.txt", checksum_data)
    with ZipFile(archive) as z:
        policy.require(z.namelist() == list(sums) and z.getinfo(exe).external_attr >> 16 == 0o100755,
                       "Archive check failed")
        for k, expected in sums.items():
            with z.open(k) as stream:
                policy.require(hashlib.file_digest(stream, "sha256").hexdigest() == expected,
                               f"Archive content changed: {k}")
    checksum = archive.with_suffix(".zip.sha256")
    with checksum.open("xb") as stream:
        stream.write(f"{file_sha(archive)}  {archive.name}\n".encode())
    verify(archive)
    return archive


def verify(path):
    expected = f"{file_sha(path)}  {path.name}\n".encode()
    policy.require(path.with_suffix(".zip.sha256").read_bytes() == expected, "Archive SHA-256 mismatch")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--target", choices=TARGETS, required=True)
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--engine-image", help="Trusted GHCR multi-platform image pinned by SHA-256")
    inputs = parser.add_mutually_exclusive_group()
    inputs.add_argument("--runtime", type=Path, help="Trusted single-target desktop runtime JSON")
    inputs.add_argument("--runtime-manifest", type=Path, help="Approved native release or target manifest")
    inputs.add_argument("--runtime-bundle", type=Path, help="Signed desktop-runtime-v1 manifest")
    parser.add_argument("--runtime-signature", type=Path, help="Detached 64-byte Ed25519 signature")
    parser.add_argument("--runtime-public-key", help="Independently approved Ed25519 public key in hex")
    parser.add_argument("--runtime-manifest-sha256", help="Independently approved SHA-256 for that manifest")
    parser.add_argument("--offline", type=Path, help="Verified runtime file instead of HTTPS sources")
    args = parser.parse_args()
    version = policy.version()
    ref = engine_image(version, args.engine_image)
    sidecar = args.offline
    archive = None
    notices = None
    if args.runtime_manifest or args.runtime or args.runtime_bundle:
        policy.require(args.engine_image, "Supply the approved --engine-image for the native runtime")
    if not args.runtime_bundle:
        policy.require(args.runtime_signature is None and args.runtime_public_key is None, "Missing --runtime-bundle")
    if args.runtime_bundle:
        policy.require(sidecar is not None, "Supply --offline runtime.bin for the signed bundle")
        record = desktop_runtime.verify_bundle(args.runtime_bundle, args.runtime_manifest_sha256,
                                               args.runtime_signature, args.runtime_public_key, args.target, ref)
        archive = record["inputs"]["files"]["engine.oci.tar"]
        spec = runtime_spec(dict(backend=BACKENDS[args.target], size=record["bytes"],
                                 sha256=record["sha256"], sources=[]), sidecar, args.target, ref)
        notices = desktop_runtime.verify_payload(sidecar, args.target, record["inputs"]["files"])
    elif args.runtime_manifest:
        spec = manifest_spec(args.runtime_manifest, args.runtime_manifest_sha256, args.target, ref, sidecar)
    else:
        policy.require(args.runtime_manifest_sha256 is None, "Missing --runtime-manifest")
        raw = platform_runtimes.load(args.runtime) if args.runtime else None
        policy.require(not args.runtime or raw is not None, "Missing runtime record")
        spec = runtime_spec(raw, sidecar, args.target, ref)
    args.out.mkdir(parents=True, exist_ok=True)
    work = policy.ROOT / "output"
    work.mkdir(exist_ok=True)
    with tempfile.TemporaryDirectory(dir=work, prefix="desktop-build-") as tmp:
        data = compile_package(Path(tmp), args.target, spec, version, ref, archive)
        path = package(args.out, args.target, version, data, sidecar, spec["sha256"] if sidecar else None, notices)
        print(path, file_sha(path), ref)


if __name__ == "__main__":
    main()
