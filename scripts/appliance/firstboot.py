"""seenzus-firstboot orchestration. Host effects are injected, never auto-discovered."""
from dataclasses import dataclass
import re
import secrets

from .gpt import require
from .payload import digest

STAGE = "/var/lib/seenzus-firstboot/stage"
CONTROL = "127.0.0.1:9792"
RESERVE = 3 * 1024**3


@dataclass(frozen=True)
class Space:
    role: str
    filesystem: str
    available: int
    inodes: int
    peak_bytes: int
    peak_inodes: int


def capacity(report, roles=("containerd", "docker", "runtime", "stage")):
    """Incremental peaks from the build profile; shared mounts counted once."""
    report = tuple(report)
    require(sorted(s.role for s in report) == list(roles),
            "missing storage role")
    used = {}
    for s in report:
        require(s.filesystem and min(s.peak_bytes, s.peak_inodes) > 0, "missing peak")
        size, count = used.get(s.filesystem, (RESERVE, 0))
        used[s.filesystem] = size + s.peak_bytes, count + s.peak_inodes
    for s in report:
        size, count = used[s.filesystem]
        require(s.available >= size and s.inodes >= count, "insufficient storage")


def identity(host):
    require(host.ssh_disabled(), "SSH must be off")
    machine = host.machine_id()
    if not machine:
        machine = secrets.token_hex(16)
        host.create_machine_id(machine)
    require(re.fullmatch("[0-9a-f]{32}", machine) and machine != "0"*32 and
            host.machine_id() == machine, "machine-id")
    name = "seenzus-" + digest(machine.encode())[:16]
    host.ensure_identity(name)  # create hostname and missing keys only, never enable SSH
    require(host.hostname() == name and host.host_keys_ready() and host.ssh_disabled(),
            "identity not persisted")
    return digest(machine.encode())


def grow(host, initial, root):
    expected = initial.expand_root(root)
    disk, mounted = host.geometry()
    require(disk in (initial, expected), "unexpected partition geometry")
    if disk != expected:
        require(not mounted, "root mounted")
        host.write_gpt(expected.metadata())
        disk, mounted = host.geometry()
        require(disk == expected, "GPT readback")
    start, stop, _, _ = expected.partitions()[-1]
    size = (stop - start + 1) * disk.sector
    block, current = host.ext4()
    require(block in (1024, 2048, 4096) and 0 < current <= size // block, "ext4 size")
    if current != size // block:
        require(not mounted, "root mounted")
        host.check_and_resize_ext4(size // block)
        require(host.ext4() == (block, size // block), "ext4 readback")


def validate_lock(info, prior):
    # Host reports via no-follow stat under protected directories.
    uid, gid, mode, links, regular, size, inode = info
    require((uid, gid, mode, links, regular, size) == (0, 0, 0o600, 1, True, 0) and
            inode > 0 and prior in (None, inode), "unsafe uv lock")
    return inode


def firstboot(host, image, geometry, journal):
    """Run under a cross-process lock. Checkpoint writes must be durable before return.

    geometry is the approved post-relocation layout. The host bridges the
    pre-mount and mounted phases and refuses unrecognized state.
    """
    with journal.exclusive():
        require(image.layout.resized(geometry.count) == geometry, "unapproved GPT")
        state = journal.state()
        require(not state or state.get("proof") == image.proof, "different batch")

        def save(**values):
            state.update(proof=image.proof, **values)
            journal.persist(dict(state))

        require(host.offline() and host.verify_seed(image), "offline seed")
        grow(host, geometry, image.layout.partitions()[-1][2])
        host.mount_root()
        machine = identity(host)
        require(state.get("identity", machine) == machine, "identity changed")
        save(identity=machine)
        require(host.control() == CONTROL, "control listener")
        prior = state.get("inode")
        info = host.uv_lock()
        if info is not None or prior is not None:
            require(info is not None, "missing uv lock")
            prior = validate_lock(info, prior)
            save(inode=prior)

        expected = (image.engine.runtime_id, image.engine.layers)
        target, stage = host.images(image.engine)
        require(target in (None, expected) and stage in (None, expected), "image conflict")
        if target or stage:
            require(state.get("importing"), "unowned image")
        if not target and not stage:
            require(host.stage(STAGE) == (0, 0, 0o700, "disk"), "unsafe stage")
            capacity(host.space("import"))
        if not target:
            require(not state.get("imported"), "missing engine")
            save(importing=True)
            if not stage:
                host.load_local(image.engine, STAGE)
            require(host.images(image.engine) == (None, expected), "stage verification")
            host.tag_local(image.engine)
            require(host.images(image.engine) == (expected, expected), "tag verification")
        save(imported=True)
        installed = host.installed_binary()
        if installed is None:
            require(not state.get("installed"), "missing installation")
            require(host.stage(STAGE) == (0, 0, 0o700, "disk"), "unsafe stage")
            capacity(host.space("install"), ("runtime", "stage"))
            save(installing=True)
            require(host.images(image.engine)[0] == expected and host.offline(), "lost image")
            host.install_preloaded(image)
            installed = host.installed_binary()
        require(state.get("installing") and installed == image.binary, "installation conflict")
        save(installed=True)
        require(host.ready() and host.doctor() and host.control() == CONTROL and
                host.ssh_disabled() and host.images(image.engine)[0] == expected, "not ready")
        info = host.uv_lock()
        require(info is not None, "missing uv lock")
        save(inode=validate_lock(info, prior))
        journal.mark_complete(image.proof)
