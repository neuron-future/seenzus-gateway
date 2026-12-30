"""Assemble desktop runtime tar files from independently pinned, offline inputs."""
import argparse
import hashlib
import io
import json
from pathlib import Path, PurePosixPath
import re
import tarfile
import unicodedata

from appliance.oci import inspect_release
from check_compliance import require, sha
import platform_runtimes

DOMAIN = b"seenzus-gateway/desktop-runtime/v1\n"
LIMIT = 32 << 30
MAC = "darwin-arm64"
WIN = "windows-amd64"
EXTRAS = {MAC: {"lima.tar", "base.img"}, WIN: {"rootfs.tar"}}
COMMON = {"engine.oci.tar", "engine-debian-packages.tsv", "platform.json", "notices.txt"}
SHARE = "share/seenzus-gateway/"
WSL_DIRS = ("usr", "usr/local", "usr/local/share", "usr/local/share/seenzus-gateway")
WSL = (b"[automount]\nenabled=false\nmountFsTab=false\n[interop]\nenabled=false\n"
       b"appendWindowsPath=false\n[gpu]\nenabled=false\n[boot]\nsystemd=true\n")


def file_sha(path):
    require(not path.is_symlink() and path.is_file() and 0 < path.stat().st_size <= LIMIT,
            f"Missing or invalid input: {path.name}")
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def digest(value):
    return isinstance(value, str) and re.fullmatch("[0-9a-f]{64}", value)


def check_inputs(spec, target, image):
    require(target in EXTRAS and isinstance(spec, dict) and set(spec) == {"schema", "target", "engine", "files"}
            and spec["schema"] == "desktop-inputs-v1" and spec["target"] == target
            and isinstance(image, str) and re.fullmatch(r"ghcr\.io/neuron-future/seenzus-gateway-engine@sha256:[a-f0-9]{64}", image)
            and spec["engine"] == image, "Unexpected runtime input identity")
    files = spec["files"]
    require(isinstance(files, dict) and set(files) == COMMON | EXTRAS[target]
            and all(map(digest, files.values())), "Missing or invalid input digests")
    return files


def checked_path(name):
    require(name and not name.startswith("/") and not any(c in name for c in "\\:\0\r\n")
            and all(p not in ("", ".", "..") for p in name.split("/")), "Unsafe archive path")
    return name


def read_members(archive, mac, assembled=False):
    # Never extract on the builder. Reject shadowing by a link, in either order.
    members, seen = {}, set()
    total = 0
    for item in archive:
        name = item.name.removeprefix("./")
        if item.isdir() and name in (".", ""):
            continue
        checked_path(name)
        key = unicodedata.normalize("NFD", name).casefold() if mac else name
        total += item.size
        require(key not in seen and 0 <= item.size <= LIMIT and total <= LIMIT
                and not item.issparse() and item.uid >= 0 and item.gid >= 0
                and (item.type in (tarfile.REGTYPE, tarfile.AREGTYPE)
                     or item.size == 0 and (item.isdir() or not mac and item.issym())),
                "Duplicate, oversized or unsupported runtime entry")
        if item.issym():
            require(item.linkname and not any(c in item.linkname for c in "\\:\0\r\n"), "Unsafe symlink")
            depth = 0 if item.linkname.startswith("/") else name.count("/")
            for part in item.linkname.split("/"):
                depth += -1 if part == ".." else int(part not in ("", "."))
                require(depth >= 0, "Symlink escapes rootfs")
        if mac and not (assembled and name == "base.img" and item.isfile() and item.size > 0):
            require(name.split("/")[0] in ("bin", "lib", "share") and
                    (item.isdir() or "/" in name and item.size > 0), "Unexpected Lima file")
        seen.add(key)
        members[name] = item
    return members


def small(archive, members, name):
    item = members.get(name)
    require(item is not None and item.isfile() and item.uid == 0 and not item.mode & 0o022
            and 0 < item.size <= 1 << 20, f"Invalid guest file: {name}")
    return archive.extractfile(item).read()


