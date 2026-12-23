"""Optional, offline release signing. Unsigned builds need only the standard library."""
import base64
import io
import json
import os
import re
import sys

MANIFEST = "ota-manifest.json"
SIGNATURE = MANIFEST + ".sig"
PUBLIC = "ota-public-key.hex"
OUTPUTS = {MANIFEST, SIGNATURE, PUBLIC}


def signer(stream):
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey

    if stream.isatty():
        raise ValueError("Use a protected binary stdin pipe for signing")
    seed = stream.read(33)
    if len(seed) != 32:
        raise ValueError("Expected exactly 32 bytes on the signing pipe")
    return Ed25519PrivateKey.from_private_bytes(seed)


def public_hex(key):
    return key.public_key().public_bytes_raw().hex()


def parse_pin(value):
    if not re.fullmatch("[a-f0-9]{64}", value) or value == "0" * 64:
        raise ValueError("Missing or invalid preflight public key")
    return value.encode("ascii")


def expected_pin():
    return parse_pin(os.environ.get("OTA_PUBLIC_KEY_HEX", ""))


def approved_pin(stream, approved):
    pin = parse_pin(approved)
    if derive_pin(stream).encode() != pin:
        raise ValueError("Signing seed does not match the independently approved key")
    return pin.decode()


def check_pin(data, pin):
    # Go's -X linker stores a NUL-terminated string, unlike a textual build flag.
    if not re.fullmatch(rb"[a-f0-9]{64}", pin) or pin == b"0" * 64 or pin + b"\0" not in data:
        raise ValueError("Binary does not contain the signing public key")


def derive_pin(stream):
    raw = stream.read(45)
    seed = base64.b64decode(raw, validate=True)
    if len(seed) != 32 or base64.b64encode(seed) != raw:
        raise ValueError("Expected canonical base64 for a 32-byte seed")
    return public_hex(signer(io.BytesIO(seed)))


def validate_base(base):
    # Keep a direct, credential-free origin and path. The updater also checks
    # the resolved IP at connection time and rejects redirects.
    host = r"(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}"
    if not isinstance(base, str) or len(base) > 1024 or not re.fullmatch(
            rf"https://{host}(?:/[A-Za-z0-9_-][A-Za-z0-9._-]*)*", base):
        raise ValueError("Expected an HTTPS artifact origin with optional path, no trailing slash")
    if base.split("/")[2].endswith((".localhost", ".local", ".internal")):
        raise ValueError("Expected a public artifact origin")


def encode(release, base, channel):
    validate_base(base)
    version = release["version"]
    if (channel not in ("stable", "beta") or len(version) > 64 or
            not re.fullmatch(r"(?:0|[1-9][0-9]*)(?:\.(?:0|[1-9][0-9]*)){2}", version)):
        raise ValueError("Invalid update channel or release version")
    doc = {
        "version": version,
        "channel": channel,
        "notes_url": f"https://github.com/neuron-future/seenzus-gateway-releases/releases/tag/v{version}",
        "targets": {},
    }
    if "engine_image" in release:
        image = release["engine_image"]
        if not re.fullmatch(r"ghcr\.io/neuron-future/seenzus-gateway-engine@sha256:[a-f0-9]{64}", image):
            raise ValueError("Unexpected update engine image")
        doc["engine_image"] = image
    # Opt in only for channels whose clients support the extended schema.
    if "engine_version" in release:
        engine_version = release["engine_version"]
        if ("engine_image" not in doc or not isinstance(engine_version, str) or len(engine_version) > 64
                or not re.fullmatch(r"(?:0|[1-9][0-9]*)(?:\.(?:0|[1-9][0-9]*)){2}", engine_version)
                or release.get("engine", engine_version) != engine_version):
            raise ValueError("Unexpected engine version")
        doc["engine_version"] = engine_version
    for platform, binary in release["targets"].items():
        size, sha = binary["bytes"], binary["sha256"]
        if type(size) is not int or not 0 < size <= (128 << 20) or not re.fullmatch(r"[a-f0-9]{64}", sha):
            raise ValueError("Invalid update artifact size or digest")
        doc["targets"][platform] = {
            "size": size,
            "sha256": sha,
            "url": f"{base}/{channel}/v{version}/{sha}/{binary['binary']}",
        }
    return (json.dumps(doc, sort_keys=True, indent=2) + "\n").encode("utf-8")


def sign(folder, release, base, channel, key):
    raw = encode(release, base, channel)
    (folder / MANIFEST).write_bytes(raw)
    (folder / SIGNATURE).write_bytes(key.sign(raw))
    (folder / PUBLIC).write_bytes((public_hex(key) + "\n").encode("ascii"))


def verify(folder, release):
    """Check a signed release for internal consistency. Clients use the built-in pin."""
    from cryptography.exceptions import InvalidSignature
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey

    for name in OUTPUTS:
        path = folder / name
        if path.is_symlink() or not path.is_file() or path.stat().st_size > 64 * 1024:
            raise ValueError("Missing, redirected or oversized update metadata")
    pin = (folder / PUBLIC).read_bytes()
    if not re.fullmatch(rb"[a-f0-9]{64}\n", pin):
        raise ValueError("Invalid update public key")
    raw = (folder / MANIFEST).read_bytes()
    try:
        key = Ed25519PublicKey.from_public_bytes(bytes.fromhex(pin.decode("ascii")))
        key.verify((folder / SIGNATURE).read_bytes(), raw)
    except InvalidSignature:
        raise ValueError("Invalid update signature") from None
    doc = json.loads(raw)
    first = next(iter(release["targets"]))
    base = doc["targets"][first]["url"].rsplit("/", 4)[0]
    if raw != encode(release, base, doc["channel"]):
        raise ValueError("Signed update does not match the native release")
    return pin[:-1]


if __name__ == "__main__":
    try:
        print(approved_pin(sys.stdin.buffer, os.environ.get("SEENZUS_GATEWAY_OTA_APPROVED_PUBLIC_KEY_HEX", "")))
    except ValueError:
        sys.exit("Missing, malformed or unapproved Ed25519 signing key")
