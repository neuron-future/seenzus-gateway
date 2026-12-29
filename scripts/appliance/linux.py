"""Linux firstboot. Only the image builder provides policy, never CLI arguments."""
from contextlib import closing
from dataclasses import asdict
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import socket
import sqlite3
import stat
import subprocess
import tempfile
import time

from . import firstboot as boot, gpt, payload
from .gpt import require
from .journal import BootJournal
from .linux_disk import LinuxDisk
from .linux_storage import DOCKER, DOCKER_SOCKET, storage_root
from .panther import PantherKit

STATE = Path("/var/lib/seenzus-firstboot")
DONE = Path("/etc/seenzus-firstboot/complete")
KIT = Path("/opt/seenzus")
DATA = Path("/var/lib/seenzus-gateway")
EXE = Path("/usr/local/bin/seenzus-gateway")
UNIT = Path("/etc/systemd/system/seenzus-gateway.service")
PROFILE = Path("/etc/seenzus-firstboot/verified.json")
HANDOFF = Path("/run/seenzus-verified.json")
RECEIPT = Path("/run/seenzus-growth")
INSTALLER = KIT / "deploy/panther-x2/install-panther-x2.sh"
SSH = ("ssh.service", "sshd.service", "ssh.socket")
PATH = "/usr/sbin:/usr/bin:/sbin:/bin"


def run(*args, pin=None):
    env = dict(PATH=PATH, HOME="/root", LC_ALL="C", DOCKER_HOST="unix://" + DOCKER_SOCKET.as_posix(),
               SEENZUS_GATEWAY_HOME=str(DATA))
    if pin:
        env.update(SEENZUS_GATEWAY_INSTALL_ENGINE=pin, TMPDIR=boot.STAGE)
    result = subprocess.run(args, env=env, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                            stderr=subprocess.DEVNULL, text=True, timeout=1800, check=True)
    return result.stdout


def protected(path, directory=False):
    for parent in reversed(path.parents):
        st = parent.lstat()
        require(stat.S_ISDIR(st.st_mode) and not st.st_uid and not st.st_mode & 0o022,
                "unprotected parent")
    st = path.lstat()
    require(st.st_uid == 0 and not st.st_mode & 0o022 and
            (stat.S_ISDIR(st.st_mode) if directory else
             stat.S_ISREG(st.st_mode) and st.st_nlink == 1), "unsafe path")
    return st


