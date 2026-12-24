"""Private host-owned connections, separate checkpoint and exclusion databases."""
from contextlib import contextmanager
import json

from .gpt import require
from .payload import canonical


def durable(db):
    require(db.isolation_level is not None and not db.in_transaction, "ledger mode")
    require(db.execute("PRAGMA database_list").fetchone()[2], "persistent ledger required")
    require(db.execute("PRAGMA journal_mode").fetchone()[0] in
            ("delete", "truncate", "persist", "wal"), "unsafe ledger")
    db.execute("PRAGMA synchronous=FULL")


class BootJournal:
    """A crash releases SQLite's writer lock, but leaves completed checkpoints."""

    def __init__(self, mutex, checkpoints):
        durable(mutex)
        durable(checkpoints)
        self.mutex = mutex
        self.db = checkpoints
        self.db.execute("CREATE TABLE IF NOT EXISTS boot "
                        "(id INTEGER PRIMARY KEY CHECK(id=1), state BLOB, complete TEXT)")

    @contextmanager
    def exclusive(self):
        self.mutex.execute("BEGIN IMMEDIATE")
        try:
            yield
        finally:
            self.mutex.rollback()

    def state(self):
        require(self.mutex.in_transaction, "missing lock")
        row = self.db.execute("SELECT state FROM boot WHERE id=1").fetchone()
        return json.loads(row[0]) if row else {}

    def persist(self, values):
        require(self.mutex.in_transaction, "missing lock")
        with self.db:
            self.db.execute("INSERT INTO boot(id,state) VALUES(1,?) "
                            "ON CONFLICT(id) DO UPDATE SET state=excluded.state",
                            (canonical(values),))

    def mark_complete(self, proof):
        state = self.state()
        require(state.get("proof") == proof and state.get("installed") and state.get("inode"),
                "incomplete installation")
        with self.db:
            self.db.execute("UPDATE boot SET complete=? WHERE id=1", (proof,))

    def complete(self):
        row = self.db.execute("SELECT complete FROM boot WHERE id=1").fetchone()
        return row[0] if row else None