def check_wsl(archive, members, assembled=False):
    if "etc/wsl.conf" in members:
        require(small(archive, members, "etc/wsl.conf") == WSL, "Wrong WSL policy")
    users = [line.split(b":") for line in small(archive, members, "etc/passwd").splitlines()]
    require(all(len(row) == 7 for row in users)
            and [(row[0], row[2], row[3]) for row in users if row[0] == b"gateway" or row[2] == b"1000"]
            == [(b"gateway", b"1000", b"1000")], "Expected gateway 1000:1000")
    groups = {1000}
    if "etc/group" in members:
        for line in small(archive, members, "etc/group").splitlines():
            if not line.strip() or line.lstrip().startswith(b"#"):
                continue
            fields = line.split(b":")
            require(len(fields) == 4 and fields[2].isdigit() and int(fields[2]) < 2**32 - 1
                    and b"\0" not in line, "Invalid guest group")
            if b"gateway" in (member.strip() for member in fields[3].split(b",")):
                groups.add(int(fields[2]))
    for name in WSL_DIRS:
        directory = members.get(name)
        if directory is None and not assembled:
            continue  # write_tar supplies root-owned 0755 directories.
        require(directory and directory.isdir(), f"Missing WSL directory: {name}")
        # POSIX checks only the applicable permission class, in this order.
        search = 0o100 if directory.uid == 1000 else 0o010 if directory.gid in groups else 0o001
        require(directory.mode & search, f"gateway cannot traverse {name}")
    for name in ("etc/subuid", "etc/subgid"):
        rows = [line.split(b":") for line in small(archive, members, name).splitlines()
                if line.startswith(b"gateway:")]
        require(len(rows) == 1 and len(rows[0]) == 3 and int(rows[0][1]) > 1000
                and int(rows[0][2]) >= 65536, "Missing rootless ID range")
    for exe in ("podman", "newuidmap", "newgidmap", "mount", "find", "readlink", "sha256sum", "test", "cat"):
        item = members.get("usr/bin/" + exe)
        require(item and item.isfile() and item.uid == 0 and item.mode & 1 and not item.mode & 0o022
                and item.size > 0, f"Missing guest executable: {exe}")
        if exe in ("newuidmap", "newgidmap"):
            require(item.mode & 0o4000, "Expected setuid rootless mapping helper")
        if exe == "podman":
            header = archive.extractfile(item).read(20)
            require(header[:6] == b"\x7fELF\x02\x01" and header[18:20] == b"\x3e\x00", "Expected x64 Podman")
    mount = "mnt/seenzus-engine"
    require(not any(name.startswith(mount + "/") for name in members)
            and (mount not in members or members[mount].isdir()), "Nonempty engine mount")


def check_lima(archive, members):
    exe = members.get("bin/limactl")
    require(exe and exe.isfile() and exe.mode & 0o111 and
            archive.extractfile(exe).read(8) == bytes.fromhex("cffaedfe0c000001"),
            "Expected arm64 limactl")
    require(any(name in ("share/lima/lima-guestagent.Linux-aarch64", "share/lima/lima-guestagent.Linux-aarch64.gz")
                and item.isfile()
                for name, item in members.items()), "Missing Lima arm64 guest agent")


def write_tar(dest, paths, mac):
    extras = {(SHARE if mac else "usr/local/" + SHARE) + name: paths[name] for name in COMMON}
    if mac:
        extras["base.img"] = paths["base.img"]
    with tarfile.open(paths["lima.tar" if mac else "rootfs.tar"], "r:") as source:
        members = read_members(source, mac)
        if mac:
            check_lima(source, members)
        else:
            check_wsl(source, members)
            if "etc/wsl.conf" not in members:
                extras["etc/wsl.conf"] = WSL
            for name in (*WSL_DIRS, "mnt/seenzus-engine"):
                if name not in members:
                    extras[name] = None
        names = sorted(list(members) + list(extras))

        def key(name):
            return unicodedata.normalize("NFD", name).casefold() if mac else name

        files = {key(name) for name, member in members.items() if not member.isdir()}
        files.update(key(name) for name, data in extras.items() if data is not None)
        require(len(set(map(key, names))) == len(names) and
                not any(key(str(p)) in files for name in names for p in PurePosixPath(name).parents),
                "Archive path collision")
        with tarfile.open(dest, "x:", format=tarfile.PAX_FORMAT) as output:
            for name in names:
                info = tarfile.TarInfo(name)
                if name in members:
                    member = members[name]
                    if mac and member.isdir():
                        continue
                    info.type, info.size, info.linkname = member.type, member.size, member.linkname
                    if mac:
                        info.mode = 0o755 if member.mode & 0o111 or name.startswith("bin/") else 0o644
                    else:
                        info.mode, info.uid, info.gid = member.mode, member.uid, member.gid
                    output.addfile(info, source.extractfile(member) if member.isfile() else None)
                elif extras[name] is None:
                    info.type, info.mode = tarfile.DIRTYPE, 0o755
                    output.addfile(info)
                elif isinstance(extras[name], bytes):
                    info.size = len(extras[name])
                    output.addfile(info, io.BytesIO(extras[name]))
                else:
                    info.size = extras[name].stat().st_size
                    with extras[name].open("rb") as stream:
                        output.addfile(info, stream)
                require(output.offset <= LIMIT, "Runtime exceeds 32 GiB")