def checksum(path):
    protected(path)
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def persist(path, value):
    protected(path.parent, True)
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as f:
        f.write(value if isinstance(value, bytes) else (value + "\n").encode("ascii"))
        f.flush()
        os.fsync(f.fileno())
    os.replace(f.name, path)
    fd = os.open(path.parent, os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def encode_profile(image, installer, unit):
    """Called by the trusted provisioner after verification, never by a running guest."""
    require(isinstance(image, payload.Verified) and image.engine.release, "verified OCI required")
    payload.lock(image.board)
    doc = asdict(image)
    for name in ("mbr", "guid", "table"):
        doc["layout"][name] = doc["layout"][name].hex()
    return payload.canonical(dict(doc, installer=installer, unit=unit))


def profile(early):
    # No image can contain its own final raw hash. Pass the trusted initrd
    # profile across switch-root, without reading policy from the installed kit.
    source = PROFILE if early else HANDOFF
    protected(source)
    raw = source.read_bytes()
    anchor = Path("/etc/seenzus-firstboot/profile.sha256") if early else RECEIPT
    protected(anchor)
    require(payload.digest(raw) == anchor.read_text().strip(), "profile mismatch")
    doc = json.loads(raw, object_pairs_hook=payload.unique)
    b = doc["board"]
    board = payload.lock(payload.Board(**dict(b, compatible=tuple(b["compatible"]))))
    arch = {"aarch64": "arm64", "x86_64": "amd64"}[platform.machine()]
    require(board.arch == arch and doc["engine"]["release"], "native OCI release required")
    layout = doc["layout"]
    require(layout["sector"] == board.sector, "sector mismatch")
    disk = gpt.Layout(board.sector, layout["count"], bytes.fromhex(layout["mbr"]),
                      bytes.fromhex(layout["guid"]), bytes.fromhex(layout["table"]), layout["first"])
    engine = payload.Engine(**dict(doc["engine"], layers=tuple(doc["engine"]["layers"])))
    image = payload.Verified(board, disk, doc["raw_hash"], doc["proof"], engine, doc["binary"])
    require(encode_profile(image, doc["installer"], doc["unit"]) == raw, "profile schema")
    require(all(re.fullmatch("[0-9a-f]{64}", value) for value in
                (image.raw_hash, image.proof, image.binary, doc["installer"], doc["unit"])),
            "invalid proof fields")
    if arch == "arm64":
        compatible = Path("/proc/device-tree/compatible").read_bytes().rstrip(b"\0")
        require(tuple(compatible.decode().split("\0")) == board.compatible, "wrong board")
    return image, doc["installer"], doc["unit"], payload.digest(raw)


class LinuxHost(PantherKit):
    def __init__(self, disk, image, installer, unit, execute=run):
        super().__init__(execute, image.board.arch)
        self.disk = disk
        self.image = image
        self.installer = installer
        self.unit = unit
        self.started = False

    def geometry(self):
        return self.disk.geometry()

    def ext4(self):
        return self.disk.ext4()

    def mount_root(self):
        self.disk.mount_root()

    def offline(self):
        # Installer OS leaves physical interfaces down through completion.
        links = json.loads(self.run("ip", "-j", "-d", "link"))
        bridges = {link["ifname"] for link in links
                   if link.get("linkinfo", {}).get("info_kind") == "bridge" and
                   re.fullmatch("docker0|br-[0-9a-f]{12}", link["ifname"])}
        return bool(links) and all(
            "UP" not in link["flags"] or link["ifname"] == "lo" or link["ifname"] in bridges
            or (link.get("master") in bridges and link.get("linkinfo", {}).get("info_kind") == "veth")
            for link in links)

    def verify_seed(self, image):
        require(image == self.image and checksum(KIT / "seenzus-gateway") == image.binary and
                checksum(INSTALLER) == self.installer, "changed kit")
        for name in ("engine.oci.tar", "engine-debian-packages.tsv", "platform.json"):
            protected(KIT / name)
        with (KIT / "engine.oci.tar").open("rb") as archive:
            return payload.inspect_engine(archive, (KIT / "engine-debian-packages.tsv").read_bytes(),
                                          (KIT / "platform.json").read_bytes(), self.arch,
                                          image.engine.release) == image.engine

    def ssh_disabled(self):
        return all((Path("/etc/systemd/system") / name).readlink() == Path("/dev/null")
                   and self.run("systemctl", "show", "-p", "ActiveState", "--value", name).strip()
                   == "inactive" for name in SSH)

    def machine_id(self):
        path = Path("/etc/machine-id")
        protected(path)
        require(not path.is_mount(), "transient machine-id")
        return path.read_text().strip()

    def create_machine_id(self, machine):
        persist(Path("/etc/machine-id"), machine)

    def hostname(self):
        name = Path("/etc/hostname").read_text().strip()
        require(socket.gethostname() == name, "transient hostname")
        return name

    def ensure_identity(self, name):
        path = Path("/etc/hostname")
        if not path.exists():
            persist(path, name)
        protected(path)
        require(path.read_text().strip() == name, "hostname changed")
        if socket.gethostname() != name:
            self.run("hostname", name)
        require(self.ssh_disabled(), "SSH must remain off")
        self.host_keys_ready(repair=True)

    def host_keys_ready(self, repair=False):
        for kind, algorithm in (("ed25519", "ssh-ed25519"), ("ecdsa", "ecdsa-sha2-nistp256"),
                                ("rsa", "ssh-rsa")):
            key = Path("/etc/ssh/ssh_host_" + kind + "_key")
            pub = key.with_suffix(".pub")
            present = pub.exists() or pub.is_symlink()
            if present:
                protected(pub)
            if not key.exists() and not key.is_symlink():
                if not repair:
                    return False
                protected(key.parent, True)
                with tempfile.TemporaryDirectory(dir=key.parent) as tmp:
                    candidate = Path(tmp) / "new"
                    self.run("ssh-keygen", "-q", "-N", "", "-t", kind, "-f", str(candidate))
                    # The boot journal serializes creation in a protected directory.
                    # After rename we can reconstruct the public half on retry.
                    with candidate.open("rb") as generated:
                        os.fsync(generated.fileno())
                    os.rename(candidate, key)
            require(stat.S_IMODE(protected(key).st_mode) == 0o600, "unsafe SSH key")
            fields = self.run("ssh-keygen", "-y", "-P", "", "-f", str(key)).split()[:2]
            require(len(fields) == 2 and fields[0] == algorithm, "invalid SSH key")
            expected = " ".join(fields).encode("ascii")
            if not present or pub.read_bytes().split()[:2] != expected.split():
                if not repair:
                    return False
                persist(pub, expected + b"\n")
                protected(pub)
                require(pub.read_bytes().strip() == expected, "SSH public key readback")
        return True

    def control(self):
        config = DATA / "config.json"
        if not config.exists():
            return boot.CONTROL if not EXE.exists() else None
        protected(config)
        return json.loads(config.read_bytes(), object_pairs_hook=payload.unique)["listen"]

    def uv_lock(self):
        try:
            s = protected(DATA / "engine/deps/ha-2026.12.2-py314/.lock")
        except FileNotFoundError:
            return None
        return (s.st_uid, s.st_gid, stat.S_IMODE(s.st_mode), s.st_nlink, stat.S_ISREG(s.st_mode),
                s.st_size, s.st_ino)

    def images(self, engine):
        if not self.started:
            require(self.offline(), "external link")
            persist(Path("/run/seenzus-docker-ready"), self.image.proof)
            self.run("systemctl", "daemon-reload")
            self.run("systemctl", "start", "docker.service")
            storage_root(self.run, protected)
            self.run("docker", "compose", "version")
            self.started = True
        return super().images(engine)

    def load_local(self, engine, stage):
        require(self.offline(), "lost network isolation")
        super().load_local(engine, stage)

    def stage(self, path):
        require(path == boot.STAGE, "invalid stage")
        stage = Path(path)
        stage.mkdir(mode=0o700, exist_ok=True)
        s = protected(stage, True)
        return s.st_uid, s.st_gid, stat.S_IMODE(s.st_mode), "disk" if self.on_disk(stage) else ""

    def on_disk(self, path):
        return self.run("findmnt", "-n", "-o", "FSTYPE", "--target", str(path)).strip() in (
            "ext4", "xfs", "btrfs")

    def space(self, phase):
        require(phase in ("import", "install"), "storage phase")
        # Conservative incremental budget for the locked two-platform 2026.12.2 archive.
        mib = 1024**2
        for role, path, load, install, nodes in (
                ("docker", DOCKER, 1024, 512, 65536),
                ("containerd", storage_root(self.run, protected), 3072, 512, 131072),
                ("stage", Path(boot.STAGE), 512, 128, 1024),
                ("runtime", DATA if DATA.exists() else DATA.parent, 128, 1024, 65536)):
            s = protected(path, True)
            require(self.on_disk(path), "volatile storage")
            v = os.statvfs(path)
            yield boot.Space(role, str(s.st_dev), v.f_bavail*v.f_frsize, v.f_favail,
                             (load if phase == "import" else install)*mib, nodes)

    def installed_binary(self):
        if not EXE.exists() and not UNIT.exists():
            if DATA.exists():
                protected(DATA, True)
                # Offline customization is per device, outside the common image.
                # Never accept an existing owner, partial install or extra paths.
                for path in DATA.iterdir():
                    require(path.name in ("local-owner.json", "web-lan.json"), "partial installation")
                    info = protected(path)
                    require(not info.st_mode & 0o077 and info.st_size <= 8192, "unsafe provisioning file")
                    if path.name == "local-owner.json":
                        seed = json.loads(path.read_bytes(), object_pairs_hook=payload.unique)
                        require(seed.get("Preinstalled") is True and not seed.get("Install")
                                and not seed.get("Scheme") and not seed.get("Verifier")
                                and seed.get("Challenge"), "expected fresh owner approval")
            return None
        require(checksum(UNIT) == self.unit and checksum(EXE) == self.image.binary and
                self.run("systemctl", "is-enabled", UNIT.name).strip() == "enabled" and
                self.run("systemctl", "show", "--value", "-p", "FragmentPath", UNIT.name).strip()
                == str(UNIT) and not self.run("systemctl", "show", "--value", "-p", "DropInPaths",
                                              UNIT.name).strip(), "unexpected installation")
        return self.image.binary

    def install_preloaded(self, image):
        require(self.verify_seed(image) and self.offline(), "install inputs changed")
        if self.arch == "arm64":
            super().install_preloaded(image)
        else:
            self.run(str(KIT / "seenzus-gateway"), "install", "--scope", "system", "--yes",
                     pin=image.engine.release)

    def ready(self):
        require(self.offline(), "lost network isolation")
        self.run("systemctl", "start", UNIT.name)
        for _ in range(90):
            try:
                response = json.loads(self.run(str(EXE), "status", "--target", "local", "--json"))
                if (response["ok"] and response["data"]["engine"]["managed"] is True
                        and self.doctor()):
                    return True
            except subprocess.CalledProcessError:
                pass
            time.sleep(3)
        return False

    def doctor(self):
        listeners = []
        for table in (Path("/proc/net/tcp"), Path("/proc/net/tcp6")):
            if table.exists():
                for line in table.read_text().splitlines()[1:]:
                    fields = line.split()
                    addr, port = fields[1].split(":")
                    if fields[3] == "0A" and int(port, 16) == 9792:
                        listeners.append(addr)
        require(listeners == ["0100007F"], "unexpected control listener")
        response = json.loads(self.run(str(EXE), "doctor", "--target", "local", "--json"))
        checks = response["data"]["checks"]
        return (self.offline() and response["ok"] and checks["engine_api"] == checks["control_api"] == "ready"
                and not checks.get("safe_mode") and not checks.get("recovery_mode"))


def start(early=False):
    require(os.geteuid() == 0, "root required")
    if not early and DONE.exists():
        protected(DONE)
        return
    os.umask(0o077)
    image, installer, unit, fingerprint = profile(early)
    disk = LinuxDisk(image.layout, run, early, image.board)
    if image.board.arch == "arm64":
        require(image.board.controller in disk.disk.parts, "unexpected root controller")
    if early:
        require(Path("/etc/initrd-release").exists(), "initrd only")
        boot.grow(disk, disk.initial, image.layout.partitions()[-1][2])
        if disk.medium:
            # Recheck the global PARTUUID binding before handing off to sysroot.mount.
            require(disk.geometry() == (disk.final, False), "unexpected root before handoff")
        persist(HANDOFF, encode_profile(image, installer, unit))
        persist(RECEIPT, fingerprint)
        return
    DONE.parent.mkdir(mode=0o700, exist_ok=True)
    protected(DONE.parent, True)
    STATE.mkdir(mode=0o700, exist_ok=True)
    require(stat.S_IMODE(protected(STATE, True).st_mode) == 0o700, "unsafe state")
    with closing(sqlite3.connect(STATE / "mutex", timeout=0)) as mutex, \
            closing(sqlite3.connect(STATE / "state", timeout=0)) as state:
        journal = BootJournal(mutex, state)
        if journal.complete() is None:
            boot.firstboot(LinuxHost(disk, image, installer, unit), image, disk.initial, journal)
        require(journal.complete() == image.proof, "completion mismatch")
        # The generator needs a volatile signal during reload. The SQLite
        # receipt allows retrying only this tail after a crash or failed reload.
        persist(Path("/run/seenzus-finalizing"), image.proof)
        run("systemctl", "daemon-reload")
        persist(DONE, image.proof)
