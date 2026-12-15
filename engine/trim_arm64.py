"""Remove debug sections and redundant generated C from installed arm64 wheels."""
import base64
import csv
import hashlib
from pathlib import Path
import subprocess
import sysconfig

site = Path(sysconfig.get_path("purelib"))
for record in sorted(site.glob("*.dist-info/RECORD")):
    with record.open(newline="", encoding="utf-8") as file:
        rows = list(csv.reader(file))
    changed = False
    kept = []
    for row in rows:
        relative = Path(row[0])
        path = site / relative
        if relative.parts[0] in {"habluetooth", "bluetooth_data_tools"} and path.suffix == ".c":
            if next(path.parent.glob(path.stem + ".cpython-*.so"), None):
                path.unlink()
                changed = True
                continue
        if path.suffix == ".so" and path.is_file() and not path.is_symlink():
            data = path.read_bytes()
            if data.startswith(b"\x7fELF") and b".debug_info\0" in data:
                subprocess.run(["strip", "--strip-debug", path], check=True)
                data = path.read_bytes()
                digest = base64.urlsafe_b64encode(hashlib.sha256(data).digest()).rstrip(b"=")
                row[1:] = ["sha256=" + digest.decode("ascii"), str(len(data))]
                changed = True
        kept.append(row)
    if changed:
        with record.open("w", newline="", encoding="utf-8") as file:
            csv.writer(file, lineterminator="\n").writerows(kept)
