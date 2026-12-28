"""USB-independent planning and readback. Never opens a target or issues writes."""
from dataclasses import asdict, dataclass
import os
import sqlite3
import stat

from .gpt import Layout, parse, relocate, require
from .journal import durable
from .payload import Board, Verified, canonical, digest, hashes, lock
from . import media


@dataclass(frozen=True)
class Device:
    port: str
    asset: str
    session: str
    board: Board
    area: str
    sector: int
    count: int
    tool: str


@dataclass(frozen=True)
class Span:
    offset: int
    length: int
    sha256: str


@dataclass(frozen=True)
class Plan:
    device: Device
    proof: str
    backup: str
    raw: Span
    changes: tuple[Span, ...]
    unchanged: tuple[Span, ...]
    final: Layout
    patches: tuple[tuple[int, bytes], ...]

    def receipt(self):
        return dict(target=digest(canonical(asdict(self.device))), proof=self.proof,
                    backup=self.backup, raw=asdict(self.raw),
                    changes=list(map(asdict, self.changes)),
                    unchanged=list(map(asdict, self.unchanged)))


def observe(devices, expected):
    require(tuple(devices) == (expected,), "ambiguous or changed target")


def snapshot(file):
    require(not file.writable() and stat.S_ISREG(os.fstat(file.fileno()).st_mode),
            "expected read-only regular snapshot")


def flash_plan(image: Verified, devices, before, backup_hash, raw, *, expected):
    """before is the offline, same-device backup. Reject unknown tail layouts."""
    snapshot(before)
    snapshot(raw)
    observe(devices, expected)
    device = expected
    require(device.board == image.board and device.area == "user" and
            device.sector == image.board.sector and all(asdict(device).values()), "target")
    target = media.for_board(device.board)
    if target:
        lock(device.board)
        require(device.count == target.sectors, "wrong Panther capacity")
    old = parse(before, device.sector, device.count)
    require(hashes(before, 0, old.end)[0] == backup_hash, "backup mismatch")
    require(raw.seek(0, 2) == image.layout.end and
            parse(raw, device.sector, image.layout.count) == image.layout, "raw geometry")
    compare(raw, Span(0, image.layout.end, image.raw_hash))
    final, patches = relocate(image.layout, old)
    changes = tuple(Span(i, len(b), digest(b)) for i, b in patches)
    unchanged = []
    cursor = 0
    for offset, block in sorted(patches) + [(old.end, b"")]:
        require(cursor <= offset, "overlap")
        if cursor < offset:
            # Parts below N must match the signed raw; bytes beyond N match backup.
            for left, right in ((cursor, min(offset, image.layout.end)),
                                (max(cursor, image.layout.end), offset)):
                if left < right:
                    source = raw if left < image.layout.end else before
                    unchanged.append(Span(left, right-left, hashes(source, left, right-left)[0]))
        cursor = offset + len(block)
    return Plan(device, image.proof, backup_hash, Span(0, image.layout.end, image.raw_hash),
                changes, tuple(unchanged), final, patches)


def compare(file, span):
    require(hashes(file, span.offset, span.length)[0] == span.sha256, "readback mismatch")


class Attestor:
    """Private durable host ledger. Any interrupted operation remains consumed."""

    def __init__(self, db: sqlite3.Connection):
        self.db = db
        self.active = None
        durable(db)
        db.execute("CREATE TABLE IF NOT EXISTS attempts "
                   "(asset TEXT PRIMARY KEY, plan TEXT NOT NULL, phase TEXT NOT NULL)")

    def attest(self, plan, devices, phase, readback):
        live, self.active = self.active, None
        snapshot(readback)
        observe(devices, plan.device)
        require(readback.seek(0, 2) == plan.final.end, "readback size")
        receipt = plan.receipt()
        key = digest(plan.device.asset.encode())
        code = digest(canonical(receipt))
        require(not self.db.in_transaction, "ledger busy")
        if phase == "before":
            require(live is None, "operation active")
            compare(readback, Span(0, plan.final.end, plan.backup))
            with self.db:
                self.db.execute("INSERT INTO attempts VALUES (?, ?, 'writing')", (key, code))
            self.active = (code, "raw")
        else:
            require(phase in ("raw", "final") and live == (code, phase), "locked")
            previous, next_phase = ("writing", "geometry") if phase == "raw" else ("geometry", "done")
            # Consume the transition before checking bytes. Even a failed
            # readback cannot be retried as a fresh write authorization.
            with self.db:
                result = self.db.execute("UPDATE attempts SET phase='checking' "
                    "WHERE asset=? AND plan=? AND phase=?", (key, code, previous))
                require(result.rowcount == 1, "locked")
            if phase == "raw":
                compare(readback, plan.raw)
            else:
                for span in plan.changes + plan.unchanged:
                    compare(readback, span)
                require(parse(readback, plan.device.sector, plan.device.count) == plan.final,
                        "final GPT")
            with self.db:
                self.db.execute("UPDATE attempts SET phase=? WHERE asset=?", (next_phase, key))
            if phase == "raw":
                self.active = (code, "final")
        return dict(receipt, phase=phase, plan=code)
