"""Two phases: exclusive initrd growth, then read-only verification on mounted root."""
import os
from pathlib import Path
import re
import stat
import subprocess
import uuid

from . import gpt, media, payload
from .gpt import require


def number(node):
    return (node / "dev").read_text().strip()


def device(node):
    path = Path("/dev") / node.name
    s = path.lstat()
    require(stat.S_ISBLK(s.st_mode) and
            f"{os.major(s.st_rdev)}:{os.minor(s.st_rdev)}" == number(node), "device changed")
    return str(path)


def root_node(layout):
    start, _, uid, _ = layout.partitions()[-1]
    expected = str(uuid.UUID(bytes_le=uid))
    roots = [s for s in Path("/proc/cmdline").read_text().split() if s.startswith("root=")]
    require(roots == ["root=PARTUUID=" + expected], "kernel root mismatch")
    candidates = []
    for node in Path("/sys/class/block").iterdir():
        if (node / "partition").exists():
            # PARTUUID is not exported by all kernels. Probe block metadata without a cache.
            candidates.append(node.resolve(strict=True))
    return expected, start, candidates


def unique_root(uid, nodes, part, run):
    # The initrd resolves PARTUUID globally. Check the settled udev inventory
    # without probing the other medium with blkid. Unknown identities fail closed.
    matches = []
    for node in nodes:
        properties = run("udevadm", "info", "--query=property", "--path", str(node))
        ids = [line.removeprefix("ID_PART_ENTRY_UUID=").lower()
               for line in properties.splitlines() if line.startswith("ID_PART_ENTRY_UUID=")]
        require(len(ids) == 1 and re.fullmatch(
            r"[0-9a-f]{8}-(?:[0-9a-f]{2}|(?:[0-9a-f]{4}-){3}[0-9a-f]{12})", ids[0]),
            "unknown partition identity")
        if ids[0] == uid:
            matches.append(node)
    require(matches == [part], "missing or ambiguous root")
    require((Path("/dev/disk/by-partuuid") / uid).samefile(device(part)), "initrd root mismatch")


def select_root(layout, run, medium):
    """Read-only selection, including preflight on unqualified media."""
    uid, start, inventory = root_node(layout)
    nodes = inventory
    scope = []
    if medium:
        # Never call blkid with an empty device list on Panther. It would
        # scan every disk, including the other boot medium.
        nodes = [n for n in inventory if medium.controller in n.parent.parts]
        require(len({n.parent for n in nodes}) == 1, "missing or ambiguous Panther disk")
        medium.check_disk(nodes[0].parent)
        scope = [device(n) for n in nodes]
    matches = run("blkid", "-c", "/dev/null", "-t", "PARTUUID=" + uid,
                  "-o", "device", *scope).split()
    require(len(matches) == 1, "missing or ambiguous root")
    part, = [node for node in nodes if "/dev/" + node.name == matches[0]]
    if medium:
        unique_root(uid, inventory, part, run)
    return start, part


class LinuxDisk:
    def __init__(self, layout, run, early, board):
        self.run, self.early = run, early
        self.medium = media.for_board(board)
        require(layout.sector == board.sector, "sector mismatch")
        if self.medium:
            payload.lock(board)
            run("udevadm", "settle", "--timeout=30")
        start, self.part = select_root(layout, run, self.medium)
        self.disk = self.part.parent
        self.sector = int((self.disk / "queue/logical_block_size").read_text())
        size = int((self.disk / "size").read_text()) * 512
        require(self.sector == layout.sector and size % self.sector == 0 and
                int((self.part / "start").read_text()) * 512 == start * self.sector and
                (self.disk / "removable").read_text().strip() == "0" and
                run("blkid", "-p", "-s", "TYPE", "-o", "value", device(self.part)).strip()
                == "ext4", "unsupported root")
        self.initial = layout.resized(size // self.sector)
        self.final = self.initial.expand_root(layout.partitions()[-1][2])
        self.root = device(self.part)
        self.path = device(self.disk)
        self.geometry()

    def geometry(self):
        if self.medium:
            require(select_root(self.initial, self.run, self.medium)[1] == self.part, "root changed")
        require(device(self.disk) == self.path and device(self.part) == self.root, "disk changed")
        with open(self.path, "rb", buffering=0) as f:
            layout = gpt.parse(f, self.sector, self.initial.count)
        require(layout in (self.initial, self.final), "unexpected disk")
        a, b, _, _ = layout.partitions()[-1]
        require(int((self.part / "size").read_text()) * 512 == (b-a+1)*self.sector,
                "partition reread required")
        mounts = [s.split() for s in Path("/proc/self/mountinfo").read_text().splitlines()]
        if self.early:
            require(not any(m[2] == number(self.part) for m in mounts)
                    and not any((self.part / "holders").iterdir()), "busy root")
        else:
            require(any(m[2] == number(self.part) and m[3:5] == ["/", "/"] for m in mounts),
                    "not booted from expected root")
        return layout, not self.early

    def write_gpt(self, patches):
        require(self.early and patches == self.final.metadata() and
                self.geometry() == (self.initial, False), "refusing GPT write")
        fd = os.open(self.path, os.O_RDWR | os.O_EXCL | os.O_NOFOLLOW)
        with os.fdopen(fd, "r+b", buffering=0) as disk:
            if self.medium:
                self.medium.check_disk(self.disk)
            require(gpt.parse(disk, self.sector, self.initial.count) == self.initial,
                    "disk changed before write")
            for offset, block in patches:
                disk.seek(offset)
                require(disk.write(block) == len(block), "short GPT write")
                os.fsync(fd)
                require(gpt.read(disk, offset, len(block)) == block, "bad GPT readback")
        self.run("blockdev", "--rereadpt", self.path)
        self.run("udevadm", "settle", "--timeout=30")

    def ext4(self):
        fields = dict(line.split(":", 1) for line in
                      self.run("dumpe2fs", "-h", self.root).splitlines() if ":" in line)
        return int(fields["Block size"]), int(fields["Block count"])

    def check_and_resize_ext4(self, blocks):
        require(self.early and self.geometry() == (self.final, False), "unsafe ext4 resize")
        try:
            self.run("e2fsck", "-fp", self.root)
        except subprocess.CalledProcessError as error:
            # Status is a bitmask. Only corrections without any other bit are safe.
            if error.returncode > 0 and error.returncode & 2:
                raise ValueError("e2fsck requires reboot before resize") from error
            if error.returncode != 1:
                raise
        self.run("resize2fs", self.root, str(blocks))

    def mount_root(self):
        require(self.geometry() == (self.final, True), "initrd growth incomplete")
