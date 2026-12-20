#!/bin/sh
# Import a verified, single-platform engine archive into an empty local slot.
set -eu
umask 077
fail() { printf '%s\n' "$*" >&2; exit 1; }
[ "$#" -eq 2 ] || fail 'Usage: sh scripts/load-engine.sh ARCHIVE TRUSTED_SHA256'
case "$(uname -m)" in
    arm64|aarch64) arch=arm64 ;;
    x86_64) arch=amd64 ;;
    *) fail "Unsupported CPU." ;;
esac
engine=seenzus-gateway-engine:2026.12.1
[ "${1##*/}" = "seenzus-gateway-engine-${engine#*:}-$arch.tar.gz" ] || fail "Expected the $arch archive."
[ -f "$1" ] && [ ! -L "$1" ] || fail "Expected a regular archive."
case "$2" in *[!a-fA-F0-9]*) fail "Invalid SHA-256." ;; esac
[ "${#2}" -eq 64 ] || fail "Expected 64 hexadecimal digits."
# Load exactly the verified bytes, even if the original is replaced.
dir=$(mktemp -d /tmp/seenzus-engine.XXXXXXXX)
trap 'rm -f "$dir/image"; rmdir "$dir"' EXIT
trap 'exit 1' INT HUP TERM
cat < "$1" > "$dir/image"
if command -v sha256sum >/dev/null; then sum=$(sha256sum < "$dir/image")
else sum=$(shasum -a 256 < "$dir/image"); fi
[ "${sum%% *}" = "$(printf %s "$2" | tr A-F a-f)" ] || fail "Engine SHA-256 mismatch."
existing=$(docker image ls -q "$engine")
[ -z "$existing" ] || fail "Local engine already exists. Use a clean Docker environment."
docker image load -i "$dir/image"
platform=$(docker image inspect --format '{{.Os}}/{{.Architecture}}' "$engine")
[ "$platform" = "linux/$arch" ] || fail "Engine platform mismatch."
printf 'Verified %s (%s)\n' "$engine" "$platform"
