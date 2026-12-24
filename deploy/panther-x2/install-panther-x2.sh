#!/bin/sh
# Debian/Armbian. Use isolated Python for descriptor-relative I/O and JSON.
set -eu
umask 077
PATH=/usr/sbin:/usr/bin:/sbin:/bin:/usr/local/bin
export PATH
case "$(uname -s):$(uname -m)" in Linux:aarch64|Linux:arm64) ;; *) echo 'FAIL: Linux ARM64 required' >&2; exit 1;; esac
exec python3 -ISB - "$0" "$@" <<'PY'
import argparse, hashlib, http.client, json, os, re, secrets, signal, stat, subprocess, sys, tarfile, tempfile, time
from pathlib import Path

script = sys.argv[1]
target = "seenzus-gateway-engine:2026.12.2"
archive = "seenzus-gateway-engine-2026.12.2-arm64.tar.gz"
journal = "60-seenzus-gateway-panther-x2.conf"
journal_dir = "/etc/systemd/journald.conf.d"
parser = argparse.ArgumentParser(prog="install-panther-x2.sh", allow_abbrev=False)
mode = parser.add_mutually_exclusive_group(required=True)
mode.add_argument("--dry-run", action="store_true")
mode.add_argument("--yes", action="store_true")
parser.add_argument("--journal-mode", choices=("volatile", "persistent", "skip"), default="volatile")
source = parser.add_mutually_exclusive_group()
source.add_argument("--engine-tar")
source.add_argument("--engine-image")
source.add_argument("--firstboot-preloaded-id")
parser.add_argument("--firstboot-layers")
parser.add_argument("--firstboot-release")
parser.add_argument("--binary-path")
parser.add_argument("--sha256")
parser.add_argument("--engine-sha256")
parser.add_argument("--skip-host-tuning", action="store_true")
parser.add_argument("--uninstall", action="store_true")
parser.add_argument("--ble", action="store_true", help="Verify factory label and install the local pairing-window command")
args = parser.parse_args(sys.argv[2:])
apply = args.yes
env = dict(PATH=os.environ["PATH"], HOME="/root", SEENZUS_GATEWAY_HOME="/var/lib/seenzus-gateway", LC_ALL="C")


def check(ok, reason):
    if not ok:
        raise SystemExit("FAIL: " + reason)


def trusted(st, directory=False):
    if os.geteuid() == 0:
        sticky = directory and st.st_mode & stat.S_ISVTX
        check(st.st_uid == 0 and (sticky or not st.st_mode & 0o022), "expected protected root-owned path")


def directory(path, create=False):
    fd = os.open("/", os.O_DIRECTORY | os.O_RDONLY)
    try:
        trusted(os.fstat(fd), True)
        for part in path.split("/"):
            if not part or part == ".":
                continue
            check(part != "..", "parent traversal")
            try:
                child = os.open(part, os.O_DIRECTORY | os.O_RDONLY | os.O_NOFOLLOW, dir_fd=fd)
            except FileNotFoundError:
                if not create:
                    raise
                os.mkdir(part, 0o755, dir_fd=fd)
                child = os.open(part, os.O_DIRECTORY | os.O_RDONLY | os.O_NOFOLLOW, dir_fd=fd)
                os.fchmod(child, 0o755)
            os.close(fd)
            fd = child
            trusted(os.fstat(fd), True)
        return fd
    except BaseException:
        os.close(fd)
        raise


def regular(fd, name, host=False):
    f = os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=fd)
    try:
        st = os.fstat(f)
        check(stat.S_ISREG(st.st_mode) and st.st_nlink == 1, "expected single regular file: " + name)
        if not host:
            trusted(st)
        return os.fdopen(f, "rb")
    except BaseException:
        os.close(f)
        raise


def open_input(path):
    check(path and ".." not in path.split("/") and "\n" not in path, "unsafe input path")
    parent, name = os.path.split(os.path.abspath(path))
    fd = directory(parent)
    try:
        return regular(fd, name)
    finally:
        os.close(fd)


