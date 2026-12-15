#!/bin/sh
set -eu
umask 077
fail() { printf '%s\n' "$*" >&2; exit 1; }
scope=user
client=
dry=
yes=
purge=
digest=
while [ "$#" -gt 0 ]; do
    case "$1" in
        --scope) scope=$2; shift ;;
        --sha256) digest=$2; shift ;;
        --client) client=$2; shift ;;
        --yes) yes=--yes ;;
        --dry-run) dry=--dry-run ;;
        --purge-data) purge=--purge-data ;;
        *) fail "Unknown option: $1" ;;
    esac
    shift
done
[ -n "$dry$yes" ] || fail "Preview with --dry-run, then confirm with --yes."
case "$scope" in
    user) binary="$HOME/.local/bin/seenzus-gateway" ;;
    system)
        [ -z "$client" ] || fail "Unregister MCP separately as the intended user."
        [ "$(uname -s)" = Linux ] || fail "System mode requires Linux."
        binary=/usr/local/bin/seenzus-gateway
        ;;
    *) fail "Unknown scope." ;;
esac
case "$binary" in /*) ;; *) fail "Expected an absolute installation path." ;; esac
parent=$(dirname "$binary")
[ ! -e "$parent" ] || [ "$(CDPATH='' cd -P "$parent" && pwd)" = "$parent" ] || fail "Refusing a redirected installation directory."
[ ! -L "$binary" ] && [ ! -L "$binary.install.json" ] || fail "Refusing a symbolic link."
if [ ! -e "$binary" ] && [ ! -e "$binary.install.json" ] && [ -z "$purge$client" ]; then
    printf 'seenzus-gateway is absent at %s.\n' "$binary"
    exit 0
fi
package=$(CDPATH='' cd -P "$(dirname "$0")/.." && pwd)
if [ -f "$package/SHA256SUMS.txt" ] || [ -f "$package/seenzus-gateway" ]; then
    sums="$package/SHA256SUMS.txt"
    name=seenzus-gateway
else
    sums="$package/output/m3/release/SHA256SUMS.txt"
    case "$(uname -s):$(uname -m)" in
        Linux:x86_64) name=seenzus-gateway-linux-amd64 ;;
        Linux:aarch64|Linux:arm64) name=seenzus-gateway-linux-arm64 ;;
        Darwin:arm64) name=seenzus-gateway-darwin-arm64 ;;
        *) fail "Unknown platform." ;;
    esac
fi
if [ -z "$digest" ]; then
    [ -f "$sums" ] || fail "Use the original ZIP or pass a trusted --sha256."
    digest=$(awk -v name="$name" 'NF == 2 && $2 == name {print $1; n++} END {if(n != 1) exit 1}' "$sums")
fi
case "$digest" in *[!0-9a-fA-F]*) fail "Invalid SHA-256." ;; esac
[ "$(printf %s "$digest" | wc -c)" -eq 64 ] || fail "Invalid SHA-256."
digest=$(printf %s "$digest" | tr A-F a-f)
if [ -e "$binary.install.json" ]; then
    [ -f "$binary.install.json" ] || fail "Invalid installation receipt."
    grep -Fq "\"SHA256\":\"$digest\"" "$binary.install.json" || fail "Receipt checksum mismatch."
    grep -Fq "\"Scope\":\"$scope\"" "$binary.install.json" || fail "Receipt scope mismatch."
elif [ -e "$binary" ]; then
    fail "Installed executable has no receipt."
fi
# The executable can be removed before the receipt, and purge runs after
# both are removed. Resume with the verified release and let the native
# uninstaller validate the remaining receipt, data owner and purge boundary.
if [ ! -e "$binary" ]; then
    binary="$(dirname "$sums")/$name"
fi
[ -f "$binary" ] && [ ! -L "$binary" ] || fail "Recovery requires the original release executable."
# Verify a private snapshot so replacing the installed path cannot change what runs.
temp=$(mktemp -d /tmp/seenzus-gateway-uninstall.XXXXXXXX)
trap 'rm -f "$temp/seenzus-gateway"; rmdir "$temp"' EXIT
trap 'exit 1' INT HUP TERM
cat < "$binary" > "$temp/seenzus-gateway"
if command -v sha256sum >/dev/null; then actual=$(sha256sum < "$temp/seenzus-gateway")
else actual=$(shasum -a 256 < "$temp/seenzus-gateway"); fi
[ "$(printf '%s' "$actual" | cut -c1-64)" = "$digest" ] || fail "Uninstaller checksum mismatch."
chmod 700 "$temp/seenzus-gateway"
binary="$temp/seenzus-gateway"
case "$client" in
    codex|claude|agy|cursor|all) "$binary" agent uninstall --client "$client" $yes $dry ;;
    '') ;;
    *) fail "Unknown MCP client." ;;
esac
"$binary" uninstall --scope "$scope" $yes $dry $purge
