"""Trusted per-target input to the signed binary and distribution manifest."""
import hashlib
import json
import re
from urllib.parse import urlsplit


def _unique(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise ValueError("Duplicate runtime field or target")
    return result


def load(path, expected=None):
    if path.is_symlink() or not path.is_file():
        raise ValueError("Expected regular runtime manifest")
    raw = path.read_bytes()
    if expected is not None and hashlib.sha256(raw).hexdigest() != expected:
        raise ValueError("Unapproved runtime manifest digest")
    return json.loads(raw, object_pairs_hook=_unique)


def archive(version, target):
    return f"seenzus-gateway-native-{version}-{target}.zip"


def metadata(target, entry):
    return (json.dumps({target: entry}, sort_keys=True, indent=2) + "\n").encode("ascii")


def attestation(folder, tag):
    # This is a separate installer family, never another stable OTA manifest.
    return (b"seenzus-gateway/native-installers/v1\n" + tag.encode("ascii") + b"\n"
            + (folder / "SHA256SUMS.txt").read_bytes())



def validate(records, targets, image):
    if not re.fullmatch(r"ghcr\.io/neuron-future/seenzus-gateway-engine@sha256:[a-f0-9]{64}", image or ""):
        raise ValueError("Native packages require a pinned engine")
    if not isinstance(records, dict) or set(records) != set(targets):
        raise ValueError("Expected one runtime per release target")
    for target, entry in records.items():
        if (not isinstance(entry, dict) or set(entry) != {"sha256", "bytes", "sources"}
                or not isinstance(entry["sha256"], str) or not re.fullmatch("[0-9a-f]{64}", entry["sha256"])
                or type(entry["bytes"]) is not int or not 0 < entry["bytes"] <= 32 << 30
                or not isinstance(entry["sources"], list) or not 1 <= len(entry["sources"]) <= 8):
            raise ValueError(f"Invalid runtime entry for {target}")
        for src in entry["sources"]:
            # No linker quoting, credentials, alternate schemes or redirects.
            if (not isinstance(src, str) or len(src) > 2048
                    or not re.fullmatch(r"https://[A-Za-z0-9.-]+/[A-Za-z0-9._~/-]+", src)
                    or any(p in ("", ".", "..") for p in urlsplit(src).path[1:].split("/"))
                    or not all(re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", label)
                               for label in urlsplit(src).hostname.split("."))):
                raise ValueError(f"Invalid runtime source for {target}")
    return records


def flags(entry):
    prefix = " -X github.com/neuron-future/seenzus-gateway/internal/"
    return (prefix + "engine.ReleaseRuntime=" + entry["sha256"]
            + prefix + "installer.ReleaseRuntimeSize=" + str(entry["bytes"])
            + prefix + "installer.ReleaseRuntimeURL=" + ",".join(entry["sources"]))