def copy_verified(path, dst, explicit):
    expected = explicit
    if expected is None:
        name = os.path.basename(path)
        check(name in sums, "missing SHA-256 entry for " + name)
        expected = sums[name]
    check(re.fullmatch("[0-9a-fA-F]{64}", expected), "invalid SHA-256")
    digest = hashlib.sha256()
    with open_input(path) as src, open(dst, "xb") as out:
        while block := src.read(1024 * 1024):
            digest.update(block)
            out.write(block)
    check(digest.hexdigest() == expected.lower(), "SHA-256 mismatch: " + os.path.basename(path))


def run(*cmd, timeout=60):
    return subprocess.check_output(cmd, env=env, timeout=timeout, stderr=subprocess.DEVNULL).decode().strip()


def inspect(ref):
    image, = json.loads(run("docker", "image", "inspect", ref))
    check((image["Os"], image["Architecture"]) == ("linux", "arm64"), "expected linux/arm64: " + ref)
    return image


def present(ref):
    return bool(run("docker", "image", "ls", "--quiet", ref))


def engine_payload(path):
    # The builder emits a single legacy Docker manifest. No alternate
    # index, foreign tags, links or paths are allowed through docker load.
    with tarfile.open(path, "r:gz") as tar:
        names = set()
        for item in tar:
            check(item.isfile() and item.name not in names, "unsafe engine tar member")
            names.add(item.name)
        def metadata(name):
            check(tar.getmember(name).size <= 4 * 1024 * 1024, "oversize metadata")
            return tar.extractfile(name).read()
        def unique(pairs):
            keys = {key.casefold() for key, _ in pairs}
            check(len(keys) == len(pairs), "duplicate engine manifest key")
            return dict(pairs)

        records = json.loads(metadata("manifest.json"), object_pairs_hook=unique)
        check(isinstance(records, list) and len(records) == 1, "expected single engine record")
        record = records[0]
        check(isinstance(record, dict) and set(record) == {"Config", "RepoTags", "Layers"},
              "unexpected engine manifest keys")
        name = record["Config"]
        raw = metadata(name)
        code = hashlib.sha256(raw).hexdigest()
        stage = "seenzus-gateway-panther-stage:" + code
        data = json.loads(raw)
        check(name == code + ".json" and record["RepoTags"] == [stage], "invalid load tag or config")
        check((data["os"], data["architecture"]) == ("linux", "arm64"), "expected linux/arm64 engine")
        ids = data["rootfs"]["diff_ids"]
        check(ids and all(re.fullmatch("sha256:[0-9a-f]{64}", v) for v in ids), "invalid layer IDs")
        layers = [v[7:] + "/layer.tar" for v in ids]
        check(record["Layers"] == layers and names == {name, "manifest.json", *layers}, "unexpected engine content")
        return stage, ids


def install_engine():
    run("docker", "info")
    run("docker", "compose", "version")
    if args.firstboot_preloaded_id:
        pin = args.firstboot_release
        for ref in ([target, pin] if pin else [target]):
            loaded = inspect(ref)
            check(loaded["Id"] == args.firstboot_preloaded_id and
                  loaded["RootFS"]["Layers"] == args.firstboot_layers.split(","),
                  "preloaded engine changed")
            if pin:
                check(isinstance(loaded.get("RepoDigests"), list) and
                      pin in loaded["RepoDigests"], "preloaded digest changed")
        if pin:
            env["SEENZUS_GATEWAY_INSTALL_ENGINE"] = pin
        return
    if present(target):
        inspect(target)
    if args.engine_image:
        # The light kit has no build-host inventory. Match this digest against
        # engine-debian-packages.tsv in the public release for source downloads.
        ref = args.engine_image
        print("Match", ref, "at https://github.com/neuron-future/seenzus-gateway-releases/releases")
        run("docker", "pull", "--platform", "linux/arm64", ref, timeout=1800)
        loaded = inspect(ref)
        check(ref in loaded["RepoDigests"], "engine digest mismatch")
    else:
        ref, ids = staged
        check(not present(ref), "staging tag already exists; inspect before removing: " + ref)
        run("docker", "load", "-i", work + "/engine", timeout=1800)
        loaded = inspect(ref)
        check(loaded["RootFS"]["Layers"] == ids, "imported layers mismatch")
    run("docker", "image", "tag", ref, target)
    check(inspect(target)["Id"] == loaded["Id"], "target image mismatch")
    if not args.engine_image:
        run("docker", "image", "rm", "--no-prune", ref)


