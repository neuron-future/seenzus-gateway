#!/bin/sh
set -eu
umask 077

fail() { printf '%s\n' "$*" >&2; exit 1; }

scope=user
client=
mode=
binary=
url=
digest=
engine_image=
retain_id=
current_package=
pinned=
package=$(CDPATH='' cd -P "$(dirname "$0")/.." && pwd)
dry=
while [ "$#" -gt 0 ]; do
    case "$1" in
        --binary-path) binary=$2; shift ;;
        --release-url) url=$2; shift ;;
        --sha256) digest=$2; shift ;;
        --current-package) current_package=$2; shift ;;
        --retain-local-id) retain_id=$2; shift ;;
        --engine-image) engine_image=$2; shift ;;
        --client) client=$2; shift ;;
        --scope) scope=$2; shift ;;
        --dry-run) dry=--dry-run ;;
        --read-only) mode=--read-only ;;
        --yes) ;;
        *) fail "Unknown option: $1" ;;
    esac
    shift
done
case "$(uname -s):$(uname -m)" in
    Darwin:arm64) target=darwin-arm64 ;;
    Linux:x86_64) target=linux-amd64 ;;
    Linux:aarch64|Linux:arm64) target=linux-arm64 ;;
    *) fail "No release for this OS and architecture." ;;
esac
case "$scope" in
    user) ;;
    system)
        [ "$target" != darwin-arm64 ] || fail "macOS uses a per-user LaunchAgent."
        [ -z "$client" ] || fail "Register MCP separately as the intended user."
        if [ -z "$dry" ] && [ "$(id -u)" != 0 ]; then fail "System installation requires root."; fi
        ;;
    *) fail "Use --scope user or --scope system." ;;
esac
case "$client" in
    codex|claude|agy|cursor|all) ;;
    '') [ -z "$mode" ] || fail "--read-only requires --client." ;;
    *) fail "Unknown MCP client." ;;
esac
if [ -n "$dry" ] && [ -n "$client" ]; then
    printf '%s\n' 'Choose local configuration and device setup (includes device control) or view only (--read-only).'
    if [ -n "$mode" ]; then printf '%s\n' 'Selected: view only.'
    else printf '%s\n' 'Selected: local configuration and device setup (includes device control).'; fi
fi
if [ -e "$package/engine-image.txt" ] || [ -L "$package/engine-image.txt" ] || [ -e "$package/engine-debian-packages.tsv" ]; then
    [ -z "$url$binary" ] || fail "Use only the binary in the verified package."
    inner=$(awk 'NR == 1 && NF == 2 && $2 == "seenzus-gateway" { print $1 } END { if (NR != 1) exit 1 }' "$package/SHA256SUMS.txt")
    [ -n "$inner" ] && { [ -z "$digest" ] || [ "$(printf %s "$digest" | tr A-F a-f)" = "$inner" ]; } || fail "Conflicting binary checksum."
    digest=$inner
fi
if [ -n "$url" ]; then
    [ -z "$binary" ] && [ -n "$digest" ] || fail "Specify only --release-url and a trusted --sha256."
    case "$url" in *[!A-Za-z0-9_./:-]*) fail "Invalid release URL." ;; esac
    printf '%s\n' "$url" | grep -Eq "^https://github[.]com/[A-Za-z0-9_-]+/[A-Za-z0-9_.-]+/releases/download/[A-Za-z0-9_.-]+/seenzus-gateway-$target$" || fail "Use the GitHub Release binary for $target."
elif [ -z "$binary" ]; then
    binary="$package/seenzus-gateway"
    if [ -z "$digest" ]; then
        digest=$(awk 'NR == 1 && NF == 2 && $2 == "seenzus-gateway" { print $1 } END { if (NR != 1) exit 1 }' "$package/SHA256SUMS.txt")
        [ -n "$digest" ] || fail "Missing package checksum."
    fi
