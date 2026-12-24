"""Read-only GPT parser and patch generator. All public offsets are bytes.

UEFI 2.10 §5, strict subset: contiguous arrays, 128-byte entries, no hybrid
MBR, 1.0 headers, and no vendor reservations beyond LastUsableLBA.
"""
from dataclasses import dataclass, replace
from struct import Struct, pack_into, unpack_from
from zlib import crc32

HEADER = Struct("<8sIIIIQQQQ16sQIII")
ZERO = bytes(16)


def end_chs(count):
    cylinder, rest = divmod(count - 1, 255 * 63)
    head, index = divmod(rest, 63)
    if cylinder > 1023:
        return b"\xff" * 3
    return bytes((head, (index + 1) | ((cylinder >> 8) << 6), cylinder & 255))


def require(ok, message):
    if not ok:
        raise ValueError(message)


def read(file, offset, length):
    file.seek(offset)
    data = file.read(length)
    require(len(data) == length, "short read")
    return data


@dataclass(frozen=True)
class Layout:
    sector: int
    count: int
    mbr: bytes
    guid: bytes
    table: bytes
    first: int

    @property
    def end(self):
        return self.count * self.sector

    @property
    def backup(self):
        return self.end - self.sector - len(self.table)

    @property
    def last(self):
        return self.backup // self.sector - 1

    def partitions(self):
        parts = []
        ids = set()
        for i in range(0, len(self.table), 128):
            entry = self.table[i:i+128]
            if entry[:16] == ZERO:
                require(not any(entry), "dirty unused entry")
                continue
            uid, start, stop = unpack_from("<16sQQ", entry, 16)
            require(uid != ZERO and uid not in ids, "partition ID")
            ids.add(uid)
            require(self.first <= start <= stop <= self.last, "partition bounds")
            parts.append((start, stop, uid, i))
        parts.sort()
        require(parts and all(a[1] < b[0] for a, b in zip(parts, parts[1:])), "overlap")
        return parts

    def header(self, backup):
        here, other = (self.count - 1, 1) if backup else (1, self.count - 1)
        buf = bytearray(self.sector)
        HEADER.pack_into(buf, 0, b"EFI PART", 0x10000, HEADER.size, 0, 0,
                         here, other, self.first, self.last, self.guid,
                         self.backup // self.sector if backup else 2,
                         len(self.table) // 128, 128, crc32(self.table))
        pack_into("<I", buf, 16, crc32(buf[:HEADER.size]))
        return bytes(buf)

    def resized(self, count):
        require(self.count <= count < 2**63 // self.sector, "capacity")
        mbr = bytearray(self.mbr)
        mbr[451:454] = end_chs(count)
        pack_into("<I", mbr, 458, min(count - 1, 0xffffffff))
        return replace(self, count=count, mbr=bytes(mbr))

    def expand_root(self, partuuid):
        _, _, uid, index = self.partitions()[-1]
        require(uid == partuuid, "root is not last")
        table = bytearray(self.table)
        pack_into("<Q", table, index + 40, self.last)
        return replace(self, table=bytes(table))

    def metadata(self):
        # Backup first. A caller must verify each transaction independently.
        return ((self.backup, self.table + self.header(True)),
                (self.sector, self.header(False) + self.table), (0, self.mbr))


def parse(file, sector, count):
    require(sector in (512, 4096) and 5 <= count < 2**63 // sector, "geometry")
    require(file.seek(0, 2) == count * sector, "sector count")
    mbr = read(file, 0, sector)
    require(mbr[451:454] == end_chs(count), "PMBR CHS")
    require(mbr[510:512] == b"\x55\xaa" and not any(mbr[512:]) and
            not any(mbr[440:447]) and not any(mbr[462:510]) and
            mbr[447:451] == b"\x00\x02\x00\xee" and
            unpack_from("<II", mbr, 454) == (1, min(count-1, 0xffffffff)), "PMBR")
    head = read(file, sector, sector)
    fields = HEADER.unpack_from(head)
    first, guid, entries, size = fields[7], fields[9], fields[11], fields[12]
    length = entries * size
    require(size == 128 and 16384 <= length <= 2**20 and length % sector == 0
            and guid != ZERO and first >= 2 + length // sector, "GPT format")
    layout = Layout(sector, count, mbr, guid, read(file, sector*2, length), first)
    require(first <= layout.last and head == layout.header(False), "primary GPT/CRC")
    require(read(file, layout.backup, length + sector) == layout.table + layout.header(True),
            "backup GPT/CRC")
    layout.partitions()
    return layout


def relocate(source, previous):
    """After raw readback. Clear only obsolete bytes, including wider old arrays."""
    require(source.sector == previous.sector, "sector mismatch")
    dest = source.resized(previous.count)
    patches = []
    if dest.count != source.count:
        patches.extend([(dest.backup, dest.table + dest.header(True)),
                        (dest.sector, dest.header(False)), (0, dest.mbr)])
        # The raw copy already replaced everything below source.end.
        stop = min(source.end, dest.backup)
        if stop > source.backup:
            patches.append((source.backup, bytes(stop - source.backup)))
        start = max(source.end, previous.backup)
        if start < dest.backup:
            patches.append((start, bytes(dest.backup - start)))
    return dest, tuple(patches)