def atomic(fd, name, content, replace=False):
    tmp = ".seenzus-gateway-" + secrets.token_hex(16)
    f = os.open(tmp, os.O_WRONLY | os.O_EXCL | os.O_CREAT | os.O_NOFOLLOW, 0o600, dir_fd=fd)
    try:
        with os.fdopen(f, "wb") as out:
            out.write(content)
            out.flush()
            os.fchmod(f, 0o644)
            os.fsync(f)
            created = os.fstat(f)
        if replace:
            os.replace(tmp, name, src_dir_fd=fd, dst_dir_fd=fd)
        else:
            os.link(tmp, name, src_dir_fd=fd, dst_dir_fd=fd, follow_symlinks=False)
    finally:
        try:
            os.unlink(tmp, dir_fd=fd)
        except FileNotFoundError:
            pass
    os.fsync(fd)
    return created


def reload_unit(name):
    try:
        run("systemctl", "reload", name)
    except (OSError, subprocess.SubprocessError):
        print("WARN: reload unavailable; schedule a maintenance restart for", name)


class UnverifiedStart(Exception):
    pass


def conflicting_flags(argv):
    names = {arg.partition("=")[0] for arg in argv[1:]}
    return names & {"--log-driver", "--log-opt", "--live-restore", "--config-file"}


def static_docker_flags(properties):
    # systemctl may show the literal EnvironmentFile placeholder rather
    # than the arguments dockerd will receive at its next start.
    states, reloads, commands = [], [], []
    for line in properties.splitlines():
        key, sep, value = line.partition("=")
        if not sep or key not in ("LoadState", "NeedDaemonReload", "ExecStart"):
            raise UnverifiedStart("unrecognized docker.service properties")
        if key == "LoadState":
            states.append(value)
        elif key == "NeedDaemonReload":
            reloads.append(value)
        else:
            commands.append(value.strip())
    if states != ["loaded"] or not commands:
        raise UnverifiedStart("docker.service not loaded or missing ExecStart")

    # The seenzus-gateway installation reloads systemd later. Only trust the loaded
    # command when it also represents the unit currently on disk.
    if reloads != ["no"]:
        raise UnverifiedStart("docker.service NeedDaemonReload must be no; verify the unit and drop-ins")

    flags = set()
    for command in commands:
        if "$" in command:
            raise UnverifiedStart("dynamic docker.service ExecStart")
        # Accept only a direct command or the systemctl path/argv record.
        # Unknown quoting, escapes, extra records or fields are ambiguous.
        path = None
        if command.startswith("{"):
            record = re.fullmatch(
                r"\{\s*path=([^\s;{}]+)\s*;\s*argv\[\]=([^;{}]+)"
                r"(?:;\s*(?:ignore_errors|start_time|stop_time|pid|code|status)=[^;{}]*)*\}", command)
            if not record:
                raise UnverifiedStart("unrecognized docker.service ExecStart record")
            path, command = record.groups()
        argv = command.split()
        if not argv or not all(re.fullmatch(r"[-a-zA-Z0-9_./:=+@,]+", arg) for arg in argv):
            raise UnverifiedStart("empty or unverifiable docker.service ExecStart")
        if ((path is not None and path != argv[0]) or not os.path.isabs(argv[0])
                or os.path.basename(argv[0]) != "dockerd"):
            raise UnverifiedStart("docker.service ExecStart is not direct dockerd")
        flags.update(conflicting_flags(argv))
    return flags