fi
if [ -n "$digest" ]; then
    case "$digest" in *[!0-9a-fA-F]*) fail "Invalid SHA-256." ;; esac
    [ "$(printf %s "$digest" | wc -c)" -eq 64 ] || fail "Invalid SHA-256."
fi
if [ -n "$dry" ] && [ -n "$url" ]; then
    printf 'Preview: verify %s, install %s autostart, client=%s %s\n' "$target" "$scope" "$client" "$mode"
    exit 0
fi
if [ -n "$digest" ]; then
    # Run the exact verified bytes from a private directory, even when the
    # original archive was extracted to a shared or replaceable location.
    temp=$(mktemp -d /tmp/seenzus-gateway-install.XXXXXXXX)
    trap 'rm -f "$temp/seenzus-gateway"; rmdir "$temp"' EXIT
    trap 'exit 1' INT HUP TERM
    if [ -n "$url" ]; then
        curl -q --proto '=https' --proto-redir '=https' --max-time 180 -fsSL -o "$temp/seenzus-gateway" "$url"
    else
        [ -f "$binary" ] && [ ! -L "$binary" ] || fail "A regular local executable is required."
        cat < "$binary" > "$temp/seenzus-gateway"
    fi
    binary="$temp/seenzus-gateway"
fi
case "$binary" in /*) ;; *) binary="$PWD/$binary" ;; esac
[ -f "$binary" ] && [ ! -L "$binary" ] || fail "A regular local executable is required."
if [ -n "$digest" ]; then
    if command -v sha256sum >/dev/null; then actual=$(sha256sum < "$binary")
    else actual=$(shasum -a 256 < "$binary"); fi
    expected=$(printf %s "$digest" | tr A-F a-f)
    [ "$(printf '%s' "$actual" | cut -c1-64)" = "$expected" ] || fail "SHA-256 mismatch."
    chmod 700 "$binary"
fi
[ -x "$binary" ] || fail "Set executable permissions on the trusted local binary first."

# The signed executable also compares this selection to its embedded pin
# and resolves the effective configuration before any installation writes.
if [ -e "$package/engine-image.txt" ] || [ -L "$package/engine-image.txt" ]; then
    file="$package/engine-image.txt"
    [ -f "$file" ] && [ ! -L "$file" ] || fail "Invalid engine reference file."
    pinned=$(cat "$file")
    printf '%s\n' "$pinned" | grep -Eq '^ghcr[.]io/neuron-future/seenzus-gateway-engine@sha256:[a-f0-9]{64}$' &&
        printf '%s\n' "$pinned" | cmp -s - "$file" && [ "$(printf '%s' "$pinned" | wc -l)" -eq 0 ] || fail "Invalid engine pin."
    [ -z "$engine_image" ] || [ "$engine_image" = "$pinned" ] || fail "Explicit engine conflicts with package."
    engine_image=$pinned
elif [ -f "$package/engine-debian-packages.tsv" ]; then
    fail "Missing engine pin. Restore the verified ZIP."
fi
export SEENZUS_GATEWAY_INSTALL_ENGINE="${pinned:-}"
if [ -n "$retain_id" ]; then
    [ -n "$pinned" ] && [ "$scope" = user ] || fail "Only a signed user package can retain a local rollback image."
fi
[ -z "$current_package" ] || [ -n "$retain_id" ] || fail "Current package requires the original retained ID."
export SEENZUS_GATEWAY_CURRENT_PACKAGE="$current_package"
export SEENZUS_GATEWAY_RETAIN_LOCAL_ID="$retain_id"
if [ -z "$dry" ] && [ -z "$pinned" ]; then
    "$binary" install --scope "$scope" --yes --dry-run >/dev/null
    docker info --format '{{.ServerVersion}}' >/dev/null || fail "Start Docker first."
    docker compose version >/dev/null || fail "Install Docker Compose first."
    engine=seenzus-gateway-engine:2026.12.2
    local_image=$(docker image ls --quiet "$engine")
    if [ -z "$local_image" ]; then
        if [ -n "$engine_image" ]; then
            case "$engine_image" in *[!a-z0-9_./:@-]*) fail "Invalid engine reference." ;; esac
            printf '%s\n' "$engine_image" | grep -Eq '^ghcr[.]io/[a-z0-9_-]+/seenzus-gateway-engine@sha256:[a-f0-9]{64}$' || fail "Use a pinned GHCR engine digest."
            docker pull "$engine_image"
            refs=$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$engine_image")
            printf '%s\n' "$refs" | grep -Fxq "$engine_image" || fail "Engine digest mismatch."
            docker image tag "$engine_image" "$engine"
        elif [ -z "$url" ] && [ -f "$package/engine/Dockerfile" ]; then
            docker build -t "$engine" -f "$package/engine/Dockerfile" "$package"
        else
            fail "Use a complete ZIP or pass --engine-image with a trusted digest."
        fi
    fi
    docker image inspect "$engine" --format '{{.Id}}' >/dev/null
fi
if [ -n "$dry" ]; then
    "$binary" install --scope "$scope" --yes "$dry"
else
    # Use the persisted endpoint in the install result. The caller's environment
    # may specify a different port when an existing installation is retained.
    report=$("$binary" install --scope "$scope" --yes --json) || {
        result=$?
        printf '%s\n' "$report" >&2
        exit "$result"
    }
    printf '%s\n' "$report"
    # New binaries canonicalize loopback hosts. Accept older reports with
    # mixed-case localhost or an expanded IPv6 loopback, never arbitrary URLs.
    dashboard=$(printf '%s\n' "$report" |
        sed -nE 's@^.*"dashboard_url":"(https?://)(127(\.[0-9]{1,3}){3}|[a-zA-Z]+|\[(::|(0{1,4}:){7})0{0,3}1\]):([0-9]{1,5})".*$@\1 \2 \6@p' |
        LC_ALL=C awk '
            $3 > 0 && $3 <= 65535 {
                host = tolower($2)
                if (host ~ /^\[/) host = "[::1]"
                else if (host ~ /^127\./) {
                    split(host, octet, /[.]/)
                    for (i = 2; i <= 4; i++)
                        if (octet[i] > 255 || octet[i] ~ /^0[0-9]/) next
                } else if (host != "localhost") next
                print $1 host ":" $3 "/"
            }')
    [ -n "$dashboard" ] || fail "Installation finished without a loopback dashboard URL. Check local status before registering clients."
    if [ "$scope" = system ]; then export SEENZUS_GATEWAY_HOME=/var/lib/seenzus-gateway; fi
    ready=
    # Reserve the final ten seconds for the bounded page and doctor probes.
    deadline=$(( $(date +%s) + 240 ))
    while [ "$(( $(date +%s) + 10 ))" -le "$deadline" ]; do
        if curl -q --noproxy '*' --max-time 4 -fsS "$dashboard" 2>/dev/null | grep -q '<title>seenzus-gateway' &&
           "$binary" doctor --target local --require-ready --json >/dev/null; then
            [ "$(date +%s)" -lt "$deadline" ] || break
            ready=1
            break
        fi
        [ "$(( $(date +%s) + 2 ))" -lt "$deadline" ] || break
        sleep 2
    done
    [ -n "$ready" ] || fail "Startup timed out. Keep the installation and data. Check seenzus-gateway status --target local and seenzus-gateway doctor --target local. Do not rerun installation. After readiness, register only the requested client."
fi
if [ -n "$client" ]; then
    "$binary" agent install --client "$client" --yes $mode $dry
fi
if [ -z "$dry" ]; then
    printf 'seenzus-gateway ready at %s\n' "$dashboard"
    printf 'For a local password, run seenzus-gateway owner-code in a trusted terminal using the installed data directory. Check the gateway name and LAN URL with seenzus-gateway status --target local.\n'
    if [ -n "$client" ]; then printf 'MCP and skill installed for %s. Restart the client.\n' "$client"; fi
    printf 'Uninstall with scripts/uninstall.sh --yes --scope %s and the same --client selection.\n' "$scope"
fi