def verify_payload(path, target, files):
    """Check the packaged bytes against the approved inputs, including notices."""
    mac = target == MAC
    prefix = SHARE if mac else "usr/local/" + SHARE
    embedded = {prefix + name: files[name] for name in COMMON}
    if mac:
        embedded["base.img"] = files["base.img"]
    with tarfile.open(path, "r:") as archive:
        members = read_members(archive, mac, assembled=True)
        if mac:
            check_lima(archive, members)
        else:
            check_wsl(archive, members, assembled=True)
            require("etc/wsl.conf" in members and "mnt/seenzus-engine" in members, "Incomplete WSL rootfs")
        for name, expected in embedded.items():
            item = members.get(name)
            require(item and item.isfile() and item.uid == 0 and item.mode == 0o644
                    and hashlib.file_digest(archive.extractfile(item), "sha256").hexdigest() == expected,
                    f"Wrong embedded input: {name}")
        notices = members[prefix + "notices.txt"]
        require(notices.size <= 16 << 20, "Oversized runtime notices")
        return archive.extractfile(notices).read()


def assemble(lock, expected, target, image, out):
    require(digest(expected), "Supply approved input SHA-256")
    spec = platform_runtimes.load(lock, expected)
    files = check_inputs(spec, target, image)
    paths = {name: lock.parent / name for name in files}
    for name, path in paths.items():
        require(file_sha(path) == files[name], f"Wrong input SHA-256: {name}")
    for name in ("engine-debian-packages.tsv", "platform.json", "notices.txt"):
        require(paths[name].stat().st_size <= 16 << 20, "Oversized metadata")
    require(paths["notices.txt"].read_text("utf-8").strip(), "Missing runtime notices")
    with paths["engine.oci.tar"].open("rb") as archive:
        proof = inspect_release(archive, paths["engine-debian-packages.tsv"].read_bytes(),
                                paths["platform.json"].read_bytes(), target.split("-")[1], image)
        require(proof.archive == files["engine.oci.tar"], "OCI changed during verification")
    out.mkdir(parents=True, exist_ok=False)
    payload = out / "runtime.bin"
    write_tar(payload, paths, target == MAC)
    verify_payload(payload, target, files)
    for name, path in paths.items():
        require(file_sha(path) == files[name], f"Input changed: {name}")
    record = dict(schema="desktop-runtime-v1", inputs=spec, sha256=file_sha(payload),
                  bytes=payload.stat().st_size)
    raw = (json.dumps(record, sort_keys=True, indent=2) + "\n").encode("ascii")
    with (out / "runtime-bundle.json").open("xb") as stream:
        stream.write(raw)
    return sha(raw)


def verify_bundle(path, expected, signature, public_key, target, image):
    from cryptography.exceptions import InvalidSignature
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey
    require(digest(expected) and digest(public_key) and signature is not None
            and not signature.is_symlink() and signature.is_file() and signature.stat().st_size == 64,
            "Supply approved bundle SHA-256, Ed25519 public key and detached signature")
    record = platform_runtimes.load(path, expected)
    raw = path.read_bytes()
    require(sha(raw) == expected and raw == (json.dumps(record, sort_keys=True, indent=2) + "\n").encode("ascii"),
            "Noncanonical runtime bundle")
    try:
        Ed25519PublicKey.from_public_bytes(bytes.fromhex(public_key)).verify(signature.read_bytes(), DOMAIN + raw)
    except InvalidSignature:
        raise ValueError("Invalid runtime signature") from None
    require(isinstance(record, dict) and set(record) == {"schema", "inputs", "bytes", "sha256"}
            and record["schema"] == "desktop-runtime-v1" and type(record["bytes"]) is int
            and 0 < record["bytes"] <= LIMIT and digest(record["sha256"]), "Malformed runtime bundle")
    check_inputs(record["inputs"], target, image)
    return record


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--target", choices=EXTRAS, required=True)
    parser.add_argument("--engine-image", required=True)
    parser.add_argument("--inputs", type=Path, required=True)
    parser.add_argument("--inputs-sha256", required=True)
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    print(assemble(args.inputs, args.inputs_sha256, args.target, args.engine_image, args.out))


if __name__ == "__main__":
    main()