def docker_flags():
    # Never print command lines or read environment files.
    properties = run("systemctl", "show", "-p", "LoadState,NeedDaemonReload,ExecStart", "docker.service")
    flags = static_docker_flags(properties)
    for proc in Path("/proc").glob("[0-9]*/cmdline"):
        try:
            argv = proc.read_bytes().split(b"\0")
        except (FileNotFoundError, ProcessLookupError, PermissionError):
            continue
        if os.path.basename(argv[0]) == b"dockerd":
            flags.update(conflicting_flags([os.fsdecode(arg) for arg in argv]))
    return flags


def docker_defaults(fd):
    name = "daemon.json"
    data = b'{"log-driver":"json-file","log-opts":{"max-size":"10m","max-file":"3"},"live-restore":true}\n'

    def skip(reason):
        print("WARN:", reason, "skipping daemon.json; recommended settings:", data.decode().strip())

    try:
        flags = docker_flags()
    except UnverifiedStart as error:
        return skip(str(error))
    except (OSError, subprocess.SubprocessError, ValueError):
        return skip("cannot inspect docker.service or running dockerd arguments")
    if flags:
        return skip("conflicting dockerd arguments " + ", ".join(sorted(flags)))
    created = atomic(fd, name, data)
    try:
        run("dockerd", "--validate", "--config-file=/etc/docker/daemon.json")
        run("systemctl", "reload", "docker.service")
    except BaseException:
        # Never delete a replacement or an independently edited file.
        with regular(fd, name, host=True) as f:
            check(os.path.samestat(created, os.fstat(f.fileno())) and f.read(len(data) + 1) == data,
                  "daemon.json changed during reload; inspect manually")
        os.unlink(name, dir_fd=fd)
        os.fsync(fd)
        raise SystemExit("FAIL: Docker validation or reload failed; removed new daemon.json")


def configure():
    if args.skip_host_tuning:
        return
    if args.journal_mode != "skip":
        values = {
            "volatile": b"Storage=volatile\nRuntimeMaxUse=64M\n",
            "persistent": b"Storage=persistent\nSystemMaxUse=64M\nRuntimeMaxUse=32M\nSyncIntervalSec=10m\n",
        }
        owned = {k: b"# Managed by seenzus-gateway Panther X2 v1\n[Journal]\n" + v for k, v in values.items()}
        try:
            fd = directory(journal_dir, create=not args.uninstall)
        except FileNotFoundError:
            return
        try:
            old = None
            try:
                with regular(fd, journal) as f:
                    old = f.read(4096)
                    check(old in owned.values(), "journal configuration is not managed or has changed")
            except FileNotFoundError:
                pass
            desired = None if args.uninstall else owned[args.journal_mode]
            if old != desired:
                if desired is None:
                    os.unlink(journal, dir_fd=fd)
                    os.fsync(fd)
                else:
                    atomic(fd, journal, desired, old is not None)
                reload_unit("systemd-journald.service")
        finally:
            os.close(fd)
    if args.uninstall:
        return
    fd = directory("/etc/docker", create=True)
    try:
        try:
            with regular(fd, "daemon.json", host=True):
                print("WARN: preserving daemon.json; recommend log-opts max-size=10m max-file=3 and live-restore=true")
        except FileNotFoundError:
            docker_defaults(fd)
    finally:
        os.close(fd)


ble_unit = b"""[Unit]
Description=Request a limited seenzus-gateway pairing window
Requisite=seenzus-gateway.service
Requires=bluetooth.service NetworkManager.service
After=seenzus-gateway.service bluetooth.service NetworkManager.service
ConditionPathExists=/etc/seenzus-gateway-panther.json

[Service]
Type=oneshot
UMask=0077
NoNewPrivileges=yes
ExecStart=/usr/bin/touch -- /run/seenzus-gateway-panther-open
"""


def configure_ble():
    check(os.geteuid() == 0, "--ble requires root to verify label permissions")
    with open_input("/etc/seenzus-gateway-panther.json") as f:
        st = os.fstat(f.fileno())
        check(st.st_uid == 0 and stat.S_IMODE(st.st_mode) == 0o600 and st.st_size <= 512,
              "factory label requires root:root mode 0600, at most 512 bytes")
        try:
            label = json.loads(f.read(513))
            check(isinstance(label, dict)
                  and re.fullmatch(r"[A-Za-z0-9_-]{1,40}", label.get("sn", ""))
                  and re.fullmatch("[0-9a-f]{64}", label.get("pair_key", ""))
                  and label.get("environment") in ("cn", "global"), "invalid factory label")
        except (TypeError, ValueError, UnicodeError):
            raise SystemExit("FAIL: invalid factory label") from None
    for service in ("bluetooth.service", "NetworkManager.service"):
        check(run("systemctl", "is-active", service).strip() == "active", "inactive " + service)
    fd = directory("/etc/systemd/system")
    name = "seenzus-gateway-panther-open.service"
    try:
        try:
            with regular(fd, name) as prior:
                check(prior.read(len(ble_unit) + 1) == ble_unit, "preserving existing " + name)
        except FileNotFoundError:
            if apply:
                atomic(fd, name, ble_unit)
    finally:
        os.close(fd)
    if apply:
        run("systemctl", "daemon-reload")
    print("BLE prerequisites checked. Pairing command:", name)


def main():
    check(not apply or os.geteuid() == 0, "--yes requires root")
    with open_input(script):
        pass
    if args.uninstall:
        if apply:
            configure()
        print("Journal cleanup only. To remove the system service: sudo /usr/local/bin/seenzus-gateway uninstall --scope system --yes")
        return
    kit = os.path.dirname(os.path.abspath(script))
    if kit.endswith("/deploy/panther-x2"):
        kit = os.path.dirname(os.path.dirname(kit))
    binary = os.path.join(kit, "seenzus-gateway") if args.binary_path is None else args.binary_path
    tar = os.path.join(kit, archive) if args.engine_tar is None else args.engine_tar
    if args.engine_image is not None:
        check(re.fullmatch(r"ghcr\.io/[a-z0-9_-]+/seenzus-gateway-engine@sha256:[a-f0-9]{64}", args.engine_image)
              and args.engine_sha256 is None, "expected immutable GHCR engine digest")
    global sums, staged
    sums = {}
    if args.sha256 is None or (not args.engine_image and not args.firstboot_preloaded_id
                               and args.engine_sha256 is None):
        with open_input(os.path.join(kit, "SHA256SUMS.txt")) as f:
            raw = f.read(65537)
        check(len(raw) <= 65536, "oversize checksum list")
        for line in raw.decode("ascii").splitlines():
            match = re.fullmatch(r"([0-9a-f]{64})  ([a-zA-Z0-9_./-]+)", line)
            check(match and match[2] not in sums, "invalid or duplicate checksum entry")
            sums[match[2]] = match[1]
    exe = work + "/seenzus-gateway"
    copy_verified(binary, exe, args.sha256)
    with open(exe, "rb") as f:
        header = f.read(20)
    check(header[:6] == b"\x7fELF\x02\x01" and header[18:20] == b"\xb7\x00", "expected AArch64 ELF")
    os.chmod(exe, 0o700)
    if not args.engine_image and not args.firstboot_preloaded_id:
        copy_verified(tar, work + "/engine", args.engine_sha256)
        staged = engine_payload(work + "/engine")
        # The offline builder uses the same immutable image ID for both files.
        if "engine-debian-packages.tsv" in sums:
            copy_verified(os.path.join(kit, "engine-debian-packages.tsv"), work + "/packages", None)
    if args.ble:
        configure_ble()
    if not apply:
        print("Validated", "online digest" if args.engine_image else "offline engine", "and AArch64 binary")
        print(run(exe, "install", "--scope", "system", "--dry-run"))
        return
    install_engine()
    configure()
    print(run(exe, "install", "--scope", "system", "--yes", timeout=600))
    deadline = time.monotonic() + 420
    while time.monotonic() < deadline:
        conn = http.client.HTTPConnection("127.0.0.1", 9792, timeout=5)
        try:
            conn.request("GET", "/")
            res = conn.getresponse()
            if res.status == 200 and b"<title>seenzus-gateway" in res.read(1048576):
                status = json.loads(run(exe, "status", "--target", "local", "--json", timeout=10))
                if status["ok"] and status["data"]["engine"]["managed"] is True:
                    break
        except (OSError, http.client.HTTPException, subprocess.SubprocessError):
            pass
        finally:
            conn.close()
        time.sleep(3)
    else:
        raise SystemExit("FAIL: seenzus-gateway dashboard or managed engine not ready")
    for label, pattern in (("AP6212A", "/lib/firmware/brcm/brcmfmac43430*"), ("ZRAM", "/sys/block/zram*")):
        print(label, "detected" if list(Path("/").glob(pattern[1:])) else "check hardware and firmware")
    try:
        print("avahi-daemon", run("systemctl", "is-active", "avahi-daemon"))
    except (OSError, subprocess.SubprocessError):
        print("WARN: check avahi-daemon for local discovery")
    print("eMMC free GiB:", round(__import__("shutil").disk_usage("/var/lib/seenzus-gateway").free / 2**30, 2))
    print("PASS: use an SSH tunnel to 127.0.0.1:9792 for LAN access; see docs/PANTHER_X2.md")


def interrupted(signum, frame):
    # A second termination request must not interrupt cleanup.
    for sig in (signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, signal.SIG_IGN)
    raise SystemExit(128 + signum)


signal.signal(signal.SIGTERM, interrupted)
signal.signal(signal.SIGHUP, interrupted)
try:
    # Validate every component, including /, before creating any files.
    parent = "/tmp"
    if any(v is not None for v in (args.firstboot_preloaded_id, args.firstboot_layers,
                                   args.firstboot_release)):
        check(apply and not args.uninstall and not args.ble and args.sha256 and args.binary_path
              and re.fullmatch("sha256:[0-9a-f]{64}", args.firstboot_preloaded_id or "")
              and re.fullmatch("sha256:[0-9a-f]{64}(,sha256:[0-9a-f]{64})*", args.firstboot_layers or ""),
              "invalid firstboot request")
        if args.firstboot_release is not None:
            check(args.firstboot_release == "ghcr.io/neuron-future/seenzus-gateway-engine@" +
                  args.firstboot_preloaded_id, "invalid firstboot release")
        parent = "/var/lib/seenzus-firstboot/stage"
        fd = directory(parent)
        st = os.fstat(fd)
        os.close(fd)
        check(st.st_uid == st.st_gid == 0 and stat.S_IMODE(st.st_mode) == 0o700,
              "unsafe firstboot stage")
    os.close(directory(parent))
    with tempfile.TemporaryDirectory(prefix="seenzus-gateway-panther.", dir=parent) as work:
        fd = directory(work)
        st = os.fstat(fd)
        os.close(fd)
        check(st.st_uid == os.geteuid() and stat.S_IMODE(st.st_mode) == 0o700, "unsafe work directory")
        if not apply:
            env["HOME"] = work
        main()
except (OSError, subprocess.SubprocessError, ValueError, KeyError, TypeError, tarfile.TarError) as error:
    sys.exit("FAIL: " + str(error))
PY
